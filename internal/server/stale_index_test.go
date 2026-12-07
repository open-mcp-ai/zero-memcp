package server

import (
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// 树换了、索引没换，是「搜得到、读不到」的来源。
//
// 差量算不出来时（历史被重写又 gc，旧提交的对象没了），那条分支会被
// 整条重扫——换掉的是**树**。而索引里还留着旧树的文档，两者的差集就是
// 一批已经不存在的路径。自愈原本只在「计数漂移」「新增分支」时跑，
// 差量失败这两条都不满足，于是索引原地不动。
//
// 线上症状：recall 返回一个地址，read 它得到 not found。调用方会以为
// 自己记错了——这比搜不到贵得多。
func TestHealRemovesDocsNotInTrees(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}

	writeRaw(t, s, "record/2026-11-01/054/090000.000000-local/q.md", "还在的记忆")
	writeRaw(t, s, "record/2026-11-01/054/090000.000000-local/a.md", "还在的答")
	writeRaw(t, s, "record/2026-11-02/060/100000.000000-local/q.md", "要消失的记忆")
	waitIndexReady(t, s)

	idx := s.idxNow()
	if _, ok := idx.AllDocs()[memory.MakeID("daily", "main", "record/2026-11-02/060/100000.000000-local/q.md")]; !ok {
		t.Fatal("前置条件不成立：那条文档应该在索引里")
	}

	// 模拟「树重扫之后」：树里只剩 11-01 那一轮。
	trees := s.treeList()
	var pruned []*memory.Tree
	for _, tr := range trees {
		nt := *tr
		nt.Blocks = nil
		for _, b := range tr.Blocks {
			if !strings.Contains(b.Path, "2026-11-02") {
				nt.Blocks = append(nt.Blocks, b)
			}
		}
		pruned = append(pruned, &nt)
	}

	removed, _, _ := s.healIndexAgainstTrees(idx, pruned)
	if removed != 1 {
		t.Fatalf("应该摘掉 1 条孤儿文档，实际 %d", removed)
	}
	if _, ok := idx.AllDocs()[memory.MakeID("daily", "main", "record/2026-11-02/060/100000.000000-local/q.md")]; ok {
		t.Fatal("那条已经不存在的路径还在索引里——recall 会命中它，read 会报 not found")
	}
	// 还在的不能被误删。
	if _, ok := idx.AllDocs()[memory.MakeID("daily", "main", "record/2026-11-01/054/090000.000000-local/q.md")]; !ok {
		t.Fatal("还在树里的文档被误删了")
	}
	_ = c
}
