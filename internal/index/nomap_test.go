package index

// 关掉 mmap 之后，快照必须仍然**读得出同样的东西**。
//
// 为什么值得单独一条：这个开关只在「这台机器的文件系统映射不了大文件」
// 时才会被打开，而那种机器正是最难现场调试的。两种打开方式共用 openV2，
// 但共用的前提是**字节一模一样**——mmap 与 os.ReadFile 在边界上不同
// （空文件、长度不整、末尾无填充），差一个字节就是「词查不到」，
// 而症状会表现成「换了台机器记忆就搜不到了」。

import (
	"os"
	"testing"
)

func TestNoMapReadsTheSameSnapshot(t *testing.T) {
	docs := map[string]string{
		"proj/a.md": "苹果 香蕉",
		"proj/b.md": "香蕉 樱桃",
		"proj/c.md": "樱桃 苹果",
	}
	path := buildBase(t, t.TempDir(), docs)

	// 同一条读路径，两种持有方式。
	read := func(t *testing.T) (docs, terms int, apple int) {
		t.Helper()
		ix := New()
		d, tr, err := ix.AttachBase(path)
		if err != nil {
			t.Fatalf("AttachBase: %v", err)
		}
		// 必须摘掉：fileSource 持着一个 *os.File，不关的话
		// TempDir 清理在 Windows 上会失败（"being used by another process"）。
		defer ix.DetachBase()
		// 只在基座里查：走的是 disk 层，不是 mem 层。
		return d, tr, len(ix.PostingsOf("苹果"))
	}

	was := NoMapEnabled()
	defer SetNoMap(was)

	SetNoMap(false)
	d1, t1, p1 := read(t)

	SetNoMap(true)
	if !NoMapEnabled() {
		t.Fatal("SetNoMap(true) 没生效")
	}
	d2, t2, p2 := read(t)

	if d1 != d2 || t1 != t2 {
		t.Errorf("文档/词数不一致：mmap %d/%d，读进堆 %d/%d", d1, t1, d2, t2)
	}
	if p1 != p2 {
		t.Errorf("倒排命中数不一致：mmap %d，读进堆 %d", p1, p2)
	}
	if p1 == 0 {
		t.Error("这个词在基座里应当有倒排——0 命中说明测试本身没测到东西")
	}
}

// 空文件既不该被 mmap 当成一份空索引，也不该被读进堆蒙混过去。
func TestNoMapRejectsEmptySnapshot(t *testing.T) {
	path := t.TempDir() + "/empty.zmb2"
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	was := NoMapEnabled()
	defer SetNoMap(was)
	SetNoMap(true)
	if _, err := openDiskIndex(path); err == nil {
		t.Fatal("空文件应当报错，而不是当成一份空索引")
	}
}
