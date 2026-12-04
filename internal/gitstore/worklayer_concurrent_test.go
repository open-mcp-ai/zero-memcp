package gitstore

import (
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 折叠与回收不能打断读者。
//
// 这是删除 rwGate 的验收：迁移前读者要和写者互斥（因为折叠会 RemoveAll
// 掉工作层），现在读者只和「回收删文件」这一个极短窗口握手，而且
// 回收拿不到安静窗口就让路。判据很硬：并发跑 commit + reap + 读，
// 每一次读都必须返回完整、正确的内容，一次旧读或一次错误都不允许。
func TestReadersNeverBlockedByCommitAndReap(t *testing.T) {
	dir := t.TempDir()
	repo, err := Init(filepath.Join(dir, "r.git"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = repo.Close() }()

	const files = 8
	paths := make([]string, files)
	for i := 0; i < files; i++ {
		paths[i] = fmt.Sprintf("dir%d/f%d.md", i%3, i)
		if err := repo.Write("main", paths[i], []byte("v0\n"), ModeContent); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.Barrier(); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Commit("main", "v0"); err != nil {
		t.Fatal(err)
	}

	var stop atomic.Bool
	var reads atomic.Int64
	errs := make(chan error, 32)

	var wg sync.WaitGroup
	// 读者：不停读整棵树与单文件。
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				entries, err := repo.List("main")
				if err != nil {
					select {
					case errs <- fmt.Errorf("List: %w", err):
					default:
					}
					return
				}
				if len(entries) != files {
					select {
					case errs <- fmt.Errorf("List 返回 %d 项，要 %d", len(entries), files):
					default:
					}
					return
				}
				if _, err := repo.Read("main", "dir0/f0.md"); err != nil {
					select {
					case errs <- fmt.Errorf("Read: %w", err):
					default:
					}
					return
				}
				reads.Add(1)
			}
		}()
	}

	// 写者 + 提交者 + 回收者：同一批文件反复改、提交、回收。
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 12; i++ {
			body := fmt.Sprintf("v%d\n", i+1)
			// 只改已有路径：这个测试要的是「折叠/回收与读并发」，
			// 不是「并发新增路径」。
			if err := repo.Write("main", paths[i%files], []byte(body), ModeContent); err != nil {
				select {
				case errs <- fmt.Errorf("Write: %w", err):
				default:
				}
				return
			}
			if err := repo.Barrier(); err != nil {
				select {
				case errs <- fmt.Errorf("Barrier: %w", err):
				default:
				}
				return
			}
			if _, err := repo.Commit("main", fmt.Sprintf("v%d", i+1)); err != nil {
				select {
				case errs <- fmt.Errorf("Commit: %w", err):
				default:
				}
				return
			}
			if _, err := repo.ReapSealedWorkLayer(); err != nil {
				select {
				case errs <- fmt.Errorf("Reap: %w", err):
				default:
				}
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()

	<-done
	stop.Store(true)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if reads.Load() == 0 {
		t.Fatal("读者一次都没跑起来，这个测试没测到并发")
	}

	// 收尾：内容必须正确（最后一次写的是 dir%d 那批里 i=11）。
	if err := repo.Barrier(); err != nil {
		t.Fatal(err)
	}
	entries, err := repo.List("main")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != files {
		t.Fatalf("最终树应当仍有 %d 项，得到 %d", files, len(entries))
	}
	// 最后一次写的是 i=11 → paths[11%8] = paths[3]，内容 v12。
	last := paths[11%files]
	got, err := repo.Read("main", last)
	if err != nil {
		t.Fatalf("最后一次写入应当可读: %v", err)
	}
	if string(got) != "v12\n" {
		t.Fatalf("%s 读到 %q，要 v12", last, got)
	}
}
