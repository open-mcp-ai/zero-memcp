package index

import (
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// TestBaseReaderAccounting 钉住基座代际回收的两个坑，两个都真实崩过/卡过。
//
// # 坑一：借了不还 → 换基座永久空转
//
// 2026-12-08 的写法是
//
//	if d, done := ix.baseView(); d != nil { defer done() }
//
// 基座为 nil 时 done() 永远不执行，计数器永久 +1。之后再 DetachBase
// 就死等——测试直接卡到 600 秒超时（观察到的栈就是 swapBase 里的
// runtime.Gosched 空转）。
//
// # 坑二：读者还在读就 unmap → 整个进程段错误消失
//
// 原始写法 Swap 之后立刻 old.close()，而另一个 goroutine 已经拿到旧
// 指针在按偏移读页。实测崩溃：
//
//	fatal error: fault
//	unexpected fault address 0x152a0049764
//	v2Reader.u64 → diskIndex.postsOf → Index.DocFreq
//
// 这里用「慢读者 + 并发换基座」复现那个窗口：读者循环里不断读基座，
// 主 goroutine 反复换新基座。只要回收逻辑错了，要么读到已解除映射的
// 内存（-race/段错误），要么挂死。
func TestBaseReaderAccounting(t *testing.T) {
	dir := t.TempDir()

	// 造一份最小基座。
	ix := New()
	ix.AddWithTime("a/doc1", "alpha beta gamma", 100)
	ix.AddWithTime("a/doc2", "beta delta", 200)
	p1 := filepath.Join(dir, "g1.bin")
	if _, _, _, err := ix.WriteV2Merged(p1); err != nil {
		t.Fatalf("write g1: %v", err)
	}

	// 坑一：**没挂基座时**把每个读方法都走一遍。
	//
	// 这一步是必须的：泄漏只在 base==nil 的分支里发生（旧写法把
	// defer done() 写在 if d != nil 里面），所以「挂着基座时读」
	// 是测不出来的。
	tok := Tokenize("beta")[0]
	if got := ix.DocFreq(tok); got != 2 {
		t.Fatalf("DocFreq before attach = %d, want 2", got)
	}
	_ = ix.docLenOf("a/doc1")
	_ = ix.docTimeOf("a/doc1")
	_ = ix.docTokensOf("a/doc1")
	_ = ix.PostingsOf(tok)
	_ = ix.Docs()
	_ = ix.Terms()
	ix.RangeDocs(func(string, []Token) bool { return true })

	base := New()
	if _, _, err := base.AttachBase(p1); err != nil {
		t.Fatalf("attach: %v", err)
	}
	// 换基座必须在没有读者时立即完成——卡住就说明计数泄漏了。
	done := make(chan struct{})
	go func() {
		base.DetachBase()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("DetachBase hung: 基座读者计数泄漏（借了没还）")
	}

	// 坑二：慢读者与换基座并发。
	base2 := New()
	if _, _, err := base2.AttachBase(p1); err != nil {
		t.Fatalf("attach2: %v", err)
	}
	p2 := filepath.Join(dir, "g2.bin")
	if _, _, _, err := base2.WriteV2Merged(p2); err != nil {
		t.Fatalf("write g2: %v", err)
	}

	stop := make(chan struct{})
	var rw sync.WaitGroup
	for i := 0; i < 4; i++ {
		rw.Add(1)
		go func() {
			defer rw.Done()
			tok := Tokenize("beta")[0]
			for {
				select {
				case <-stop:
					return
				default:
				}
				// 读基座：地址表、倒排、token 序列全走 mmap 页。
				_ = base2.DocFreq(tok)
				_ = base2.docLenOf("a/doc1")
				_ = base2.docTokensOf("a/doc2")
			}
		}()
	}
	for i := 0; i < 20; i++ {
		if err := base2.attachBaseOnly(p1); err != nil {
			t.Fatalf("attach cycle %d: %v", i, err)
		}
		if err := base2.attachBaseOnly(p2); err != nil {
			t.Fatalf("attach cycle %d: %v", i, err)
		}
	}
	close(stop)
	rw.Wait()
	base2.DetachBase()

	if got := base2.Docs(); got != 0 {
		t.Fatalf("Docs after detach = %d, want 0", got)
	}
}

// attachBaseOnly 换基座但不收缩 mem 层，用于并发压测。
func (ix *Index) attachBaseOnly(path string) error {
	_, _, err := ix.AttachBase(path)
	return err
}
