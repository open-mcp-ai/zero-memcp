package gitstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ReaderAtCloser 组合顺序读、随机读与关闭，供 packfile 按偏移检索。
type ReaderAtCloser interface {
	io.ReaderAt
	io.Reader
	io.Seeker
	io.Closer
}

// FS 抽象仓库的全部落盘动作。
//
// 为什么要有这一层：本地裸目录只是当前实现，而记忆底座最终要能在
// 共享块设备、对象存储适配层、乃至纯内存测试环境上跑同一套 Git 语义。
// 接口里刻意区分三种写，因为它们的**承诺不同**，不可合并：
//
//	WriteFile    直接覆写。读者可能看见半截，只用于一次性建档。
//	WriteAtomic  临时文件 + rename，不 fsync。读者只会看到完整旧版或
//	             完整新版；掉电最多退回上一版。ref、对象、工作层文件用它。
//	WriteDurable 临时文件 + fsync + rename + 目录 fsync。用于 pack/idx
//	             这类「事后不会再重算、丢了就得重新拉」的派生物。
//
// 区分这三档是有代价的：接口的调用者必须知道自己需要哪一档承诺。
// 但把三档压成一个 "Write"，要么在热路径上白付 fsync 的钱，
// 要么在最需要耐久性的地方悄悄丢数据。
type FS interface {
	ReadFile(path string) ([]byte, error)
	WriteFile(path string, data []byte, perm os.FileMode) error
	WriteAtomic(path string, data []byte, perm os.FileMode) error
	// WriteAtomicSync 在原子 rename 前 fsync 临时文件，但不 fsync 目录。
	WriteAtomicSync(path string, data []byte, perm os.FileMode) error

	// WriteAtomicWith 是 WriteAtomic 的流式版本：由 FS 负责临时文件的
	// 生命周期与 rename，调用方负责往 writer 里灌字节。
	// 松散对象要 zlib 压缩，只有拿到 io.Writer 才能边压边写，
	// 不该为了走接口而先把整对象压在内存里。
	WriteAtomicWith(path string, perm os.FileMode, fill func(io.Writer) error) error
	// WriteAtomicWithSync 是流式原子写入，rename 前 fsync 临时文件。
	WriteAtomicWithSync(path string, perm os.FileMode, fill func(io.Writer) error) error

	WriteDurable(path string, data []byte, perm os.FileMode) error

	// Append 把 data 追加到文件末尾（文件不存在则创建）。
	//
	// 必须是真正的 O_APPEND，不是「读出来 + 拼上 + 整体重写」。
	// 工作层用它把「写一条记忆」的成本从 O(工作层条目数) 降到 O(1)：
	// 实测同一目录连写 3000 条，整体重写的单条成本从 0.46ms 涨到 1.99ms
	// （累计 O(n²)），append 则是常数。
	//
	// 这里**不** fsync：绝大多数崩溃是进程崩溃而非断电，页缓存还在，
	// 数据不会丢。真正需要落盘的由 Repo.SyncDirtyNow 批量刷。
	Append(path string, data []byte, perm os.FileMode) error

	Remove(path string) error
	RemoveAll(path string) error
	Stat(path string) (os.FileInfo, error)
	MkdirAll(path string, perm os.FileMode) error
	ReadDir(path string) ([]os.DirEntry, error)
	WalkDir(root string, fn fs.WalkDirFunc) error

	// Open 打开文件用于流式读取。返回的接口带 Seek：
	// packfile 读取要先定位到对象偏移再解压，只给 io.Reader 做不到。
	Open(path string) (ReaderAtCloser, error)
}

// osFS 是直接基于操作系统文件系统的原生实现。
type osFS struct{}

func DefaultFS() FS { return osFS{} }

func (osFS) ReadFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}

func (osFS) WriteFile(path string, data []byte, perm os.FileMode) error {
	return os.WriteFile(path, data, perm)
}

func (osFS) WriteAtomic(path string, data []byte, perm os.FileMode) error {
	return writeAtomicNative(path, perm, false, false, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

func (osFS) WriteAtomicSync(path string, data []byte, perm os.FileMode) error {
	return writeAtomicNative(path, perm, true, false, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

func (osFS) WriteAtomicWith(path string, perm os.FileMode, fill func(io.Writer) error) error {
	return writeAtomicNative(path, perm, false, false, fill)
}

func (osFS) WriteAtomicWithSync(path string, perm os.FileMode, fill func(io.Writer) error) error {
	return writeAtomicNative(path, perm, true, false, fill)
}

func (osFS) Append(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func (osFS) WriteDurable(path string, data []byte, perm os.FileMode) error {
	return writeAtomicNative(path, perm, true, true, func(w io.Writer) error {
		_, err := w.Write(data)
		return err
	})
}

func writeAtomicNative(path string, perm os.FileMode, syncFile, syncDirectory bool, fill func(io.Writer) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	// 保持调用方要求的权限位；沿用原子写实现的语义，chmod 失败不能静默降级。
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}

	if err := fill(tmp); err != nil {
		tmp.Close()
		return err
	}
	if syncFile {
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := renameInto(tmpName, path); err != nil {
		return err
	}
	if syncDirectory {
		return syncDir(dir)
	}
	return nil
}

// renameAttempts 是 rename 的重试次数。
//
// Windows 上 MoveFileEx 有两种失败，Unix 的 rename 都没有：
//
//	目标只读       对象文件就是 0444，替换时报 Access is denied
//	目标正被打开   读者 os.ReadFile 期间替换，同样 Access is denied
//
// 两者都不是永久失败：前者清掉 READONLY 属性就能进，后者在微秒级结束
// （读者读完就关）。实测 CI（windows）两条都撞过：
//
//	persist object: rename …\objects\f8\.tmp-… …\objects\f8\e0804eaa…: Access is denied.
//	Commit: update ref: rename …\refs\heads\.tmp-… …\refs\heads\main: Access is denied.
//
// 所以这是一个**有上界**的重试：每轮失败后清一次目标权限（不删——删掉
// 旧文件再失败就把上一版内容弄丢了），退避 1ms 起。
const renameAttempts = 6

// renameInto 把 tmp 原子换到 path，按平台差异重试。
func renameInto(tmp, path string) error {
	var lastErr error
	for i := 0; i < renameAttempts; i++ {
		if err := os.Rename(tmp, path); err == nil {
			return nil
		} else {
			lastErr = err
		}
		// 清掉目标的 READONLY 属性：不删文件，旧内容仍然完整。
		_ = os.Chmod(path, 0o666)
		time.Sleep(time.Duration(i+1) * time.Millisecond)
	}
	// 最后的退路：确实换不进去（只读且清不掉权限）时，放开权限删掉再换。
	// 这是原实现的行为，保留它只为了不把已有的平台行为改差。
	if rmErr := removeReadOnly(path); rmErr == nil {
		if retryErr := os.Rename(tmp, path); retryErr == nil {
			return nil
		} else {
			return retryErr
		}
	}
	return lastErr
}

// removeReadOnly 把目标文件放开权限后删掉。
//
// Windows 上删只读文件会失败（POSIX 上删除只看目录权限，所以这一步在
// Unix 上通常多余但无害）。先 chmod 再删：chmod 失败不致命——可能文件
// 本来就可写，继续尝试删除；确实删不掉就把错误交回调用方，让它如实报错。
func removeReadOnly(path string) error {
	_ = os.Chmod(path, 0o666)
	err := os.Remove(path)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// isNotExist 判定错误是否表示文件/目录不存在。
//
// 为什么不直接调 os.IsNotExist：自定义 FS（内存、对象存储适配层）
// 会用 fmt.Errorf("%w", fs.ErrNotExist) 包装错误，而 os.IsNotExist
// 在某些 Go 版本或复杂包装链下可能判假。统一走 errors.Is 解包，
// 同时兜底 os.IsNotExist。
func isNotExist(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, fs.ErrNotExist) || os.IsNotExist(err)
}

// syncDir 的实现按平台分居：
//   - syncdir_unix.go：os.Open + Sync（Unix 目录是 fd，可以 fsync）
//   - syncdir_windows.go：CreateFile + FILE_FLAG_BACKUP_SEMANTICS
//     （Windows 上目录不是普通文件，只读句柄刷不动）

func (osFS) Remove(path string) error {
	return os.Remove(path)
}

func (osFS) RemoveAll(path string) error {
	return os.RemoveAll(path)
}

func (osFS) Stat(path string) (os.FileInfo, error) {
	return os.Stat(path)
}

func (osFS) MkdirAll(path string, perm os.FileMode) error {
	return os.MkdirAll(path, perm)
}

func (osFS) ReadDir(path string) ([]os.DirEntry, error) {
	return os.ReadDir(path)
}

func (osFS) WalkDir(root string, fn fs.WalkDirFunc) error {
	return filepath.WalkDir(root, fn)
}

func (osFS) Open(path string) (ReaderAtCloser, error) {
	return os.Open(path)
}

// ── 锁抽象 ────────────────────────────────────────────────────

// Locker 抽象仓库运行期的并发同步与互斥机制。
//
// 现在只剩两层：
//  1. 工作层目录锁：同目录串行重写，不同目录并发；
//  2. 分支提交令牌：同一分支只能有一个提交在进行，带超时。
//
// 原来还有第三层——工作层全局读写锁（读者共享 / 折叠独占）。它存在的
// 唯一理由是折叠会 RemoveAll 掉工作层文件，读者不能在那一刻经过。
// 现在 commit 只落折叠水位、不删文件，回收也只删「已在历史层里」的那些，
// 于是读者不再需要和写者互斥：这一层整块删掉了（见 dirty.go 的水位一节）。
type Locker interface {
	// LockNode 获取某分支某工作层目录的文件级令牌。
	// 返回错误表示等令牌超时——有持有者卡在磁盘 I/O 上。
	LockNode(ref, dir string) (unlock func(), err error)

	// AcquireCommitToken 获取某分支的提交互斥令牌。
	AcquireCommitToken(ref string, timeout time.Duration) (release func(), err error)
}

// localLocker 是单进程内的目录令牌 + 分支提交令牌。
//
// 历史上这里还有一个 rwGate（读者共享 / 折叠独占的两阶段闸门）：
// 写者拿一槽 channel 关掉新读者的大门，再等 activeReaders 归零。
// 它在实现上是正确的，但**等待没有上界**——写者卡在磁盘 I/O 上时，
// 读者会在 200µs 自旋里一直转下去，整个项目读不动、写不动，
// 而 /health 仍然说 ok。删它的方式不是加超时，而是让那个「必须独占」
// 的动作消失：commit 不再删工作层文件。
type localLocker struct {
	// nodeLocks 的值是一槽 channel 令牌，不是 *sync.Mutex。
	//
	// 差别在等待的上界：Mutex 的 Lock() 没有超时，持有者卡在磁盘 I/O
	// 时后来者永久阻塞；令牌用 select + 计时器，超时明确报错。
	nodeLocks sync.Map // normRef+"\x00"+dir -> chan struct{}
	commitTok sync.Map // normRef -> chan struct{} (cap 1)
}

func newLocalLocker() *localLocker {
	return &localLocker{}
}

func (l *localLocker) LockNode(ref, dir string) (func(), error) {
	key := normalizeRef(ref) + "\x00" + dir
	v, _ := l.nodeLocks.LoadOrStore(key, make(chan struct{}, 1))
	ch := v.(chan struct{})

	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	default:
	}
	// 慢路径给一个明确的上界，而不是无限期等下去。
	t := time.NewTimer(30 * time.Second)
	defer t.Stop()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-t.C:
		return nil, fmt.Errorf("node lock %q: 等令牌超时（30s），有持有者卡在磁盘 I/O 上", key)
	}
}

func (l *localLocker) AcquireCommitToken(normRef string, timeout time.Duration) (func(), error) {
	v, _ := l.commitTok.LoadOrStore(normRef, make(chan struct{}, 1))
	ch := v.(chan struct{})

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	select {
	case ch <- struct{}{}:
		var releaseOnce sync.Once
		return func() {
			releaseOnce.Do(func() { <-ch })
		}, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("timed out waiting to commit branch %s (previous commit held it longer than %v)", normRef, timeout)
	}
}
