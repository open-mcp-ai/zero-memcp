package server

// grep 用倒排收窄后，结果必须与全扫**逐字相同**。
//
// 这条测试是那次优化唯一的安全网：收窄是「用索引缩小候选集合」，
// 而索引是派生产物（可重建、可能滞后）。一旦收窄比全扫少给了一条，
// 症状是「明明有这段记忆，grep 却搜不到」——而 grep 正是排障时
// 最后才该出错的那个动词。

import (
	"fmt"
	"strings"
	"testing"
)

func TestGrepNarrowMatchesFullScan(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}

	bodies := []string{
		"水位按每轮扫过的 head 推进，不按当前 head 跳。",
		"迁移分两步：先归档旧布局，再按新布局重放。",
		"索引基座用 mmap，避免 2GB 全进堆。",
		"termcp 的中文分词是二元切分，term 会命中 termcp。",
		"这里没有那两个字的词，只有完全不同的内容。",
		"水位与迁移都涉及快照，快照是可重建的。",
	}
	for i, b := range bodies {
		cmd := fmt.Sprintf("put daily@main --session sess-test --at 2026-11-0%dT09:00:00+08:00 --as n%d.md $TEXT", i+1, i)
		if _, err := s.execTermVars(cmd, map[string]string{"TEXT": b}, nil, Viewer{}, c); err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
	}
	waitIndexReady(t, s)

	for _, pat := range []string{"水位", "迁移", "快照", "索引基座", "中文分词", "完全不同的内容",
		"term", "termcp", "head", "mmap", "2G"} {
		res, err := s.execTermVars(inTree(s, "grep "+pat+" --scope daily@main"), nil, nil, Viewer{}, c)
		if err != nil {
			t.Fatalf("grep %q: %v", pat, err)
		}
		got := res.Text

		// 全扫版本：把索引摘掉，收窄分支因 idx==nil 直接跳过。
		//
		// 注意收盘时必须把索引放回去——这里用 defer 不行（循环里多次
		// 切换），所以显式恢复。
		idx := s.idxNow()
		s.publishTrees(s.treeList(), nil)
		if s.idxNow() != nil {
			t.Fatalf("索引没摘掉，全扫根本没测到")
		}
		res2, err2 := s.execTermVars(inTree(s, "grep "+pat+" --scope daily@main"), nil, nil, Viewer{}, c)
		s.publishTrees(s.treeList(), idx)
		if err2 != nil {
			t.Fatalf("grep fullscan %q: %v", pat, err2)
		}
		want := res2.Text
		if got != want {
			t.Fatalf("收窄结果与全扫不一致 pattern=%q\n--- narrowed ---\n%s\n--- fullscan ---\n%s", pat, got, want)
		}
		if !strings.Contains(want, pat) {
			t.Fatalf("全扫都该命中 %q，实际:\n%s", pat, want)
		}
	}
}

// 哪些 pattern 可以收窄、按交集还是并集，必须固定下来。
func TestGrepNarrowKinds(t *testing.T) {
	s, _ := newTestServer(t, "")
	c := Caller{User: "zero", Root: true}
	for i, b := range []string{"termcp 与 term 不是一回事", "水位按 head 推进"} {
		cmd := fmt.Sprintf("put daily@main --session sess-test --at 2026-11-0%dT09:00:00+08:00 --as n%d.md $TEXT", i+1, i)
		if _, err := s.execTermVars(cmd, map[string]string{"TEXT": b}, nil, Viewer{}, c); err != nil {
			t.Fatal(err)
		}
	}
	waitIndexReady(t, s)
	idx := s.idxNow()
	if idx == nil {
		t.Fatal("索引没建好")
	}
	cases := []struct {
		pat   string
		ok    bool
		union bool
	}{
		{"水位", true, false},
		{"term", true, true},
		{"termcp", true, true},
		{"水a位", false, false},  // 混排：不收窄
		{"水.*位", false, false}, // 正则元字符：不收窄
		{"水", false, false},    // 单字：不收窄
		{"", false, false},
	}
	for _, c := range cases {
		_, union, ok := grepNarrow(idx, c.pat)
		if ok != c.ok || (ok && union != c.union) {
			t.Errorf("grepNarrow(%q) ok=%v union=%v want ok=%v union=%v", c.pat, ok, union, c.ok, c.union)
		}
	}
}
