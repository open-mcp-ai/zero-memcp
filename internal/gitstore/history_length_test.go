package gitstore

import (
	"os/exec"
	"strconv"
	"strings"
	"testing"
)

// 折叠不许把历史越串越长。
//
// commit 在本设计里只是「此刻内容的一个可达名字」——同步靠工作层，
// 不靠 commit 祖先（见 docs/DESIGN-WORKLAYER.md）。所以每次折叠
// 都该顶掉旧 commit，而不是接在它后面。
//
// 没有这条时实测过的代价：每 3 小时一个父提交，每分支一年 2,920 个
// commit，pack 里旧 blob 永远删不掉。2026-12-05 全库 164 MB pack 里，
// 去重后只剩 110 MB——那 54 MB 全是历史。
func TestCommitKeepsHistoryLengthOne(t *testing.T) {
	r := newTestRepo(t)
	for i := 0; i < 5; i++ {
		if err := r.Write("main", "a.md", []byte("v"+strconv.Itoa(i)), ModeContent); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Commit("main", "c"); err != nil {
			t.Fatal(err)
		}
	}
	n := revCount(t, r, "main")
	if n != 1 {
		t.Fatalf("分支历史长度 = %d，want 1（每次折叠都该顶掉旧 commit）", n)
	}
	// 内容仍然是最新那份：历史短不等于内容旧。
	data, err := r.Read("main", "a.md")
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "v4" {
		t.Fatalf("内容 = %q，want v4", data)
	}
}

// 折叠之后工作层必须被回收干净，否则「历史恒为 1」只省了 commit，
// 省不下工作层那部分。
func TestCommitLeavesNoPendingWork(t *testing.T) {
	r := newTestRepo(t)
	if err := r.Write("main", "a.md", []byte("x"), ModeContent); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Commit("main", "c"); err != nil {
		t.Fatal(err)
	}
	if n := len(r.PendingRefs()); n != 0 {
		t.Fatalf("提交后仍有 %d 个待提交分支", n)
	}
}

func revCount(t *testing.T, r *Repo, branch string) int {
	t.Helper()
	cmd := exec.Command("git", "--git-dir", r.Path, "rev-list", "--count", branch)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("rev-list: %v", err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("rev-list 输出 %q: %v", out, err)
	}
	return n
}
