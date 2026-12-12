package server

import "sync/atomic"

// backgroundRun 是一个后台循环的生命周期句柄。
//
// 只有循环真正的所有者持有它：start 成功的人拿到它，stop 成功的人关掉它。
type backgroundRun struct {
	stop chan struct{}
	kick chan struct{} // 容量 1：写入后请求尽快跑一次，满了就是已有待办
	// done 在循环真正退出时关闭。stop 只表达「请停」，不表达「已经停了」：
	// 循环可能正卡在一次 fetch/push 里，那还要几秒钟。关闭数据目录之前
	// 必须等这个信号，否则清理会撞上仍在写的 git 进程——在 Windows 上
	// 表现为 TempDir RemoveAll 报 "directory not empty"。
	done chan struct{}
}

// backgroundRunner 表达「最多只有一个实例在跑」的后台循环。
//
// 为什么不用 Mutex 包一个 stop/kick 字段：
//
//	Lock(); if stop != nil { Unlock(); return }; stop = ...; Unlock()
//
// 这段的「检查并置位」不是原子的 —— 它靠人保证两条 return 路径都配平了锁。
// 而 CompareAndSwap(nil, run) 把「检查 + 置位」合成一次原子操作，
// 对错当场可判，不需要跨行推理。
//
// 零值可用（未启动状态）。
type backgroundRunner struct {
	cur atomic.Pointer[backgroundRun]
}

// start 尝试成为唯一的所有者。返回 (run, true) 表示本次启动成功，
// 调用方负责起 goroutine 并在循环里读 run.stop / run.kick。
// 返回 (nil, false) 表示已经有一个在跑。
func (r *backgroundRunner) start() (*backgroundRun, bool) {
	run := &backgroundRun{
		stop: make(chan struct{}),
		kick: make(chan struct{}, 1),
		done: make(chan struct{}),
	}
	if !r.cur.CompareAndSwap(nil, run) {
		return nil, false
	}
	return run, true
}

// stopNow 停掉正在跑的循环并等它真正退出（若有）。可重复调用。
//
// 等它退出是必须的：后台循环会做 I/O（git fetch/push、写索引快照），
// 调用方紧接着就要关仓库、删数据目录。不等就是「一边删一边写」，
// 在 Windows 上表现为 TempDir RemoveAll 报 "directory not empty"，
// 在 Linux 上则是随机的一次 "cannot lock ref"。
func (r *backgroundRunner) stopNow() {
	if run := r.cur.Swap(nil); run != nil {
		close(run.stop)
		<-run.done
	}
}

// kick 请求尽快跑一次。非阻塞、自动去重；没在跑时静默忽略。
func (r *backgroundRunner) kick() {
	run := r.cur.Load()
	if run == nil {
		return
	}
	select {
	case run.kick <- struct{}{}:
	default:
		// 已有一笔待执行，全量追平一次就够，丢掉这笔请求。
	}
}

// finish 在「一次性任务」跑完之后释放所有权（不关 stop）。
//
// 与 stopNow 的区别：stopNow 是外部叫停，会关掉 stop 让人退出；
// finish 是任务自己干完了，只需要把占位清掉，让下一次 start 能成功。
//
// 用 CompareAndSwap 而不是 Store(nil)：如果期间有人 stopNow 之后又起了
// 新的一轮，cur 已经指向新的 run，直接 Store(nil) 会把新的那份所有权
// 抹掉——症状是「两个实例同时跑」，而它不会报任何错。
func (r *backgroundRunner) finish(run *backgroundRun) {
	r.cur.CompareAndSwap(run, nil)
}
