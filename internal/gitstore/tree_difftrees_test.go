package gitstore

import "testing"

// SubtreeDiff("") 必须与 Diff 给出同一份改动清单（无未提交内容时）。
//
// 这是快慢两条路的对拍：慢路（List 两边物化再比）用了很久，是事实上的
// 参考答案；快路（Merkle 子树短路）是 diff --to 现在走的。它错的形式很
// 隐蔽：输出条数对、路径也对，但 Mode 或 Hash 漏了——而命令流同步要靠
// Hash 发 set 命令，漏了就会退回「重发整棵树」。
func TestSubtreeDiffRootMatchesListDiff(t *testing.T) {
	r := newTestRepo(t)
	wr := func(branch, path, body string) {
		t.Helper()
		if err := r.Write(branch, path, []byte(body), ModeContent); err != nil {
			t.Fatalf("write %s:%s: %v", branch, path, err)
		}
	}
	wr("main", "a.md", "A")
	wr("main", "keep/x.md", "K")
	wr("main", "sub/deep/y.md", "Y")
	if _, err := r.Commit("main", "seed"); err != nil {
		t.Fatal(err)
	}
	if err := r.Fork("main", "feat"); err != nil {
		t.Fatal(err)
	}
	wr("feat", "a.md", "A2")
	if err := r.Delete("feat", "keep/x.md"); err != nil {
		t.Fatal(err)
	}
	wr("feat", "new/z.md", "Z")
	wr("feat", "brand/w/1.md", "W")
	if _, err := r.Commit("feat", "edit"); err != nil {
		t.Fatal(err)
	}

	want, err := r.Diff("main", "feat")
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	got, err := r.SubtreeDiff("main", "feat", "")
	if err != nil {
		t.Fatalf("SubtreeDiff: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("条数不同：快路 %d，慢路 %d\n快路: %v\n慢路: %v", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i].Path != want[i].Path || got[i].Kind != want[i].Kind {
			t.Fatalf("第 %d 条不同：\n快路: %+v\n慢路: %+v", i, got[i], want[i])
		}
	}
}

// 没有改动时必须一条都不报。这条钉的是「相同哈希就跳过」那行——
// 少了它，两边都会被当成「变了的」而报出全量差异。
func TestSubtreeDiffRootEmptyWhenEqual(t *testing.T) {
	r := newTestRepo(t)
	if err := r.Write("main", "a.md", []byte("A"), ModeContent); err != nil {
		t.Fatal(err)
	}
	if err := r.Write("main", "deep/b/c.md", []byte("C"), ModeContent); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit("main", "seed"); err != nil {
		t.Fatal(err)
	}
	if err := r.Fork("main", "copy"); err != nil {
		t.Fatal(err)
	}
	got, err := r.SubtreeDiff("main", "copy", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("同一份内容不该有差异，实际 %d 条: %v", len(got), got)
	}
}
