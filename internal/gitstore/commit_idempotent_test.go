package gitstore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// failSealFS 让「落折叠水位」失败，模拟 ④（ref 已前进）之后、⑤（水位没落）之前崩溃。
type failSealFS struct {
	FS
	fail bool
}

func (f *failSealFS) WriteAtomic(path string, data []byte, perm os.FileMode) error {
	if f.fail && strings.Contains(filepath.ToSlash(path), sealFileName) {
		return errors.New("注入：落水位失败")
	}
	return f.FS.WriteAtomic(path, data, perm)
}

// Commit 必须在「ref 已前进但水位没落」的形态下幂等。
//
// 折叠是幂等的：重试应当认出「工作层描述的内容已经在 ref 里」，
// 直接补落水位，而不是再写一个内容完全相同的空提交。
//
// 与迁移前的差别：那时候失败的是「清理工作层」（RemoveAll），
// 残缺形态是「ref 前进、工作层文件还在」——那被当成需要清理的异常；
// 现在是「ref 前进、水位没落」，工作层照旧不动，只是回收暂时不发生。
func TestCommitIsIdempotentAfterSealFailure(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo.git")
	fs := &failSealFS{FS: DefaultFS(), fail: true}
	r, err := InitWith(dir, fs, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	if err := r.Write("zero", "a.md", []byte("内容"), ModeContent); err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}

	first, err := r.Commit("zero", "第一次")
	if err != nil {
		t.Fatal(err)
	}
	if first == "" {
		t.Fatal("第一次提交应当产生一个 commit")
	}
	// 水位没落 ⇒ 工作层不知道自己已被折叠 ⇒ 仍然算待提交。
	// 这不是漏洞，是「宁可多折一次，也不要在没落水位时假装已折叠」。
	if got := r.Pending("zero"); got == 0 {
		t.Fatal("水位注入失败后应当仍按未折叠计（这是本测试的前提）")
	}

	// 重试：内容与当前树一致，应当认出来，不再造新提交。
	second, err := r.Commit("zero", "重试")
	if err != nil {
		t.Fatal(err)
	}
	if second != first {
		t.Errorf("重试应当返回已有提交 %s，得到 %s（多造了一个空提交）", first, second)
	}

	log, err := r.Log("zero", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(log) != 1 {
		t.Errorf("应当只有 1 条提交，得到 %d 条", len(log))
	}

	// 水位恢复可写：重试应当补落水位，于是 Pending 归零，且不新增提交。
	fs.fail = false
	third, err := r.Commit("zero", "再重试")
	if err != nil {
		t.Fatal(err)
	}
	if third != first {
		t.Errorf("水位恢复后应当仍返回已有提交 %s，得到 %s", first, third)
	}
	if got := r.Pending("zero"); got != 0 {
		t.Errorf("水位补上之后不该再有待提交改动，还剩 %d 条", got)
	}
}

// 有真实改动时，幂等判定不能把改动吞掉。
func TestCommitStillCommitsRealChanges(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "repo.git")
	r, err := Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	if err := r.Write("zero", "a.md", []byte("第一版"), ModeContent); err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	first, err := r.Commit("zero", "第一次")
	if err != nil {
		t.Fatal(err)
	}

	// 折叠之后再写：水位要能识别出「这个目录又变了」。
	if err := r.Write("zero", "a.md", []byte("第二版"), ModeContent); err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := r.Pending("zero"); got == 0 {
		t.Fatal("折叠之后再写，应当重新算作待提交")
	}
	second, err := r.Commit("zero", "第二次")
	if err != nil {
		t.Fatal(err)
	}
	if second == first {
		t.Fatal("内容变了却返回旧提交：幂等判定把真实改动吞掉了")
	}
	got, err := r.Read("zero", "a.md")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "第二版" {
		t.Errorf("读到 %q，要 %q", got, "第二版")
	}
}

// 分支名带路径穿越时，工作层目录也不能跑出仓库。
func TestCommitRejectsTraversalBranch(t *testing.T) {
	base := t.TempDir()
	repoPath := filepath.Join(base, "repos", "me.git")
	r, err := Init(repoPath)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	if _, err := r.Commit("../../evil", "x"); err == nil {
		t.Error("Commit 到带 .. 的分支应当被拒绝")
	}
}
