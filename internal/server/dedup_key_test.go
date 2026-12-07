package server

import (
	"strings"
	"testing"
)

// 只差「何时何地写的」的两条，必须判成同一条。
//
// 这是 2026-12-05 的根因：dedupKey 直接哈希 text，而 text 里含内容
// 自己声明的 frontmatter（at/session/created）。at: 换个时刻，
// 指纹就全变，判重表查不到，重复落盘。实测全库 87236 篇里
// 20590 篇是这种副本（23.6%），且仍在产生。
func TestDedupKeyIgnoresVolatileFrontmatter(t *testing.T) {
	s := &Server{}
	mk := func(at, created, session, source string) string {
		return "---\nlayer: thought\nsession: " + session + "\nat: " + at + "\npart: 3/5\n---\n" +
			"# Reasoning\n\n_part 3 of 5_\n\n> Asked: 读一下这个项目\n"
	}
	a := mk("2026-11-29T12:07:01.091Z", "2026-11-29T20:07:01+08:00", "01a1fca3", "weft")
	b := mk("2026-11-29T10:40:24.557Z", "2026-11-29T18:40:24+08:00", "01b2fca3", "zero")

	ka := s.dedupKey("p", "main.record", "thought/", a)
	kb := s.dedupKey("p", "main.record", "thought/", b)
	if ka != kb {
		t.Fatalf("只差 at/session/created 的两条必须同指纹：\n  %s\n  %s", ka, kb)
	}
}

// 不同 part 不许判重——那不是去重，是把第 2/5 片丢掉。
func TestDedupKeyKeepsPart(t *testing.T) {
	s := &Server{}
	mk := func(part, body string) string {
		return "---\nlayer: thought\nat: 2026-11-29T12:07:01.091Z\npart: " + part + "\n---\n" + body
	}
	a := mk("1/5", "> Asked: 同一个问题\n")
	b := mk("2/5", "> Asked: 同一个问题\n")
	if s.dedupKey("p", "b", "thought/", a) == s.dedupKey("p", "b", "thought/", b) {
		t.Fatal("part 不同却被判成同一条——这会静默丢掉一片")
	}
}

// 不同 layer 也不许判重：thought 与 record 是同一轮的两个侧面。
func TestDedupKeyKeepsLayer(t *testing.T) {
	s := &Server{}
	a := "---\nlayer: thought\n---\n同一段文字\n"
	b := "---\nlayer: record\n---\n同一段文字\n"
	if s.dedupKey("p", "b", "", a) == s.dedupKey("p", "b", "", b) {
		t.Fatal("layer 不同却被判成同一条")
	}
}

// 正文真的不同，当然不同。
func TestDedupKeyDistinguishesBody(t *testing.T) {
	s := &Server{}
	a := "---\nat: 2026-11-29T12:00:00.000Z\n---\n甲\n"
	b := "---\nat: 2026-11-29T12:00:00.000Z\n---\n乙\n"
	if s.dedupKey("p", "b", "", a) == s.dedupKey("p", "b", "", b) {
		t.Fatal("正文不同却被判成同一条")
	}
}

// 没有 frontmatter 时按正文判重，且首尾空白不影响。
func TestDedupKeyPlainText(t *testing.T) {
	s := &Server{}
	a := s.dedupKey("p", "b", "", "一段没有信封的正文")
	b := s.dedupKey("p", "b", "", "\n  一段没有信封的正文  \n")
	if a != b {
		t.Fatalf("首尾空白不该改变指纹：\n  %s\n  %s", a, b)
	}
	if a == s.dedupKey("p", "b", "", "另一段") {
		t.Fatal("正文不同却被判成同一条")
	}
}

// 端到端：同一段内容带不同 at: 写两次，只能落一份。
//
// 走真实写入路径而不是只测 dedupKey：判重还牵涉「命中后回读校验」
// 与树的刷新，只测哈希函数会漏掉那些。
func TestPutSameBodyDifferentAtWritesOnce(t *testing.T) {
	s, _ := newTestServer(t, "")
	mk := func(at string) string {
		return "---\nlayer: thought\nat: " + at + "\npart: 1/2\n---\n" +
			"# Reasoning\n\n_part 1 of 2_\n\n> Asked: 读一下这个项目\n"
	}
	for _, at := range []string{"2026-11-29T12:07:01.091Z", "2026-11-29T10:40:24.557Z"} {
		if _, err := s.execTermVars("put daily@main:thought/slice.md $TEXT",
			map[string]string{"TEXT": mk(at)}, nil, Viewer{}, Caller{User: "zero", Root: true}); err != nil {
			t.Fatalf("put: %v", err)
		}
	}
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, tr := range s.treeList() {
		for _, b := range tr.Blocks {
			// 只数正文（.md）。同名旁挂 .meta 也在这棵子树里，
			// 它不是记忆，不计入「落了几份」。
			if strings.Contains(b.Path, "thought/") && strings.HasSuffix(b.Path, ".md") {
				n++
			}
		}
	}
	if n != 1 {
		t.Fatalf("同一段内容（只差 at:）应只落一份，实际 %d 份", n)
	}
}
