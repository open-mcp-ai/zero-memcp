package server

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
)

// 出处只有一种摆放：轮次目录里的 src.md，一轮一份。
//
// 内容就是写入方（source）一行。会话/日期/时刻/端点全在路径里，
// 不另存第二遍——那正是 .meta 的形状（一篇一份、字段大半为空），
// 存量里 41,004 个 .meta 就是这笔账。
func TestProvenanceFromFolderSidecar(t *testing.T) {
	dir := t.TempDir()
	repo, err := gitstore.Init(filepath.Join(dir, "daily.git"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{}

	const round = "sessions/sess-1/2026-11-11/069/113032.322562-local"
	write := func(p, body string) {
		if err := repo.Write("main", p, []byte(body), gitstore.ModeContent); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	write(round+"/q.md", "问：这个东西怎么配")
	write(round+"/a.md", "答：先读配置")
	write(round+"/t/001.md", "第一片推理")
	write(round+"/src.md", "zero")
	if _, err := repo.Commit("main", "seed"); err != nil {
		t.Fatal(err)
	}

	// 每个部件都读到同一份出处——出处是目录级的，不是某一个文件的。
	for _, p := range []string{"q.md", "a.md", "t/001.md"} {
		prov, ok := s.provFor(repo, "main", round+"/"+p)
		if !ok {
			t.Fatalf("%s 应读得到出处（同目录 src.md）", p)
		}
		if prov.Source != "zero" {
			t.Fatalf("%s 的 source 应为 zero，实际 %q", p, prov.Source)
		}
	}

	// 出处文件自己不拿出处：否则 src.md 会读出「source=zero」这种废话。
	if _, ok := s.provFor(repo, "main", round+"/src.md"); ok {
		t.Fatal("src.md 不该有出处（它就是出处）")
	}

	// 随笔没有轮次目录，也就没有 src.md——谁写的读不出来。
	//
	// 但日期读得出来：日期在它的路径里。出处是「值不是字段名」的两段
	// （谁写的 · 哪天的），缺前一段时后一段照样要给出——早先这里要求
	// 两段都有才算有出处，于是库里一大半条目在召回里裸着，读者不知道
	// 那是哪天的。
	write("notes/2026-11-11/069/113032.322562-local.md", "一篇随笔")
	if _, err := repo.Commit("main", "note"); err != nil {
		t.Fatal(err)
	}
	prov, ok := s.provFor(repo, "main", "notes/2026-11-11/069/113032.322562-local.md")
	if !ok {
		t.Fatal("随笔的日期在路径里，应读得出「哪天的」")
	}
	if prov.Source != "" {
		t.Fatalf("随笔没有 src.md，source 必须为空，实际 %q", prov.Source)
	}
	if !strings.Contains(prov.Created, "2026-11-11") {
		t.Fatalf("日期应取自路径，实际 %q", prov.Created)
	}
}

// 出处文件不能被当成记忆：不进索引、不算条数、不进 pending。
//
// 症状对照：`src.md` 里只有两个字 `zero`，它若进索引，
// 搜「谁写的」会命中一堆只写着 `zero` 的句子，把真正的内容挤掉。
func TestProvenanceSidecarsAreNotMemories(t *testing.T) {
	const round = "sessions/sess-1/2026-11-11/069/113032.322562-local"
	for _, p := range []string{
		round + "/src.md",
	} {
		if !provSidecar(p) {
			t.Fatalf("%s 应被认作出处旁挂", p)
		}
		_, _, hidden := classifyContent("daily", p, []byte("zero"), gitstore.ModeContent)
		if !hidden {
			t.Fatalf("%s 应标成 hidden（不进索引、不进检索）", p)
		}
	}

	// 同名但不在轮次目录里：那是人写的普通文档，不是出处。
	// 一律当出处的症状是那篇文档**静默消失**——能 read 到、永远搜不到。
	for _, p := range []string{"law/src.md", "2026-11-11/src.md"} {
		if provSidecar(p) {
			t.Fatalf("%s 不在轮次目录里，不该被当成出处", p)
		}
		_, _, hidden := classifyContent("daily", p, []byte("正文"), gitstore.ModeContent)
		if hidden {
			t.Fatalf("%s 是普通文档，不该 hidden", p)
		}
	}
}
