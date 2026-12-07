package server

import (
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
)

// 索引自己的分支不能变成记忆。
//
// meta.index 装的是向量索引的分片清单（bge-m3/main/record/.../*.json），
// 每轮写入都新增一批。它进主索引的后果不是「多算几张向量」，是污染：
// 实测 log 5 里每条记忆出现两次，第二次是同名的索引清单，
// 「最近 5 条」实际只覆盖 3 轮。
//
// 三道口都必须堵（gittree.go 全量扫描、index_snapshot.go 快照恢复、
// semantic.go 语义层）。这里钉住前两道。
func TestIndexTreeBranchIsNeverMemory(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}

	// 索引清单落进 meta.index 分支，路径形状与线上一致。
	repo, err := s.projects.Ensure("daily")
	if err != nil {
		t.Fatal(err)
	}
	jsonPath := "bge-m3/main/record/2026-11-01/054/090000.000000-local.json"
	if err := repo.Write(indexTreeBranch, jsonPath, []byte(`{"slices":{"a":"b"}}`), gitstore.ModeContent); err != nil {
		t.Fatal(err)
	}
	writeRaw(t, s, "record/2026-11-01/054/090000.000000-local/q.md", "真正的记忆")
	waitIndexReady(t, s)

	// 真实记忆必须在。
	got, err := s.execLog(10, "", c)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "真正的记忆") {
		t.Fatalf("真实记忆没出现在 log 里：%s", got)
	}
	// 索引清单一条都不能有。
	if strings.Contains(got, "bge-m3") {
		t.Fatalf("meta.index 的清单被当成记忆列出：\n%s", got)
	}
	if strings.Contains(got, "slices") {
		t.Fatalf("meta.index 的清单正文进了时间轴：\n%s", got)
	}

	// 树里也不该有它（整条分支不扫），否则各动词各滤一遍，漏一个就漏。
	for _, tr := range s.treeList() {
		if tr.Branch == indexTreeBranch {
			t.Fatalf("%s 分支被当成记忆树扫进来了（%d 块）", indexTreeBranch, len(tr.Blocks))
		}
	}
}
