package server

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// 两条不同分支的写者必须能同时进行——这是「容纳更多 agent」的底线。
func TestDifferentBranchesWriteInParallel(t *testing.T) {
	s := &Server{}
	var wg sync.WaitGroup
	acquired := make(chan string, 2)
	start := make(chan struct{})

	for _, br := range []string{"main", "main.record"} {
		wg.Add(1)
		go func(branch string) {
			defer wg.Done()
			release, err := s.acquireBranchWrite("proj", branch)
			if err != nil {
				acquired <- "err:" + branch + ": " + err.Error()
				return
			}
			// 报到：令牌确实在我手里。两条都报到 = 两条都在手里。
			acquired <- branch
			<-start
			// 模拟一次重建耗时（在 goroutine 里，不是等状态）
			time.Sleep(200 * time.Millisecond)
			release()
		}(br)
	}

	// 等的是「两条分支都拿到令牌」这个状态，不是一段时长。
	for i := 0; i < 2; i++ {
		select {
		case who := <-acquired:
			if strings.HasPrefix(who, "err:") {
				t.Fatal(who)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("只有 %d 条分支拿到了写令牌——不同分支被串行化了", i)
		}
	}
	close(start)
	t0 := time.Now()
	wg.Wait()
	if elapsed := time.Since(t0); elapsed > 400*time.Millisecond {
		t.Fatalf("两条不同分支没能并行：耗时 %v（串行应约 400ms，并行应约 200ms）", elapsed)
	}
}

// 同一条分支的两个写者必须排队——它们改的是同一棵树。
func TestSameBranchWritersSerialize(t *testing.T) {
	s := &Server{}
	// 第一个写者就是主协程：令牌在它手里时，第二个写者必须拿不到。
	release1, err := s.acquireBranchWrite("proj", "main")
	if err != nil {
		t.Fatal(err)
	}

	acquired := make(chan func(), 1)
	go func() {
		release2, err := s.acquireBranchWrite("proj", "main")
		if err != nil {
			return
		}
		acquired <- release2
	}()

	// 「没拿到」只能观察一个窗口——这里等的不是「多久算够」，而是
	// 「这段时间里它确实没能进来」。
	select {
	case <-acquired:
		t.Fatal("同分支两个写者同时持有令牌——它们改的是同一棵树")
	case <-time.After(200 * time.Millisecond):
	}
	release1()
	// 放掉之后必须马上能拿到，否则是令牌丢了。
	select {
	case release2 := <-acquired:
		release2()
	case <-time.After(5 * time.Second):
		t.Fatal("放掉写令牌后第二个写者仍拿不到——令牌没被归还")
	}
}
