package server

import (
	"path/filepath"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
)

// 出处（谁写的、哪个会话）有两种摆放方式，读取必须都认。
//
//	q.md + q.md.meta          运行时写入：服务端自己产，一个文件一份出处
//	q.md + src.md + ses.md    迁移后的存量：一个目录一份，内容寻址天然去重
//
// 为什么存量用目录级：source 只有 21 种取值、session 849 种。
// 每篇一个 .meta 就是几万份重复的 `{"source":"zero"}`；写成 src.md，
// 全库只需要 21 个 blob。
//
// 为什么运行时不能也这么写：一次 put 只知道自己的时间桶，不知道同轮
// 还有哪些文件（它们可能还没写），所以只能旁挂在自己身上。
func TestProvenanceFromFolderSidecar(t *testing.T) {
	dir := t.TempDir()
	repo, err := gitstore.Init(filepath.Join(dir, "daily.git"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{}

	const round = "2026-11-11/069/113032.322562-local"
	write := func(p, body string) {
		if err := repo.Write("main", p, []byte(body), gitstore.ModeContent); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	write(round+"/q.md", "问：这个东西怎么配")
	write(round+"/a.md", "答：先读配置")
	write(round+"/t/000.md", "第一片推理")
	write(round+"/src.md", "zero")
	write(round+"/ses.md", "6f1c0a52-1111-2222-3333-444455556666")
	if _, err := repo.Commit("main", "seed"); err != nil {
		t.Fatal(err)
	}

	// 每个部件都读到同一份出处——出处是目录级的，不是某一个文件的。
	for _, p := range []string{"q.md", "a.md", "t/000.md"} {
		prov, ok := s.provFor(repo, "main", round+"/"+p)
		if !ok {
			t.Fatalf("%s 应读得到出处（同目录 src.md / ses.md）", p)
		}
		if prov.Source != "zero" {
			t.Fatalf("%s 的 source 应为 zero，实际 %q", p, prov.Source)
		}
		if prov.Session != "6f1c0a52-1111-2222-3333-444455556666" {
			t.Fatalf("%s 的 session 不对：%q", p, prov.Session)
		}
	}

	// 出处文件自己不拿出处：否则 src.md 会读出「source=zero」这种废话。
	for _, p := range []string{"src.md", "ses.md"} {
		if _, ok := s.provFor(repo, "main", round+"/"+p); ok {
			t.Fatalf("%s 不该有出处（它就是出处）", p)
		}
	}

	// .meta 优先于目录级：一次写入带着自己那份出处时，用它。
	write(round+"/q.meta", `{"at":"2026-11-11T11:30:32+08:00","source":"laptop","session":"aaaa"}`)
	if _, err := repo.Commit("main", "meta"); err != nil {
		t.Fatal(err)
	}
	prov, ok := s.provFor(repo, "main", round+"/q.md")
	if !ok || prov.Source != "laptop" || prov.Session != "aaaa" {
		t.Fatalf(".meta 应优先于目录级出处，实际 %+v ok=%v", prov, ok)
	}
}

// 出处文件不能被当成记忆：不进索引、不算条数、不进 pending。
//
// 症状对照：`src.md` 里只有两个字 `zero`，它若进索引，
// 搜「谁写的」会命中一堆只写着 `zero` 的句子，把真正的内容挤掉。
func TestProvenanceSidecarsAreNotMemories(t *testing.T) {
	const round = "2026-11-11/069/113032.322562-local"
	for _, p := range []string{
		round + "/src.md",
		round + "/ses.md",
		round + "/q.md.meta",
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
