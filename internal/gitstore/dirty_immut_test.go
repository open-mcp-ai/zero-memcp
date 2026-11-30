package gitstore

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

// 已发布的 dirtyNode 必须不可变。
//
// 这条不变式是「读者不加锁也能安全遍历」的唯一依据。破坏它的方式很朴素：
// 拿到节点后原地改 n.set/n.del。Go 对 map 的并发读写在运行时是
// fatal error（concurrent map iteration and map write），进程直接退出，
// 没有 recover 机会。
//
// 用 -race 跑这条测试：写者持续写入、读者持续遍历，任何原地改都会被抓。
func TestDirtyNodeIsImmutableOncePublished(t *testing.T) {
	r := newTestRepo(t)
	// 仓库有后台写入协程；不关掉的话 t.TempDir 清理时目录还在被写，
	// 报 "directory not empty"。这不是测试逻辑失败，是没归还资源。
	defer func() { _ = r.Close() }()
	const ref = "zero"

	stop := make(chan struct{})
	var writer, reader sync.WaitGroup

	// 写者：持续写不同路径（每次都会 clone → 改 → 发布）。
	writer.Add(1)
	go func() {
		defer writer.Done()
		for i := 0; i < 120; i++ {
			p := fmt.Sprintf("d/%d.md", i)
			if err := r.Write(ref, p, []byte(fmt.Sprintf("body-%d", i)), ModeContent); err != nil {
				t.Errorf("write %s: %v", p, err)
				return
			}
		}
	}()

	// 读者：持续遍历同一目录的节点（DirtyChanges 会 range n.set / n.del）。
	reader.Add(1)
	go func() {
		defer reader.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if _, err := r.DirtyChanges(ref); err != nil {
					t.Errorf("DirtyChanges: %v", err)
					return
				}
				if _, _, err := r.ReadPathSHA(ref, "d/0.md"); err != nil {
					t.Errorf("ReadPathSHA: %v", err)
					return
				}
				time.Sleep(time.Millisecond) // 别把 CPU 烧光，留出交错窗口
			}
		}
	}()

	// 先等写者跑完（这段窗口里读写在重叠），再停读者。
	// 两个 goroutine 共用一个 WaitGroup 会死锁：读者要等 stop，
	// 而 stop 要等 wg.Wait() 返回。
	writer.Wait()
	close(stop)
	reader.Wait()
}
