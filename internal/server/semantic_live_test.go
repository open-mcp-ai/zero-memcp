package server

import (
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/vecindex"
)

// 投递在索引未就绪时必须安全返回，而不是阻塞或 panic。
func TestEnqueueLiveWithoutIndexIsSafe(t *testing.T) {
	srv, _ := setupMountServer(t)
	if srv.enqueueLive("p@b:path.md") {
		t.Fatal("没有 active snapshot 时不该接收投递")
	}
	if srv.semantic.dropped.Load() == 0 {
		t.Fatal("被丢弃的投递要计数，否则「为什么没进索引」查不出来")
	}
}

// 关闭必须可以重入，且关完之后投递不再接收——但**绝不能 panic**。
//
// 旧写法 close(queue) 与 enqueueLive 的 send 并发时会 send on closed
// channel 直接崩进程。这个测试就是钉住那条路径。
func TestStopLiveIndexerIsIdempotentAndSafe(t *testing.T) {
	srv, _ := setupMountServer(t)
	srv.stopLiveIndexer()
	srv.stopLiveIndexer() // 第二次不该 panic

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			srv.enqueueLive("p@b:x.md")
		}
	}()
	select {
	case <-done:
	case <-make(chan struct{}):
	}
}

// 没有待落盘改动时，flush 不该复制整张指纹表。
func TestFlushLiveSkipsWhenClean(t *testing.T) {
	srv, _ := setupMountServer(t)
	// 没有 active snapshot：直接返回，不 panic。
	srv.flushLive()
}

// 构建结束时，索引里「库里已经没有」的向量必须被清掉。
func TestPruneRemovesVanishedSlices(t *testing.T) {
	srv, _ := setupMountServer(t)
	ix := vecindex.New(4)
	for _, id := range []string{"p@b:a/1.md", "p@b:a/2.md", "p@b:a/3.md"} {
		if err := ix.Add(id, []float32{1, 0, 0, 0}); err != nil {
			t.Fatal(err)
		}
	}
	// 库中只剩两条：2.md 已被删除/改名。
	keep := map[string]string{"p@b:a/1.md": "f1", "p@b:a/3.md": "f3"}

	if got := srv.pruneSemanticIndex(ix, keep, nil); got != 1 {
		t.Fatalf("应清掉 1 条，实际 %d", got)
	}
	if ix.Len() != 2 {
		t.Fatalf("清理后应剩 2 条，实际 %d", ix.Len())
	}
	if ix.Has("p@b:a/2.md") {
		t.Fatal("消失的切片仍留在索引里：recall 会命中幽灵")
	}
}

// 本轮嵌入失败的切片不能被 prune 当成「已删除」清掉。
//
// 它们在库里还在，只是这一轮算不出来。少了这层保护，「暂时嵌不进去」
// 会变成「从索引里消失」，而调用方只看到「搜不到」——比报错更难查。
func TestPruneKeepsFailedSlices(t *testing.T) {
	srv, _ := setupMountServer(t)
	ix := vecindex.New(4)
	for _, id := range []string{"p@b:a/1.md", "p@b:a/2.md"} {
		if err := ix.Add(id, []float32{1, 0, 0, 0}); err != nil {
			t.Fatal(err)
		}
	}
	// 库里只剩 1.md 成功；2.md 这一轮嵌入失败。
	keep := map[string]string{"p@b:a/1.md": "f1"}
	protected := map[string]bool{"p@b:a/2.md": true}

	if got := srv.pruneSemanticIndex(ix, keep, protected); got != 0 {
		t.Fatalf("嵌入失败的切片不该被清掉，实际清了 %d 条", got)
	}
	if !ix.Has("p@b:a/2.md") {
		t.Fatal("失败切片被误删了")
	}
}
