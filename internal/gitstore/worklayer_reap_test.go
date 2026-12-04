package gitstore

import (
	"os"
	"path/filepath"
	"testing"
)

// 书签不消费主体：commit 之后工作层文件必须仍在。
//
// 这是 docs/DESIGN-WORKLAYER.md 第十二节的验收点，也是删掉 rwGate 的前提：
// 只要 commit 还会 RemoveAll 工作层，读者就会看见「文件正在消失」，
// 就必须有一把读写闸，而那个闸的等待没有上界。
//
// 反转历史：这条测试原先叫 …_KnownDivergence，断言的是**旧**语义
// （commit 之后工作层目录消失），用来把「实现没跟上模型」钉成可执行的事实。
// 现在实现跟上了，它改成守住新语义；谁把 clearDirtyRef 加回 Commit，
// 它会立刻红。
func TestCommitKeepsWorkLayer(t *testing.T) {
	dir := t.TempDir()
	repo, err := Init(filepath.Join(dir, "r.git"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()

	if err := repo.Write("main", "a.md", []byte("内容\n"), ModeContent); err != nil {
		t.Fatal(err)
	}
	if err := repo.Barrier(); err != nil {
		t.Fatal(err)
	}

	workLayerDir := filepath.Join(repo.Path, dirtyDirName, "main")
	if _, err := os.Stat(workLayerDir); err != nil {
		t.Fatalf("写入之后工作层目录应当存在（前提检查）: %v", err)
	}

	commit, err := repo.Commit("main", "checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	if commit == "" {
		t.Fatal("应当产生一个提交")
	}

	// ① 工作层文件仍在（书签不消费主体）。
	if _, err := os.Stat(workLayerDir); err != nil {
		t.Fatalf("commit 之后工作层目录应当仍在，实际 %v。\n"+
			"如果这是你刚改的，请同时更新：\n"+
			"  - docs/DESIGN-WORKLAYER.md 第十二节（语义）与第十三节（一致性对照）\n"+
			"  - 读者与写者的互斥（删掉 rwGate 的前提就是这条不变量）", err)
	}

	// ② 但没有待提交改动了：内容已经在 base 里，水位认得出来。
	if got := repo.Pending("main"); got != 0 {
		t.Fatalf("commit 之后不该再有待提交改动，得到 %d", got)
	}
	if base, files := repo.WorkLayerSealed("main"); base != commit || files == 0 {
		t.Fatalf("水位必须记下这次提交与折叠过的文件，实际 base=%q files=%d", base, files)
	}

	// ③ 内容仍可读——无论它现在从哪一层来。
	got, err := repo.Read("main", "a.md")
	if err != nil {
		t.Fatalf("提交后内容应当仍可读: %v", err)
	}
	if string(got) != "内容\n" {
		t.Fatalf("内容被改动: %q", got)
	}
}

// 回收只删「已在历史层里」的文件：折叠之后又写过的内容不能被收掉。
//
// 这是整件事的安全底线：一次误删就是一次静默丢写。
func TestReapSealedNeverDropsNewWrites(t *testing.T) {
	dir := t.TempDir()
	repo, err := Init(filepath.Join(dir, "r.git"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()

	if err := repo.Write("main", "a.md", []byte("第一版\n"), ModeContent); err != nil {
		t.Fatal(err)
	}
	if err := repo.Barrier(); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Commit("main", "第一版"); err != nil {
		t.Fatal(err)
	}

	// 折叠之后再写同一个文件：水位记录的哈希已经不匹配了。
	if err := repo.Write("main", "a.md", []byte("第二版\n"), ModeContent); err != nil {
		t.Fatal(err)
	}
	if err := repo.Barrier(); err != nil {
		t.Fatal(err)
	}

	removed, err := repo.ReapSealedWorkLayer()
	if err != nil {
		t.Fatalf("回收失败: %v", err)
	}
	if removed != 0 {
		t.Fatalf("折叠后又改过的文件不该被回收，实际收了 %d 个", removed)
	}
	if got := repo.Pending("main"); got != 1 {
		t.Fatalf("第二版应当仍是待提交，得到 %d", got)
	}
	got, err := repo.Read("main", "a.md")
	if err != nil || string(got) != "第二版\n" {
		t.Fatalf("读到 %q (err=%v)，要 第二版", got, err)
	}

	// 再提交一次，然后回收：这次内容已在 base 里，可以收。
	final, err := repo.Commit("main", "第二版")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ReapSealedWorkLayer(); err != nil {
		t.Fatal(err)
	}
	if got := repo.Pending("main"); got != 0 {
		t.Fatalf("回收之后不该有待提交，得到 %d", got)
	}
	// I5：历史层 + 未回收工作层 == 当前内容。
	got, err = repo.Read("main", "a.md")
	if err != nil || string(got) != "第二版\n" {
		t.Fatalf("回收后读到 %q (err=%v)，要 第二版", got, err)
	}
	entries, err := repo.List("main")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Path != "a.md" || entries[0].Hash == "" {
		t.Fatalf("回收后 List 应当仍列出 a.md 且带 blob 哈希，得到 %+v", entries)
	}
	_ = final
}

// 多目录、多层树的回收：删一个深层目录的文件不能连累它的父目录。
func TestReapSealedKeepsSiblingsAndParents(t *testing.T) {
	dir := t.TempDir()
	repo, err := Init(filepath.Join(dir, "r.git"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()

	for _, p := range []string{"a/b/c.md", "a/b/d.md", "a/e.md", "root.md"} {
		if err := repo.Write("main", p, []byte(p+"\n"), ModeContent); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.Barrier(); err != nil {
		t.Fatal(err)
	}
	before, err := repo.List("main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Commit("main", "四个文件"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ReapSealedWorkLayer(); err != nil {
		t.Fatal(err)
	}

	after, err := repo.List("main")
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("回收改变了树：回收前 %d 项，回收后 %d 项", len(before), len(after))
	}
	for i := range after {
		if after[i].Path != before[i].Path || after[i].Hash != before[i].Hash {
			t.Fatalf("第 %d 项变了：%+v → %+v", i, before[i], after[i])
		}
	}
}
