// Package gitstore 把裸 Git 仓库当成记忆的存储层。
//
// 对象格式自己实现（object.go，纯标准库 zlib + sha1），不调用 git 命令。
//
// 为什么不再调 git：
//   - 每次写要 fork 一个进程（20~50ms），而写入是热路径
//   - 依赖机器上装着 git，而记忆服务应该是一个可以直接跑的单二进制
//
// 为什么仍然用 Git 的对象格式：
//   - 内容寻址（SHA-1）本身就是幂等与去重的实现
//   - 外面的人用 `git log` / `git clone` 依然能看这个仓库
//   - 格式简单到用标准库三十行就能写对
//
// 打包与 Pack 还原全部纯 Go 内置（repack.go / pack.go / ingest.go）：
// 松散对象通过 Repack 打包为 pack + .idx v2，并能无缝被 git fsck 校验；
// 远端推送来的 packfile 在 IngestPack 展开为松散对象或由 pack 读取器直接按索引检索。
package gitstore

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Entry 是一棵树里的一个文件。
type Entry struct {
	// Path 是树内路径，例如 "2026-10-29/225550-local.md"。
	Path string
	// Mode 是 tree entry 的模式。
	Mode Mode
	// Size 是 blob 的字节数。
	Size int64
	// Hash 是 blob 的 SHA-1。
	Hash string
	// Time 是最后一次改动这个文件的提交时间（Unix 秒）。
	//
	// 它是「这条记忆是什么时候写的」在 Git 里的唯一来源——
	// 树本身不带时间，blob 也不带，只有 commit 带。取不到时为零值，
	// 调用方需要容忍（比如刚写入还没提交的条目）。
	Time int64
}

// Mode 是 tree entry 的模式。只保留我们真正会写的两种。
type Mode string

const (
	// ModeContent 是普通内容：进倒排索引，按需召回。
	ModeContent Mode = "100644"
	// ModeRule 是可执行位：表示「这条是规则」，可注入系统提示。
	//
	// 用 git 的可执行位表达这件事，而不是在文件里另写一份声明，
	// 是因为权限本来就该跟着内容走——写入的那一刻由写入者决定
	// 它是内容还是规则，而不是事后靠一个扫描器去猜。
	ModeRule Mode = "100755"
)

// Repo 是一个裸仓库。
type Repo struct {
	// Path 是仓库目录（通常以 .git 结尾）。
	Path string

	// dirtySyncPending 记录已写但未 fsync 的工作层文件（见 SyncDirtyNow）。
	dirtySyncPending sync.Map
	// treeCache 按 tree SHA 缓存解析好的树条目（sha -> []treeItem）。
	//
	// 为什么需要：findInTree 每次按路径读取都要逐层解压 tree 对象。一条
	// 分支下 5,000 个文件同处一个目录时，那个 tree 对象会被解压 5,000 次。
	// 实测单次 Read 因此要 1.147ms——对本地 SSD 慢了约两个数量级。
	//
	// 为什么不需要失效：tree 对象是内容寻址的，SHA 就是它的全部身份。
	// 树内容变了 SHA 就变，旧条目自然不会再被命中。所以这里没有 TTL、
	// 没有版本号、没有「改完记得清」。
	//
	// 上限 4096 个 tree：一棵 5,000 文件的目录树解析后约 200KB，
	// 4096 个够覆盖任何现实仓库的活跃工作集，超了就让新条目进不来
	// （已有的继续服务），内存有上界。
	treeCache sync.Map
	// treeCacheCount 记录已缓存的 tree 数量（sync.Map 没有 Len 的廉价版）。
	treeCacheCount atomic.Int64

	// dirtyCache 是工作层节点的进程内缓存（ref\x00dir -> *dirtyNode）。
	//
	// 没有它，每次写入都要把整个工作层文件读出来解析一遍算差量——
	// 实测 3000 条同目录写入，单条成本仍然从 0.24ms 涨到 1.15ms。
	// 有了它，写入是纯内存改一个 map + append 一行。
	dirtyCache sync.Map

	// fsBox / lockerBox 是懒初始化的原子槽。
	//
	// 原来用 mu 保护「为 nil 就赋值」——那是典型的「检查并置位」，
	// 靠人保证多条 return 路径配平锁。CompareAndSwap 把检查与置位
	// 合成一次原子操作，对错当场可判。
	fsBox     atomic.Pointer[fsHolder]
	lockerBox atomic.Pointer[lockerHolder]

	// lockCache 缓存「被锁的分支 → 加锁时的提交」。
	//
	// 为什么需要：BranchLocked 每次都要读一次锁文件，而它就在 allowed()
	// 的第一行——也就是**每一次权限判定都要付一次真实磁盘 syscall**。
	// Windows bind mount 上实测约 1.25ms/次。recall 曾经把权限过滤放在
	// 倒排扫描的内层，于是一次查询要跑几千上万次，11 秒全耗在这个读文件上。
	//
	// 为什么可以缓存：锁只有本进程会改（LockBranch / UnlockBranch），
	// 而数据目录由端口独占保证单实例（见 server.New）。两个失效点都在这两个
	// 函数里，改完置 nil 即可。
	//
	// 存的是「整份锁表」而不是单个分支：首次访问走一次目录，之后全部
	// 命中内存；只缓存单个分支的话，没被锁的分支（绝大多数）每查一次
	// 仍要回一次盘——而那恰好是最常见的情形。
	// lockTokPtr 是一槽 channel 令牌，串行化「读锁表 / 改锁表 / 失效缓存」。
	// 项目门禁禁止 sync.Mutex（internal/guard/nomutex_test.go），且令牌带
	// 超时上界，不会像 Lock() 那样无限等。
	lockTokPtr atomic.Pointer[chan struct{}]
	lockCache  atomic.Pointer[map[string]string]

	// reap 保护「回收删工作层文件」与「读者读文件」不重叠（见 dirty.go）。
	reap reapGate

	// writer 是单线程工作层写者。Write/Delete 只把任务投递进队列就返回；
	// Read/List/Commit 会排一个 barrier，保证此前已接受的任务先处理完。
	writerOnce sync.Once
	writerCh   chan dirtyTask
	// writerTok 是一槽 channel 令牌，串行化「入队 / 关闭 / barrier」这三种动作。
	// barrier 必须排在先前写入之后，这个顺序由令牌保证。
	//
	// 为什么不用 Mutex：下面三个函数每一个都有 3~5 条 return 路径，
	// 每条都必须记得 unlock。令牌配 defer 只有一条路径需要写对。
	writerTokPtr atomic.Pointer[chan struct{}]
	writerSize   atomic.Int64
	writerErr    error         // worker 累积的异步错误，下一次 barrier 返回并清空
	writerDown   chan struct{} // worker 退出后关闭，Close 等它
	writerDead   bool          // 队列已关，不再接受新投递
	patrol       patrolConfig
	// backpressure 统计队列满导致的等待次数（见 enqueue）。
	backpressure atomic.Int64
}

type fsHolder struct{ fs FS }
type lockerHolder struct{ locker Locker }

// writerTok 返回写者令牌（懒创建）。零值 Repo 也能用。
func (r *Repo) writerTok() chan struct{} {
	if p := r.writerTokPtr.Load(); p != nil {
		return *p
	}
	ch := make(chan struct{}, 1)
	if r.writerTokPtr.CompareAndSwap(nil, &ch) {
		return ch
	}
	return *r.writerTokPtr.Load()
}

// lockTok 返回锁表令牌（懒创建）。零值 Repo 也能用。
func (r *Repo) lockTok() chan struct{} {
	if p := r.lockTokPtr.Load(); p != nil {
		return *p
	}
	ch := make(chan struct{}, 1)
	if r.lockTokPtr.CompareAndSwap(nil, &ch) {
		return ch
	}
	return *r.lockTokPtr.Load()
}

// lockTableToken 取锁表令牌，返回释放函数。超时返回错误而不是无限等待。
func (r *Repo) lockTableToken(what string) (func(), error) {
	ch := r.lockTok()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	default:
	}
	t := time.NewTimer(5 * time.Second)
	defer t.Stop()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-t.C:
		return nil, fmt.Errorf("%s: 等锁表令牌超时（5s）", what)
	}
}

// lockWriter 取写者令牌，返回释放函数。超时后返回错误而不是无限等待。
func (r *Repo) lockWriter(what string) (func(), error) {
	ch := r.writerTok()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	default:
	}
	t := time.NewTimer(30 * time.Second)
	defer t.Stop()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-t.C:
		return nil, fmt.Errorf("%s: 等写者令牌超时（30s），有写者卡在落盘上", what)
	}
}

// dirtySyncPending 记录「已写但还没 fsync」的工作层文件路径。
//
// 为什么不每次写都 fsync：绝大多数崩溃是进程崩溃而不是断电，
// 页缓存还在，数据不会丢。真正需要防的是断电/内核崩，而那种情况
// 攒几秒批量刷一次就够了。每次写都 fsync 会把单条写入从
// 0.5ms 拖到几毫秒，而收益只在「恰好断电」这个窄窗口里。
//
// 实现用 sync.Map：路径之间互相独立，没有跨 key 不变量。
func (r *Repo) markDirtyForSync(path string) {
	r.dirtySyncPending.Store(path, struct{}{})
}

// SyncDirtyNow 把所有待刷盘的工作层文件 fsync 落盘，并清空待刷集合。
//
// 调用时机：后台维护环每几秒一次，以及 Close 之前。
// 目录项也要同步——新建的工作层文件只有目录项落盘后才真的存在。
func (r *Repo) SyncDirtyNow() error {
	var paths []string
	r.dirtySyncPending.Range(func(k, _ any) bool {
		paths = append(paths, k.(string))
		return true
	})
	if len(paths) == 0 {
		return nil
	}
	var firstErr error
	syncedDirs := map[string][]string{}
	for _, p := range paths {
		// 先认领，刷盘期间新登记的同一路径留给下一批。
		if _, ok := r.dirtySyncPending.LoadAndDelete(p); !ok {
			continue
		}
		if err := syncFile(p); err != nil {
			r.markDirtyForSync(p)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		dir := filepath.Dir(p)
		syncedDirs[dir] = append(syncedDirs[dir], p)
	}
	for d, files := range syncedDirs {
		if err := syncDir(d); err != nil {
			for _, p := range files {
				r.markDirtyForSync(p)
			}
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// syncFile 对单个已存在的文件做 fsync。
//
// 跨平台要点（Windows 11 实测，2026-11-21）：
// 必须用 os.O_WRONLY 打开，不能用 os.Open（只读）。Windows 的
// FlushFileBuffers 要求句柄带 GENERIC_WRITE，只读句柄直接返回
// ERROR_ACCESS_DENIED；而在 Unix 上只读 fd 也能 fsync。
// 如果用只读打开，Windows 上的工作层批量刷盘会报：
//
//	dirty sync <proj>: sync …\@.dirty: Access is denied.
//
// 不追加、不截断、不创建：纯粹为拿到一个可刷盘的句柄。
func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		if isNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()
	return f.Sync()
}

// FS 返回当前仓库使用的存储抽象。
func (r *Repo) FS() FS {
	if h := r.fsBox.Load(); h != nil {
		return h.fs
	}
	h := &fsHolder{fs: DefaultFS()}
	if r.fsBox.CompareAndSwap(nil, h) {
		return h.fs
	}
	return r.fsBox.Load().fs
}

// Locker 返回当前仓库使用的锁管理器。
func (r *Repo) Locker() Locker {
	if h := r.lockerBox.Load(); h != nil {
		return h.locker
	}
	h := &lockerHolder{locker: newLocalLocker()}
	if r.lockerBox.CompareAndSwap(nil, h) {
		return h.locker
	}
	return r.lockerBox.Load().locker
}

const (
	// dirtyQueueCapacity 是队列条数上限。
	//
	// 256 太少：一轮会话生成几十条推理链，或者批量导入脚本连写几千条，
	// worker 只要慢几毫秒，第 257 条就会被直接拒绝。调用方不想要失败，
	// 它只是发得比落盘快了一点。1024 条 × 平均几 KB 仍在几 MB 量级，
	// 内存代价可以忽略。
	dirtyQueueCapacity = 1024
	dirtyQueueMaxBytes = 64 << 20

	// dirtyQueueWaitTimeout 是队列满时的背压等待上限。
	//
	// 满了先等 worker 排水（通常几毫秒），而不是立刻把失败推给调用方。
	// 但必须有上限：磁盘真卡死或写满时，无限等待会让调用方挂在那里，
	// 那比报错更难排查。超时才报错，且错误里带上真实占用。
	dirtyQueueWaitTimeout = 5 * time.Second
)

// Open 打开一个裸仓库。目录不存在时报错，不自动创建——
// 「项目存在」是一个需要人明确决定的事，不该由一次读操作顺手造就。
func Open(path string) (*Repo, error) {
	return OpenWith(path, nil, nil)
}

// OpenWith 打开仓库并注入存储与锁实现。传 nil 使用本机默认实现。
//
// 注入必须发生在仓库开始对外服务之前：所有读写与加锁路径都从 Repo
// 上取同一对实现，中途替换会让两个写者各自持不同的锁。
func OpenWith(path string, storage FS, locker Locker) (*Repo, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if storage == nil {
		storage = DefaultFS()
	}
	if locker == nil {
		locker = newLocalLocker()
	}
	if _, err := storage.Stat(abs); err != nil {
		return nil, fmt.Errorf("repository %s: %w", abs, err)
	}
	for _, want := range []string{"HEAD", "objects"} {
		if _, err := storage.Stat(filepath.Join(abs, want)); err != nil {
			return nil, fmt.Errorf("%s is not a bare repository (missing %s)", abs, want)
		}
	}
	r := &Repo{Path: abs, patrol: defaultPatrol}
	if storage != nil {
		r.fsBox.Store(&fsHolder{fs: storage})
	}
	if locker != nil {
		r.lockerBox.Store(&lockerHolder{locker: locker})
	}
	// 工作层本身就是持久层，重启后直接生效；这里只清掉孤儿工作层
	// （所属分支已不存在）并统计还有多少改动等着折叠。
	// 失败不影响打开：工作层文件读不出来最多让那个目录退回历史层。
	_, _ = r.Recover()
	return r, nil
}

// unbornHEAD 是刚建好的仓库里 HEAD 的内容。
//
// 这里曾经是一个全局常量 DefaultBranch = "zero"，被新库 HEAD、挂载点
// 补全、git 协议 symref 三处当成「没人说就编一个」的默认值。它的危害
// 不是「默认值不好看」，是**把一个分支名当成了全局身份**：一个 weft
// 迁移过来只有 main 的库，写进去的东西落到了新建的 zero 分支上——
// 一条没人读、不同步、trees 看不见的分支，而写入报告成功。
//
// 现在的语义是 git 自己的 unborn HEAD：HEAD 指向一条**还不存在**的
// 分支，第一次写到那条分支时它自动成为真的。调用方不指定分支名时
// 就用这个值，它不可能是任何真实分支名（大写 + 下划线 + 冒号都不合法），
// 于是「没人说」这件事在仓库里是可见的，而不是被一个像模像样的
// 名字掩盖。
const unbornHEAD = "HEAD-UNBORN"

// HeadBranch 读仓库 HEAD 指向的分支名。
//
// 为什么需要它：不带 @branch 的地址（read <轮次目录>）要落到一条分支上，
// 而服务端此前一律用配置里的默认分支名。那个名字对新建仓库是对的，
// 对**迁移过来的仓库**不一定——weft 迁移后只有 main，而默认分支常量是
// "zero"，于是 read 报 not found，同一秒 ls / log 却都能列出这一轮
// （它们遍历全部树，不解析分支）。
//
// 那种不一致最难查：数据在、权限对、地址没打错，只有一个动词说没有。
//
// 两种情况返回空串，而且**调用方不许拿它去兜底成某个分支**：
//   - 读不到 HEAD（文件缺失、分离头）
//   - HEAD 指向 unbornHEAD（从没有人说过分支名）
//
// 注意这里**不**检查「那条分支存不存在」。unborn HEAD 正是「HEAD 说了
// 一个名字，而这个名字还不是真分支」——git 的 symbolic-ref 也照样回答
// 那个名字。要求它必须已存在，等于把「新仓库的第一次写入」这种正当
// 情况判成错误。曾经真实踩过的形状是 data.new/zero.git 的 HEAD 写着
// dev，而 dev 是条孤儿分支——那条分支是存在的，存在性检查根本救不了，
// 只能靠改仓库的 HEAD。
func (r *Repo) HeadBranch() string {
	raw, err := r.FS().ReadFile(filepath.Join(r.Path, "HEAD"))
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(raw))
	const pfx = "ref: refs/heads/"
	if !strings.HasPrefix(line, pfx) {
		return ""
	}
	name := strings.TrimPrefix(line, pfx)
	if name == "" || name == unbornHEAD {
		return ""
	}
	return name
}

// Init 初始化一个裸仓库，HEAD 留空（unborn）。
//
// 需要 HEAD 一出生就指向某条分支时用 InitOnBranch。
func Init(path string) (*Repo, error) {
	return InitWith(path, nil, nil)
}

// InitOnBranch 初始化裸仓库，并让 HEAD 指向 branch。
//
// branch 为空等同 Init。
func InitOnBranch(path, branch string) (*Repo, error) {
	r, err := InitWith(path, nil, nil)
	if err != nil {
		return nil, err
	}
	if err := r.SetHeadBranch(branch); err != nil {
		return nil, err
	}
	return r, nil
}

// SetHeadBranch 把 HEAD 指向 branch。空串表示回到 unborn。
//
// 只改 HEAD，不创建分支：unborn HEAD 的语义正是「指向一条还不存在的
// 分支」。写入路径在第一次提交后调用它，让 HEAD 变成真的。
func (r *Repo) SetHeadBranch(branch string) error {
	if branch == "" {
		branch = unbornHEAD
	}
	return r.FS().WriteAtomicSync(filepath.Join(r.Path, "HEAD"),
		[]byte("ref: refs/heads/"+branch+"\n"), 0o644)
}

// headUnborn 报告 HEAD 是否还没指向一条真实分支。
//
// 读不到 HEAD 也算 unborn：一个连 HEAD 都没有的目录，第一次提交就是它的
// 第一句话。
func (r *Repo) headUnborn() bool {
	return r.HeadBranch() == ""
}

// InitWith 初始化裸仓库并注入存储与锁实现。传 nil 使用本机默认实现。
//
// HEAD 写成 unborn：这里**不接受**默认分支名。想指定分支的调用方用
// InitOnBranch 或事后 SetHeadBranch——把分支名做成 Init 的参数，就等于
// 允许「初始化时随便给一个」，而那正是 DefaultBranch 的老毛病。
func InitWith(path string, storage FS, locker Locker) (*Repo, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if storage == nil {
		storage = DefaultFS()
	}
	if locker == nil {
		locker = newLocalLocker()
	}
	for _, d := range []string{
		filepath.Join(abs, "objects", "info"),
		filepath.Join(abs, "objects", "pack"),
		filepath.Join(abs, "refs", "heads"),
		filepath.Join(abs, "refs", "tags"),
	} {
		if err := storage.MkdirAll(d, 0o750); err != nil {
			return nil, err
		}
	}
	// HEAD 留空（unborn）。
	head := filepath.Join(abs, "HEAD")
	if _, err := storage.Stat(head); err != nil {
		if err := storage.WriteFile(head, []byte("ref: refs/heads/"+unbornHEAD+"\n"), 0o644); err != nil {
			return nil, err
		}
	}
	cfg := filepath.Join(abs, "config")
	if _, err := storage.Stat(cfg); err != nil {
		body := "[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = true\n"
		if err := storage.WriteFile(cfg, []byte(body), 0o644); err != nil {
			return nil, err
		}
	}
	desc := filepath.Join(abs, "description")
	if _, err := storage.Stat(desc); err != nil {
		_ = storage.WriteFile(desc, []byte("zero-memcp memory store\n"), 0o644)
	}
	return OpenWith(abs, storage, locker)
}

// ── refs ──────────────────────────────────────────────────────

func (r *Repo) refPath(ref string) string {
	return filepath.Join(r.Path, filepath.FromSlash(ref))
}

// Refs 列出全部 ref，按名字排序。
//
// 松散 ref（refs/ 下的文件）与打包 ref（packed-refs）合并返回。
// 只看目录是错的：git clone --bare、git gc、git pack-refs 都会把
// 分支从 refs/heads/* 文件挪进 packed-refs，目录当场变空——
// 而症状是「仓库明明有提交，服务报 0 个块」，不报错、不告警。
func (r *Repo) Refs(prefix string) ([]string, error) {
	out := map[string]bool{}

	root := filepath.Join(r.Path, "refs")
	err := r.FS().WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if isNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(r.Path, p)
		if rerr != nil {
			return nil
		}
		name := filepath.ToSlash(rel)
		if strings.HasPrefix(name, prefix) {
			out[name] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	for _, name := range r.packedRefs() {
		if strings.HasPrefix(name, prefix) {
			out[name] = true
		}
	}

	list := make([]string, 0, len(out))
	for name := range out {
		list = append(list, name)
	}
	sort.Strings(list)
	return list, nil
}

// packedRefs 读出 packed-refs 里的 ref 名（不含 peeled 行）。
func (r *Repo) packedRefs() []string {
	b, err := r.FS().ReadFile(filepath.Join(r.Path, "packed-refs"))
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
			continue
		}
		if _, name, ok := strings.Cut(line, " "); ok {
			out = append(out, name)
		}
	}
	return out
}

// refReadRetry 是 ref 文件的读重试次数。
//
// Windows 上 os.Rename 替换目标文件时，正读着那个文件的读者会拿到
// ERROR_SHARING_VIOLATION（"另一个程序正在使用此文件"）。那不是
// 「这个分支不存在」，而是「这一瞬间它正在被替换」——替换本身在微秒级
// 完成，所以重试几次就过去了。
//
// Unix 上 rename 是原子的，读者要么看到旧文件、要么看到新文件，
// 所以这条只对 Windows 有意义；放在这里是因为它是平台无关的重试，
// 而多等几毫秒只在出错路径上发生。
const refReadRetry = 5

// readRefFile 读一个 ref 文件，遇到瞬时错误时短暂重试。
func (r *Repo) readRefFile(path string) ([]byte, error) {
	var lastErr error
	for i := 0; i < refReadRetry; i++ {
		b, err := r.FS().ReadFile(path)
		if err == nil {
			return b, nil
		}
		if isNotExist(err) {
			return nil, err
		}
		lastErr = err
		time.Sleep(time.Millisecond)
	}
	return nil, lastErr
}

// Resolve 把一个 ref 名解析成 commit SHA。解析不到返回空串与 nil。
func (r *Repo) Resolve(ref string) (string, error) {
	// 越界名字不能悄悄变成「不存在」（那会把一次穿越尝试伪装成
	// 「这个分支还没建」），但合法名字的「不存在」是正常返回值。
	if err := ValidateBranch(strings.TrimPrefix(ref, "refs/")); err != nil {
		return "", err
	}
	// 允许简写：zero → refs/heads/zero
	cands := []string{ref}
	if !strings.HasPrefix(ref, "refs/") {
		cands = append([]string{"refs/heads/" + ref}, cands...)
	}
	for _, c := range cands {
		b, err := r.readRefFile(r.refPath(c))
		if err != nil {
			if isNotExist(err) {
				continue
			}
			// 读不到 ≠ 不存在。这里早先是 `continue`：任何读错误都当成
			// 「这个名字没这个 ref」，于是 Windows 上一次正常的提交
			// （rename 替换 ref 文件）会让并发读者拿到 "main is still empty"。
			// 实测就发生在 CI 的 windows job 上。
			return "", fmt.Errorf("read ref %s: %w", c, err)
		}
		v := strings.TrimSpace(string(b))
		if strings.HasPrefix(v, "ref: ") {
			return r.Resolve(strings.TrimSpace(strings.TrimPrefix(v, "ref: ")))
		}
		if err := validSHA(v); err == nil {
			return v, nil
		}
	}
	// 打包过的 ref 在 packed-refs 里
	if b, err := r.FS().ReadFile(filepath.Join(r.Path, "packed-refs")); err == nil {
		want := ref
		if !strings.HasPrefix(want, "refs/") {
			want = "refs/heads/" + want
		}
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
				continue
			}
			sha, name, ok := strings.Cut(line, " ")
			if ok && name == want {
				return sha, nil
			}
		}
	}
	return "", nil
}

// commitTokenTimeout 等待同分支提交排队的上限。
//
// 提交通常是毫秒级；等 30 秒说明前一个提交遭遇了致命阻塞
// （比如底层磁盘卡死），宁可报错放弃也不要无限期挂住调用者。
const commitTokenTimeout = 30 * time.Second

// acquireCommitToken 获取某分支的提交令牌（带超时）。
func (r *Repo) acquireCommitToken(normRef string) (func(), error) {
	return r.acquireCommitTokenFor(normRef, commitTokenTimeout)
}

func (r *Repo) acquireCommitTokenFor(normRef string, timeout time.Duration) (func(), error) {
	return r.Locker().AcquireCommitToken(normRef, timeout)
}

// updateRef 原子地更新一个 ref。
//
// 这里是所有「推进分支指针」的唯一出口，所以 ref 名校验也必须在这里：
// ref 名会直接变成 refs/ 下的文件路径，放任 "../../.." 进来
// 就能把文件写到仓库外面去（已验证：Fork 可以把 ref 写到 data 目录旁边）。
// 调用方（Commit / Fork / Tag）传的是拼好的完整 ref，逐个校验
// 会漏掉一个——入口统一校验才没有漏网的。
func (r *Repo) updateRef(ref, sha string) error {
	if err := validFullRef(ref); err != nil {
		return err
	}
	p := r.refPath(ref)
	dir := filepath.Dir(p)
	if err := r.FS().MkdirAll(dir, 0o750); err != nil {
		return err
	}
	return r.FS().WriteAtomicSync(p, []byte(sha+"\n"), 0o644)
}

// ── 读 ────────────────────────────────────────────────────────

// commitOf 解析某 ref 指向的提交。ref 为空或无提交时返回零值。
func (r *Repo) commitOf(ref string) (commitObj, error) {
	sha := ref
	// 如果不是 40 位 hex SHA，才当成 ref 解析。
	if validSHA(ref) != nil {
		resolved, err := r.Resolve(ref)
		if err != nil || resolved == "" {
			return commitObj{}, err
		}
		sha = resolved
	}
	typ, body, err := r.readObject(sha)
	if err != nil {
		return commitObj{}, err
	}
	if typ != "commit" {
		return commitObj{}, fmt.Errorf("%s is not a commit but %s", sha, typ)
	}
	return parseCommit(body), nil
}

// CreateOrphanCommit 基于当前分支的最新树创建一个没有父提交的孤儿 Commit。
//
// 这是「浅拷贝导出」的核心原语：历史链被彻底斩断，只保留这棵树的快照。
// 它不会推进本地现有分支的引用——只写出 Commit 对象并返回其 SHA，
// 供调用方按需推送到外部远端或临时命名。
func (r *Repo) CreateOrphanCommit(ref, message string) (commitSHA, treeSHA string, err error) {
	normRef := normalizeRef(ref)
	headSHA, err := r.Resolve(normRef)
	if err != nil || headSHA == "" {
		return "", "", fmt.Errorf("branch %q does not exist or has no commits", ref)
	}
	treeSHA, err = r.TreeOfCommit(headSHA)
	if err != nil {
		return "", "", fmt.Errorf("tree of commit %s: %w", headSHA[:min(8, len(headSHA))], err)
	}
	if message == "" {
		message = fmt.Sprintf("mem: snapshot of %s at %s", ref, time.Now().Format(time.RFC3339))
	}
	// 没有 parents：纯孤儿提交
	commitSHA, err = r.writeCommit(treeSHA, nil, message, time.Now())
	if err != nil {
		return "", "", fmt.Errorf("write orphan commit: %w", err)
	}
	return commitSHA, treeSHA, nil
}

// TreeOfCommit 返回某个提交指向的树 SHA。
//
// 传入空串（分支还没有任何提交）时返回空树 SHA，而不是报错：
// 「没有提交」是有确定答案的状态，它不是「未知」。
func (r *Repo) TreeOfCommit(sha string) (string, error) {
	if sha == "" {
		return EmptyTreeSHA, nil
	}
	c, err := r.commitOf(sha)
	if err != nil {
		return "", err
	}
	return c.Tree, nil
}

// List 列出某个分支下的全部条目（干净树 + 工作层覆盖）。
func (r *Repo) List(ref string) ([]Entry, error) {
	if err := r.syncDirtyWriter(); err != nil {
		return nil, fmt.Errorf("process dirty write queue: %w", err)
	}
	release, rerr := r.beginWorkLayerRead()
	if rerr != nil {
		return nil, rerr
	}
	defer release()
	nodes, err := r.unsealedNodes(ref)
	if err != nil {
		return nil, err
	}
	c, err := r.commitOf(ref)
	if err != nil {
		return nil, err
	}
	baseTree := c.Tree

	// 历史层：分支可能还没有任何提交，那就从空树开始。
	out := map[string]Entry{}
	if baseTree != "" {
		if err := r.loadTree(baseTree, "", out); err != nil {
			return nil, err
		}
	}

	// 工作层：把每个被改过的目录覆盖上去。
	//
	// 只在目录粒度做覆盖，不展开成路径 map：工作层文件里存的是
	// 「这个目录下的哪些名字被换成了什么」，与历史层一一对应。
	for _, dir := range sortedDirNames(nodes) {
		n := nodes[dir]
		prefix := ""
		if dir != "" {
			prefix = dir + "/"
		}
		// 目录被整体替换时，先把历史层里该目录下的旧条目清掉。
		for name := range n.set {
			delete(out, prefix+name)
		}
		for name, e := range n.set {
			path := prefix + name
			out[path] = Entry{
				Path: path,
				Mode: e.Mode,
				Hash: e.SHA,
				Time: r.objectTime(e.SHA),
			}
		}
		for name := range n.del {
			delete(out, prefix+name)
		}
	}

	list := make([]Entry, 0, len(out))
	for _, e := range out {
		list = append(list, e)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Path < list[j].Path })

	// 补上大小与提交时间
	times, _ := r.fileTimes(ref)
	for i := range list {
		if t, ok := times[list[i].Path]; ok {
			list[i].Time = t
		}
		if typ, body, err := r.readObject(list[i].Hash); err == nil && typ == "blob" {
			list[i].Size = int64(len(body))
		}
	}
	return list, nil
}

// Read 读出一个文件的全部内容（工作层优先）。
func (r *Repo) Read(ref, path string) ([]byte, error) {
	if err := r.syncDirtyWriter(); err != nil {
		return nil, fmt.Errorf("process dirty write queue: %w", err)
	}
	release, rerr := r.beginWorkLayerRead()
	if rerr != nil {
		return nil, rerr
	}
	defer release()
	path = filepath.ToSlash(path)
	normRef := normalizeRef(ref)
	dir, name := splitDirName(path)

	// ① 工作层优先：刚投递的内容也必须读得到。
	//    记忆服务最常见的动作就是「写一条，马上读回来确认」。
	n, err := r.loadDirtyNode(normRef, dir)
	if err != nil {
		return nil, err
	}
	if n != nil {
		if gone := n.del[name]; gone {
			return nil, fmt.Errorf("%s does not exist (deleted, not yet committed)", path)
		}
		if e, ok := n.set[name]; ok && e.Mode != "40000" {
			typ, body, err := r.readObject(e.SHA)
			if err != nil {
				return nil, err
			}
			if typ != "blob" {
				return nil, fmt.Errorf("%s is not a file but %s", path, typ)
			}
			return body, nil
		}
	}

	// ② 历史层
	c, err := r.commitOf(ref)
	if err != nil {
		return nil, err
	}
	if c.Tree == "" {
		return nil, fmt.Errorf("%s is still empty", ref)
	}
	item, err := r.findInTree(c.Tree, path)
	sha := item.sha
	if err != nil {
		return nil, err
	}
	if sha == "" {
		return nil, fmt.Errorf("%s does not exist", path)
	}
	typ, body, err := r.readObject(sha)
	if err != nil {
		return nil, err
	}
	if typ != "blob" {
		return nil, fmt.Errorf("%s is not a file but %s", path, typ)
	}
	return body, nil
}

// Stat 取单个路径的条目（路径、mode、大小、blob hash），不遍历整棵树。
//
// 为什么需要它：`List(ref)` 会展开整条分支（main.chat 有 5233 个路径），
// 而 write / delete 只需要知道「这一个文件现在长什么样」。
// 一次 write 为此走一遍全分支，实测 19 秒——规模越大越慢。
//
// findInTree 的复杂度是 O(路径深度)，与分支大小无关，这才是这里要的。
// 找不到时返回 (Entry{}, false, nil)：文件不存在不是错误。
func (r *Repo) Stat(ref, path string) (Entry, bool, error) {
	if err := r.syncDirtyWriter(); err != nil {
		return Entry{}, false, fmt.Errorf("process dirty write queue: %w", err)
	}
	release, rerr := r.beginWorkLayerRead()
	if rerr != nil {
		return Entry{}, false, rerr
	}
	defer release()
	path = filepath.ToSlash(path)
	normRef := normalizeRef(ref)
	dir, name := splitDirName(path)

	e := Entry{Path: strings.Trim(path, "/")}

	// ① 工作层优先：刚写入还没提交的文件也必须能 stat 到。
	n, err := r.loadDirtyNode(normRef, dir)
	if err != nil {
		return Entry{}, false, err
	}
	if n != nil {
		if gone := n.del[name]; gone {
			return Entry{}, false, nil
		}
		if it, ok := n.set[name]; ok && it.Mode != "40000" {
			e.Mode = it.Mode
			e.Hash = it.SHA
			if typ, body, rerr := r.readObject(it.SHA); rerr == nil && typ == "blob" {
				e.Size = int64(len(body))
			}
			e.Time = r.objectTime(it.SHA)
			return e, true, nil
		}
	}

	// ② 历史层
	c, err := r.commitOf(normRef)
	if err != nil {
		return Entry{}, false, err
	}
	if c.Tree == "" {
		return Entry{}, false, nil
	}
	item, err := r.findInTree(c.Tree, e.Path)
	sha := item.sha
	if err != nil {
		return Entry{}, false, err
	}
	if sha == "" {
		return Entry{}, false, nil
	}
	e.Hash = sha
	if typ, body, rerr := r.readObject(sha); rerr == nil && typ == "blob" {
		e.Size = int64(len(body))
	}
	e.Time = r.objectTime(sha)
	e.Mode = Mode(item.mode)
	return e, true, nil
}

// splitDirName 把树内路径拆成 (目录, 名字)。根目录返回 ""。
func splitDirName(path string) (string, string) {
	path = strings.Trim(path, "/")
	if i := strings.LastIndex(path, "/"); i >= 0 {
		return path[:i], path[i+1:]
	}
	return "", path
}

// findInTree 在树里按路径找 blob 的 SHA。
func (r *Repo) findInTree(treeSHA, want string) (treeItem, error) {
	items, err := r.treeItems(treeSHA)
	if err != nil {
		return treeItem{}, err
	}
	head, rest, hasSlash := strings.Cut(want, "/")
	for _, it := range items {
		if it.name != head {
			continue
		}
		if !hasSlash {
			if it.mode == "40000" {
				return treeItem{}, fmt.Errorf("%s is a directory", want)
			}
			return it, nil
		}
		if it.mode != "40000" {
			return treeItem{}, fmt.Errorf("%s is not a directory", head)
		}
		return r.findInTree(it.sha, rest)
	}
	return treeItem{}, nil
}

// ReadMany 批量读取。
func (r *Repo) ReadMany(ref string, paths []string) (map[string][]byte, error) {
	out := make(map[string][]byte, len(paths))
	for _, p := range paths {
		b, err := r.Read(ref, p)
		if err != nil {
			return nil, err
		}
		out[p] = b
	}
	return out, nil
}

// ── 写 ────────────────────────────────────────────────────────

type dirtyTask struct {
	op   byte // 'W' 或 'D'
	ref  string
	path string
	data []byte
	mode Mode
	size int64
	done chan error
}

func (r *Repo) initDirtyWriter() {
	r.writerOnce.Do(func() {
		r.writerCh = make(chan dirtyTask, dirtyQueueCapacity)
		r.writerDown = make(chan struct{})
		go r.dirtyWorker()
	})
}

func (r *Repo) dirtyWorker() {
	defer close(r.writerDown)
	for task := range r.writerCh {
		if task.done != nil {
			err := r.writerErr
			r.writerErr = nil
			task.done <- err
			continue
		}
		var err error
		if task.op == 'W' {
			err = r.applyDirtyWrite(task.ref, task.path, task.data, task.mode)
		} else if task.op == 'D' {
			err = r.applyDirtyDelete(task.ref, task.path)
		}
		if err != nil && r.writerErr == nil {
			r.writerErr = err
		}
		if task.size > 0 {
			r.writerSize.Add(-task.size)
		}
	}
}

// Barrier 等待工作层写入队列排空：返回时，此前投递的写入都已经落进工作层。
//
// 为什么需要它：Write 只承诺「已投递」（见其注释），而调用方往往要在
// 回包里写「ok」。只投递就回 ok 的后果实测过——put 回了 ok、路径也对，
// 但文件在磁盘和 git 里都不存在，commit 还说 "nothing pending"。
// 一次静默丢写比一次报错贵得多：报错会被重试，丢写没人知道。
func (r *Repo) Barrier() error {
	return r.syncDirtyWriter()
}

func (r *Repo) syncDirtyWriter() error {
	release, err := r.lockWriter("barrier")
	if err != nil {
		return err
	}
	if r.writerDead {
		down := r.writerDown
		release()
		if down != nil {
			<-down
		}
		// 已关闭的 worker 已经把队列排空了，磁盘工作层可直接读取；
		// 关闭时的异步错误由 Close 返回，不重复污染只读操作。
		return nil
	}
	r.initDirtyWriter()
	ch := make(chan error, 1)
	r.writerCh <- dirtyTask{done: ch}
	release()
	return <-ch
}

// Close 停止单线程写者：拒绝新投递、排空已接受的队列、等待落盘完成。
//
// 为什么不复用 commit 的分支令牌：Close 是全仓库生命周期事件，
// 与某条分支的提交排队无关；它要做的只是「队列关闸、存量刷完、
// goroutine 退出」。幂等：重复调用与「从未写过」都安全。
func (r *Repo) Close() error {
	release, lerr := r.lockWriter("close")
	if lerr != nil {
		return lerr
	}
	if r.writerDead {
		down := r.writerDown
		release()
		if down != nil {
			<-down
		}
		return nil
	}
	r.writerDead = true
	if r.writerCh == nil {
		release()
		return nil
	}
	down := r.writerDown
	close(r.writerCh)
	release()
	<-down
	// 关停前把待刷盘的工作层文件落盘：正常停机不该丢掉最后几条写入。
	if err := r.SyncDirtyNow(); err != nil && r.writerErr == nil {
		r.writerErr = err
	}
	// worker 已退出，不会再改 writerErr；返回关闭前尚未被 barrier
	// 观察到的最后一个异步写盘错误。
	return r.writerErr
}

// Write 把内容投递进工作层写入队列。
//
// 语义：只承诺「已投递」。不等待落盘，不等待提交，返回即表示
// 已进入单写者队列。若队列已满则报错拒绝（调用方知晓未被采纳）。
func (r *Repo) Write(ref, path string, data []byte, mode Mode) error {
	// 分支名在这里就要拦：工作层目录同样按它拼路径（dirty/<branch>/），
	// 越界写入不经过 ref 文件，updateRef 的校验管不到。
	if err := ValidateBranch(normalizeRef(ref)); err != nil {
		return err
	}
	if err := validPath(path); err != nil {
		return err
	}
	if mode == "" {
		mode = ModeContent
	}
	if mode != ModeContent && mode != ModeRule {
		return fmt.Errorf("invalid file mode %q", mode)
	}
	path = filepath.ToSlash(path)

	size := int64(len(data))
	cp := make([]byte, len(data))
	copy(cp, data)

	return r.enqueue(dirtyTask{op: 'W', ref: ref, path: path, data: cp, mode: mode, size: size})
}

// enqueue 把一条任务投进写者队列，队列满时先背压等待。
//
// 为什么不是「满了就报错」：写入是记忆服务的主动作，调用方（agent 插件、
// 批量导入、对端同步）几乎不可能自己实现「等一会儿再试」。一把拒绝就等于
// 让一次正常写入失败，而失败原因（队列满 256 条）对它毫无意义。
//
// 为什么要留超时：磁盘写满或卡死时，worker 永远排不出空位。无限等待会让
// 调用方永久挂住，那种故障比报错难排查一个数量级。5 秒足够吸收任何正常
// 抖动，之后如实报告。
func (r *Repo) enqueue(task dirtyTask) error {
	deadline := time.Now().Add(dirtyQueueWaitTimeout)
	waited := false
	for {
		release, lerr := r.lockWriter("enqueue")
		if lerr != nil {
			return lerr
		}
		if r.writerDead {
			release()
			return fmt.Errorf("repository %s is closed; refusing new writes", filepath.Base(r.Path))
		}
		r.initDirtyWriter()

		queued := len(r.writerCh)
		queuedSize := r.writerSize.Load()
		fits := queued < dirtyQueueCapacity && queuedSize+task.size <= dirtyQueueMaxBytes
		if fits {
			r.writerSize.Add(task.size)
			select {
			case r.writerCh <- task:
				release()
				return nil
			default:
				r.writerSize.Add(-task.size)
				fits = false
			}
		}
		release()

		if time.Now().After(deadline) {
			return fmt.Errorf("write queue stayed full for %s (%d pending / %d bytes, capacity %d / %d bytes); "+
				"the disk may be stalled or full", dirtyQueueWaitTimeout, queued, queuedSize,
				dirtyQueueCapacity, dirtyQueueMaxBytes)
		}
		if !waited {
			waited = true
			// 只在真的等过时才计数：正常路径不该产生任何可观测开销。
			// 这个计数是排查「写入变慢」的唯一线索——它会出现在 status 里。
			r.backpressure.Add(1)
		}
		// 让出令牌再睡：持有令牌睡会挡住所有其他写入者。
		time.Sleep(time.Millisecond)
	}
}

func (r *Repo) applyDirtyWrite(ref, path string, data []byte, mode Mode) error {
	normRef := normalizeRef(ref)
	dir, name := splitDirName(path)

	sha, err := r.writeObject("blob", data)
	if err != nil {
		return err
	}

	unlock, lerr := r.lockDirtyFile(normRef, dir)
	if lerr != nil {
		return lerr
	}
	defer unlock()

	n, err := r.loadDirtyNode(normRef, dir)
	if err != nil {
		return err
	}
	if n == nil {
		baseTree := ""
		if c, cerr := r.commitOf(normRef); cerr == nil {
			baseTree = c.Tree
		}
		items, cerr := r.cleanItemsAt(baseTree, dir)
		if cerr != nil {
			return cerr
		}
		n = startDirtyNode(items)
	} else {
		// 已发布的节点不可变：复制一份再改，见 dirtyNode.clone 的注释。
		n = n.clone()
	}
	n.set[name] = dirtyEntry{Mode: mode, SHA: sha}
	delete(n.del, name)
	return r.saveDirtyNode(normRef, dir, n)
}

func (r *Repo) applyDirtyDelete(ref, path string) error {
	normRef := normalizeRef(ref)
	dir, name := splitDirName(path)

	unlock, lerr := r.lockDirtyFile(normRef, dir)
	if lerr != nil {
		return lerr
	}
	defer unlock()

	n, err := r.loadDirtyNode(normRef, dir)
	if err != nil {
		return err
	}
	if n == nil {
		baseTree := ""
		if c, cerr := r.commitOf(normRef); cerr == nil {
			baseTree = c.Tree
		}
		items, cerr := r.cleanItemsAt(baseTree, dir)
		if cerr != nil {
			return cerr
		}
		n = startDirtyNode(items)
	} else {
		n = n.clone() // 同上：改副本
	}
	delete(n.set, name)
	n.del[name] = true
	return r.saveDirtyNode(normRef, dir, n)
}

// Flush 等待当前排队的全部写入完成落盘。
func (r *Repo) Flush() error {
	return r.syncDirtyWriter()
}

// Pending 返回某分支（或全部分支）待提交的条数。
//
// 「待提交」= 内容还没进 base 提交的那些（含墓碑），不是「工作层里有什么」——
// commit 之后工作层文件仍在，但水位认得出它们已折叠，不计入这里。
// 它是判断「要不要折叠」的唯一依据，不再有第二份内存账本。
func (r *Repo) Pending(ref ...string) int {
	_ = r.syncDirtyWriter()
	release, rerr := r.beginWorkLayerRead()
	if rerr != nil {
		return 0
	}
	defer release()
	return r.pendingOnDisk(ref...)
}

// pendingOnDisk 统计「还没折叠」的条目数。
//
// 只扫一遍：早先是「先 unsealedRefs 挑出分支，再对每个分支 unsealedDirs」，
// 同一批目录被 walk 两次、节点被 load 三次。
func (r *Repo) pendingOnDisk(ref ...string) int {
	count := func(name string) int {
		nodes, err := r.unsealedNodes(name)
		if err != nil {
			return 0
		}
		total := 0
		for _, n := range nodes {
			total += n.count()
		}
		return total
	}
	if len(ref) > 0 && ref[0] != "" {
		return count(normalizeRef(ref[0]))
	}
	branches, err := r.workLayerBranches()
	if err != nil {
		return 0
	}
	total := 0
	for _, name := range branches {
		total += count(name)
	}
	return total
}

// Commit 把工作层折叠成 Git 对象并推进 ref。
//
// 提交是一枚**书签**，不是一次搬运：它把工作层描述的内容折成对象、
// 推进 ref，然后记下「折了哪些文件、当时是什么内容」。工作层文件不动，
// 读的人因此不需要与写的人互斥（见 docs/DESIGN-WORKLAYER.md 第十二节）。
//
// 顺序（任一步崩溃都可重试，因为对象是内容寻址的）：
//
//	① 每个工作层目录 → 一个 tree 对象
//	② 自底向上把新 tree 挂进祖先目录
//	③ 写 commit 对象
//	④ 原子替换 ref          ← 唯一的提交点
//	⑤ 记折叠水位
//
// ④ 之后 ⑤ 之前崩溃：ref 已前进但水位没落。工作层文件照旧在，于是它
// 仍被算作待提交——下次 Commit 认出「内容已经在 ref 里」，只补水位、
// 不再造一个空提交。回收是独立动作，晚一点发生没有正确性代价。
func (r *Repo) Commit(ref, message string) (string, error) {
	normRef := normalizeRef(ref)
	// 折叠要读 dirty/<branch>/ 并推进 refs/heads/<branch>，两处都拼路径。
	if err := ValidateBranch(normRef); err != nil {
		return "", err
	}
	if err := r.syncDirtyWriter(); err != nil {
		return "", err
	}

	release, err := r.acquireCommitToken(normRef)
	if err != nil {
		return "", err
	}
	defer release()

	leave, err := r.beginWorkLayerRead()
	if err != nil {
		return "", err
	}
	defer leave()
	// 用磁盘内容折叠，不信缓存。
	//
	// 这里丢掉该分支的节点缓存有两条理由：
	//   - barrier 已经把本进程的写队列排空，磁盘是权威状态；
	//   - 同一进程里可能存在**另一个** Repo 对象指向同一个仓库目录
	//     （测试、以及任何绕过 ProjectStore 直接 Init 的代码），
	//     它的写入不会通知这里的缓存。迁移前这个问题被「提交后
	//     RemoveAll + dropDirtyCache」掩盖着；现在文件留在原地，
	//     陈旧的缓存会让折叠漏掉内容，而漏掉的内容再也不会被折进去。
	r.dropDirtyCache(normRef)

	// 只折叠「还没折叠」的目录：内容与水位一致的目录已经进了 base，
	// 再折一次结果相同，但会把水位算乱、把提交时间浪费在没变的东西上。
	nodes, err := r.unsealedNodes(normRef)
	dirs := sortedDirNames(nodes)
	if err != nil {
		return "", err
	}
	if len(dirs) == 0 {
		return "", nil
	}

	oldCommit, err := r.Resolve(normRef)
	if err != nil {
		return "", err
	}
	baseTree := ""
	if oldCommit != "" {
		old, cerr := r.commitOf(normRef)
		if cerr != nil {
			return "", cerr
		}
		baseTree = old.Tree
	}

	// 折叠：工作层目录 + 它们的全部祖先，按深度降序（先算最深的子目录，
	// 再算它的父目录），逐层把新 tree SHA 挂上去。
	//
	// 为什么必须包含祖先：写 a/b/c.md 只会让 a/b 变成待提交，但 a 和根
	// 的 tree 指针也得跟着换，否则新内容在历史上隐形。
	needed := map[string]bool{}
	for _, dir := range dirs {
		needed[dir] = true
		for d := dir; d != ""; {
			parent, _ := splitDirName(d)
			if parent == d {
				break
			}
			needed[parent] = true
			d = parent
		}
	}
	toFold := make([]string, 0, len(needed))
	for d := range needed {
		toFold = append(toFold, d)
	}
	sortDirtyDirsDeepFirst(toFold)

	patched := map[string]string{}
	// folded 记录这一次折叠消费的节点：折叠成功后按它们落水位。
	// 只记「有事实」的节点（count>0），空节点没有标水位的意义。
	folded := map[string]*dirtyNode{}
	for _, dir := range toFold {
		items, cerr := r.cleanItemsAt(baseTree, dir)
		if cerr != nil {
			return "", cerr
		}
		n := nodes[dir]
		if n != nil && n.count() > 0 {
			folded[dir] = n
		}
		items = applyDirty(items, n)
		// 子目录已经算出新 SHA，最后叠上：新内容不能被子目录里的
		// 旧指针盖回去。非空子目录与文件同名时报错，保留待提交改动。
		items, err = patchChildDirs(items, dir, patched)
		if err != nil {
			return "", err
		}

		sha, werr := r.writeTreeItems(items)
		if werr != nil {
			return "", werr
		}
		patched[dir] = sha
	}
	rootSHA, ok := patched[""]
	if !ok {
		rootSHA = baseTree
	}

	// 折叠结果与当前树一模一样时，不要写空提交，只补水位。
	//
	// 这不是理论情况：④ 之后、⑤ 之前崩溃（或被拒的写入在重试时被折叠）
	// 会留下「ref 已前进、水位没落」的形态，此时工作层仍被算作待提交。
	// 没有这条判定，每次重试都多一个内容相同的 commit，而 Pending 永不为零。
	if rootSHA == baseTree && oldCommit != "" {
		// 内容已经在 base 里（上一次折叠成功但水位没落，或清理没跑）。
		// 落水位即可让回收接管；工作层本身一个字节都不动。
		_ = r.sealFolded(normRef, oldCommit, folded)
		return oldCommit, nil
	}

	// ③ 写 commit
	//
	// **无父提交**：每次折叠都顶掉旧 commit，而不是接在它后面。
	//
	// 为什么可以不要历史：同步靠工作层实时进行，commit 只是
	// 「此刻内容的一个可达名字」（见 docs/DESIGN-WORKLAYER.md：
	// commit 从同步前提降级为历史书签）。既然只是书签，就不该越积越多。
	//
	// 代价是实测过的：每 3 小时一个父提交，每个分支一年就是 2,920 个
	// commit，树对象跟着涨，pack 里旧 blob 永远删不掉。实测 2026-12-05
	// 全库 164 MB pack 里，去重后只剩 110 MB——那 54 MB 就是历史。
	//
	// 需要历史时（推 GitHub、对外展示）用 git 自己那套：
	// 在那里临时 commit / amend，本地存储不参与。
	var parents []string
	commitSHA, err := r.writeCommit(rootSHA, parents, message, time.Now())
	if err != nil {
		return "", err
	}

	wasUnborn := r.headUnborn()
	// ④ 唯一的提交点
	if err := r.updateRef("refs/heads/"+normRef, commitSHA); err != nil {
		return "", fmt.Errorf("update ref: %w", err)
	}
	// HEAD 还是 unborn 时，这条分支就是它。
	//
	// unborn HEAD 的语义：新库的 HEAD 指向一条还不存在的分支，第一次
	// 写进去它就成真。没有这一步，新库永远 HEAD 指着一串占位字符，
	// 而不带 @branch 的读法只能报错。
	//
	// 只在 unborn 时才改：已经有 HEAD 的库不该因为往另一条分支上提交
	// 就静默改掉自己的 HEAD。
	if wasUnborn {
		_ = r.SetHeadBranch(normRef)
	}

	// ⑤ 记折叠水位（不是删工作层）。
	//
	// 书签不消费主体：commit 只承诺「此刻的内容已经进了历史层」，
	// 工作层保留原样。回收是独立的、按预算触发的动作（ReapSealedWorkLayer），
	// 而且只删「内容与水位一致」的文件，所以这里失败也不会有任何数据问题——
	// 最坏情况是工作层暂时不缩，下一次折叠重标一次水位。
	_ = r.sealFolded(normRef, commitSHA, folded)
	return commitSHA, nil
}

// sortDirtyDirsDeepFirst 按深度降序排（深的在前）。
func sortDirtyDirsDeepFirst(dirs []string) {
	sort.Slice(dirs, func(i, j int) bool {
		di, dj := strings.Count(dirs[i], "/"), strings.Count(dirs[j], "/")
		if di != dj {
			return di > dj
		}
		return dirs[i] > dirs[j]
	})
}

// patchChildDirs 把已经被折叠过的直接子目录替换成新的 tree SHA；
// 折叠过程中新建出来的子目录原本不在这一层里，补上。
//
// 空 tree 不挂：内容树按定义只含文件，把删空的目录固化成空 tree
// 会让提交树永远带着一串空目录（实测 zero@record 攒了 15,117 个）。
func patchChildDirs(items []treeItem, dir string, patched map[string]string) ([]treeItem, error) {
	byName := make(map[string]treeItem, len(items))
	for _, it := range items {
		byName[it.name] = it
	}
	prefix := ""
	if dir != "" {
		prefix = dir + "/"
	}
	for child, sha := range patched {
		if !strings.HasPrefix(child, prefix) || child == dir {
			continue
		}
		rest := strings.TrimPrefix(child, prefix)
		if strings.Contains(rest, "/") {
			continue
		}
		if old, ok := byName[rest]; ok && old.mode != "40000" {
			if sha != EmptyTreeSHA {
				return nil, fmt.Errorf("file and directory conflict at %s", child)
			}
			continue
		}
		if sha == EmptyTreeSHA {
			delete(byName, rest)
			continue
		}
		byName[rest] = treeItem{mode: "40000", name: rest, sha: sha}
	}
	out := make([]treeItem, 0, len(byName))
	for _, it := range byName {
		out = append(out, it)
	}
	return out, nil
}

// writeTreeItems 把一组条目写成一个 tree 对象。
func (r *Repo) writeTreeItems(items []treeItem) (string, error) {
	if len(items) == 0 {
		return r.writeObject("tree", nil)
	}
	return r.writeObject("tree", serializeTree(items))
}

// objectTime 取一个对象文件的修改时间（Unix 秒），取不到返回 0。
func (r *Repo) objectTime(sha string) int64 {
	if err := validSHA(sha); err != nil {
		return 0
	}
	info, err := r.FS().Stat(r.objectPath(sha))
	if err != nil {
		return 0
	}
	return info.ModTime().Unix()
}

// ── 历史 ──────────────────────────────────────────────────────

// CommitInfo 是一条提交摘要。
type CommitInfo struct {
	SHA     string
	When    time.Time
	Message string
}

// Log 返回最近 n 条提交（n<=0 表示全部）。
func (r *Repo) Log(ref string, n int) ([]CommitInfo, error) {
	sha, err := r.Resolve(ref)
	if err != nil || sha == "" {
		return nil, err
	}
	var out []CommitInfo
	for sha != "" && (n <= 0 || len(out) < n) {
		typ, body, err := r.readObject(sha)
		if err != nil {
			break
		}
		if typ != "commit" {
			break
		}
		c := parseCommit(body)
		out = append(out, CommitInfo{SHA: sha, When: c.When, Message: strings.TrimSpace(c.Message)})
		if len(c.Parents) == 0 {
			break
		}
		sha = c.Parents[0]
	}
	return out, nil
}

// fileTimes 返回每个路径最后一次被改动的提交时间。
//
// 踩过的坑（2026-11-13，hub 起不来，CPU 100% 十分钟、端口永不监听）：
// 旧实现是 `Log(ref, 0)` 取全部历史，然后**对每个 commit 都把整棵树
// 展开成 path map**——复杂度 O(commits × files)。在 inbox 这种
// 「一条消息一个 commit」的流水分支上是 2052 × 4520 ≈ 900 万次树项遍历，
// 而且每次都要从 pack 里解压对象。启动时它在 Reload 里跑，`net.Listen`
// 排在后面，症状就是「进程活着、内存涨、端口永远不开、日志一行没有」。
//
// 现在的做法：沿 first-parent 链走，用 diffTree 比较相邻两棵树。
// diffTree 对相同子树按 SHA 短路，所以每个 commit 的开销等于**它实际
// 改动的路径数量**而不是仓库总文件数；总复杂度 O(changes)。
// 一旦所有现存路径都拿到了时间就提前结束，不需要走完整段历史。
// FileTimes 是 fileTimes 的导出形式（服务端的按日锚点要用它）。
func (r *Repo) FileTimes(ref string) (map[string]int64, error) { return r.fileTimes(ref) }

func (r *Repo) fileTimes(ref string) (map[string]int64, error) {
	normRef := normalizeRef(ref)
	tipSHA, err := r.Resolve(normRef)
	if err != nil || tipSHA == "" {
		return map[string]int64{}, nil
	}
	tip, err := r.commitOf(tipSHA)
	if err != nil {
		return nil, err
	}
	if tip.Tree == "" {
		return map[string]int64{}, nil
	}

	// 只需要给「现在还存在」的路径定时间。已删除的历史路径对调用方没用，
	// 拿它们当提前结束条件会让循环退化成走完全部历史。
	wanted := map[string]bool{}
	if err := r.collectPaths(tip.Tree, "", wanted); err != nil {
		return nil, err
	}
	if len(wanted) == 0 {
		return map[string]int64{}, nil
	}

	// 锚点：某个 commit 上「每个路径的时间已经是多少」。
	//
	// 纯 tag 只能截断指针，走到那里仍然不知道更早的历史——所以锚点
	// 必须带着数据。有了它，遍历只需要覆盖「锚点之后」那一段。
	// 实测 main.chat（1,506 commit / 3,042 文件）就这么从 8.29s 降到毫秒级。
	cp, _ := r.LatestDailyCheckpoint(normRef)
	out := map[string]int64{}
	if cp != nil && cp.Commit == tipSHA {
		// tip 就是锚点：零遍历。
		cp.pick(wanted, out)
		if len(out) >= len(wanted) {
			return out, nil
		}
	}

	// 防御性上限：仓库再长也不该让启动无限期卡住。
	// 走到上限时剩下的路径回退到零值（调用方会改用正文里的 at:/created:）。
	const maxCommits = 200000

	cur := tip
	curSHA := tipSHA
	for i := 0; i < maxCommits; i++ {
		// 命中锚点：把剩余路径的时间一次补齐，停止回溯。
		// 锚点里的时间对它记录的那个 commit 永久成立，所以可以放心用。
		if cp != nil && curSHA == cp.Commit {
			cp.pick(wanted, out)
			if len(out) >= len(wanted) {
				break
			}
		}

		parentTree := ""
		var parent *commitObj
		if len(cur.Parents) > 0 {
			pc, perr := r.commitOf(cur.Parents[0])
			if perr != nil {
				return nil, perr
			}
			parent = &pc
			parentTree = pc.Tree
		}

		var changes []Change
		if err := r.diffTree(parentTree, cur.Tree, "", &changes); err != nil {
			return nil, err
		}
		for _, ch := range changes {
			if ch.Kind == "deleted" {
				continue
			}
			if !wanted[ch.Path] {
				continue
			}
			if _, ok := out[ch.Path]; ok {
				continue
			}
			out[ch.Path] = cur.When.Unix()
		}
		if len(out) >= len(wanted) || parent == nil {
			break
		}
		curSHA = cur.Parents[0]
		cur = *parent
	}

	// 这里**不写**锚点：fileTimes 是读路径（List 会调它），
	// 读路径里写对象会让人无法解释「为什么读一次就多出来几个对象」。
	// 锚点由写入侧按天打（见 Server.maybeWriteDailyCheckpoint）。
	return out, nil
}

// collectPaths 把一棵树里的全部文件路径收进 set，用于计算「还差哪些路径」。
func (r *Repo) collectPaths(sha, prefix string, out map[string]bool) error {
	if sha == "" {
		return nil
	}
	typ, body, err := r.readObject(sha)
	if err != nil {
		return err
	}
	if typ != "tree" {
		return fmt.Errorf("object %s is not a tree but %s", sha, typ)
	}
	items, err := parseTree(body)
	if err != nil {
		return err
	}
	for _, it := range items {
		full := it.name
		if prefix != "" {
			full = prefix + "/" + it.name
		}
		if it.mode == "40000" {
			if err := r.collectPaths(it.sha, full, out); err != nil {
				return err
			}
			continue
		}
		out[full] = true
	}
	return nil
}

// Fork 从 from 分支复制出 to 分支（零字节：只写一个 ref）。
func (r *Repo) Fork(from, to string) error {
	// from 要读、to 要写，两个名字都会变成 refs/heads/ 下的文件路径。
	if err := ValidateBranch(normalizeRef(to)); err != nil {
		return fmt.Errorf("invalid target branch name: %w", err)
	}
	if err := ValidateBranch(normalizeRef(from)); err != nil {
		return fmt.Errorf("invalid source branch name: %w", err)
	}
	normTo := normalizeRef(to)
	release, err := r.acquireCommitToken(normTo)
	if err != nil {
		return err
	}
	defer release()

	sha, err := r.Resolve(from)
	if err != nil {
		return err
	}
	if sha == "" {
		return fmt.Errorf("branch %s does not exist", from)
	}
	// 重置/分叉时把目标分支的工作层清掉：重置就是放弃所有未提交状态，
	// 继承源分支的纯净快照。不清掉的话，之前没提交的写入会叠加在
	// 新快照上，看起来像「没重置干净」。
	_ = r.clearDirtyRef(normTo)
	return r.updateRef("refs/heads/"+normTo, sha)
}

// BlobHash 算出这段内容的 blob SHA-1，不写入对象库。
func (r *Repo) BlobHash(data []byte) (string, error) {
	h := sha1OfBlob(data)
	return h, nil
}

// ── 校验 ──────────────────────────────────────────────────────

// validateSegments 是「名字变路径」的唯一判据。
//
// 分支名、tag 名、远端名、项目名、树内路径，最终都是仓库目录下的
// 路径片段。它们的规则本来是同一套，却被抄成了四份
// （validRef、validFullRef、validPath、auth 里的两个 Validate*），
// 于是每加一条限制都要记得改四处——而漏改一处的结果是
// 「某个入口能写、另一个入口不能写」，这种不一致比规则本身更危险。
//
// 只在一处实现之后，「什么名字是合法的」只有一种答案。
func validateSegments(kind, name string, allowSlash bool) error {
	if name == "" {
		return fmt.Errorf("%s must not be empty", kind)
	}
	if strings.ContainsRune(name, 0) {
		return fmt.Errorf("%s must not contain NUL: %q", kind, name)
	}
	// ~ ^ 是 Git 的 revision 语法字符，放进去会让 ref 名与命令行解析冲突。
	// 空格与 : ? * [ \ 同时被 Git 与 Windows 拒绝。
	if strings.ContainsAny(name, " ~^:?*[\\") {
		return fmt.Errorf("%s must not contain space ~ ^ : ? * [ \\ and similar: %q", kind, name)
	}
	// Windows 保留字符：同一份记忆要在三个平台上路径一致，一律拒绝。
	if strings.ContainsAny(name, `"<>|`) {
		return fmt.Errorf("%s must not contain \" < > | and similar: %q", kind, name)
	}
	if strings.ContainsAny(name, "\n\r\t") {
		return fmt.Errorf("%s must not contain control characters: %q", kind, name)
	}
	if strings.Contains(name, "..") {
		return fmt.Errorf("%s must not contain ..: %q", kind, name)
	}
	if strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") {
		return fmt.Errorf("%s must not start or end with /: %q", kind, name)
	}
	if !allowSlash && strings.Contains(name, "/") {
		return fmt.Errorf("%s must not contain a path separator: %q", kind, name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" {
			return fmt.Errorf("%s must not contain an empty segment: %q", kind, name)
		}
		if seg == "." || seg == ".." {
			return fmt.Errorf("%s must not contain . or .. segments: %q", kind, name)
		}
		// 以 . 开头：Git 自己就禁止；而且 "....//...." 这类绕法的每一段
		// 都是「. 加尾巴」，不是字面 ".."，路径解析后却仍回到上级。
		if strings.HasPrefix(seg, ".") {
			return fmt.Errorf("no segment of %s may start with .: %q", kind, name)
		}
		if strings.HasSuffix(seg, ".") {
			return fmt.Errorf("no segment of %s may end with .: %q", kind, name)
		}
	}
	return nil
}

// ValidateName 校验一个会变成文件名的名字。allowSlash 区分两类：
// 分支/tag/远端/项目名允许层级（feat/x、blackegg/me）；
// 用户名与凭证名不进目录树，一个斜杠就是越界。
func ValidateName(kind, name string, allowSlash bool) error {
	return validateSegments(kind, name, allowSlash)
}

// ValidateBranch 校验逻辑分支名（归一化后的短名，如 "zero"、"feat/x"）。
func ValidateBranch(ref string) error { return validateSegments("ref", ref, true) }

// ValidateRepoName 校验项目（裸仓库）名，允许多层如 "blackegg/me"。
func ValidateRepoName(name string) error { return validateSegments("project name", name, true) }

// ValidateCredName 校验用户名/凭证名：它们不进目录树，不允许斜杠。
func ValidateCredName(name string) error { return validateSegments("name", name, false) }

// validPath 校验树内路径。
//
// 跨平台归一化：树内路径标准一律是正斜杠 /。Windows 上通过
// filepath.Join 拼出来的路径会带反斜杠 \，如果不归一化，
// 校验里的 strings.ContainsAny(..., "\\") 会把系统的路径分隔符
// 当成非法字符拒绝掉（TestPackReadCompatibility / TestDirtyWriteUsesInProcessCache
// 在 Windows CI 上当场暴露）。
//
// 归一化在进入校验之前做，所以 "day/000.md" 合法、"day\000.md"
// 在 Windows 上被归一化为 "day/000.md" 同样合法。
func validPath(path string) error {
	path = filepath.ToSlash(path)
	return validateSegments("path", path, true)
}

// validFullRef 校验一个完整 ref，并限制到本仓库使用的命名空间。
func validFullRef(ref string) error {
	if !strings.HasPrefix(ref, "refs/") {
		return fmt.Errorf("ref must start with refs/: %q", ref)
	}
	if err := ValidateBranch(strings.TrimPrefix(ref, "refs/")); err != nil {
		return err
	}
	for _, ns := range []string{"refs/heads/", "refs/tags/", "refs/remotes/", "refs/archived/"} {
		if strings.HasPrefix(ref, ns) {
			return nil
		}
	}
	return fmt.Errorf("refusing to write ref %q: only refs/heads, refs/tags, refs/remotes and refs/archived are allowed", ref)
}

// normalizeRef 把 "refs/heads/x" 归一成 "x"。
func normalizeRef(ref string) string {
	return strings.TrimPrefix(ref, "refs/heads/")
}

// ── 工作层恢复 ──────────────────────────────────────────────────
//
// 工作层本身就是持久层：每个被改过的目录一个文件，改了就原子替换。
// 于是「恢复」不需要任何日志格式——扫一遍 dirty/<branch>/ 就够了，
// 每个文件的内容就是那个目录的当前覆盖。
//
// 这与旧版 WAL 的差别值得记下来：WAL 记的是「发生过什么」（事件流），
// 恢复要重放、要校验 CRC、要在坏行处截断。工作层文件记的是「现在是什么」
// （状态快照），恢复只是读，没有重放，也没有「半行毒化后续记录」
// 这类问题——一个坏文件最多让那个目录退回历史层。

// RecoveryResult 报告一次启动恢复的概况。
type RecoveryResult struct {
	// Refs 是仍有未提交内容的逻辑分支名。
	Refs []string
	// Dirs 是恢复出来的工作层目录数。
	Dirs int
	// Entries 是工作层里被改动过的名字总数（含墓碑）。
	Entries int
}

// Recover 扫描工作层，报告还有哪些分支有待折叠的改动。
//
// 它不改任何东西：工作层文件已经是权威状态，重启后直接生效。
// 唯一做的是清理「孤儿工作层文件」——那些所属分支连 ref 都不存在的目录
// （比如分支被 archive 掉了），留着只会让 Pending 永远不为零。
func (r *Repo) Recover() (RecoveryResult, error) {
	var res RecoveryResult

	branches, err := r.workLayerBranches()
	if err != nil {
		return res, err
	}

	for _, name := range branches {
		nodes, derr := r.unsealedNodes(name)
		if derr != nil || len(nodes) == 0 {
			continue
		}
		// 分支已不存在时保留工作层：它可能是有意的「暂存分支」，
		// 仅凭没有 ref 不足以判定数据是孤儿。archive/reset 会显式清理。
		entries := 0
		for _, n := range nodes {
			entries += n.count()
		}
		res.Refs = append(res.Refs, name)
		res.Dirs += len(nodes)
		res.Entries += entries
	}
	return res, nil
}

// Delete 把删除动作投递进工作层写入队列。
func (r *Repo) Delete(ref, path string) error {
	path = filepath.ToSlash(path)
	// 与 Write 同理：墓碑写在 dirty/<branch>/ 里。
	if err := ValidateBranch(normalizeRef(ref)); err != nil {
		return err
	}
	if err := validPath(path); err != nil {
		return err
	}
	// 令牌与 writerDead 检查都在 enqueue 里做。这里**不能**先拿一次：
	// lockWriter 是单槽令牌，重入会自己等自己（实测卡满 30 秒超时）。
	return r.enqueue(dirtyTask{op: 'D', ref: ref, path: path})
}

// Deleted 返回某分支待提交的删除路径。
func (r *Repo) Deleted(ref string) []string {
	if err := r.syncDirtyWriter(); err != nil {
		return nil
	}
	release, rerr := r.beginWorkLayerRead()
	if rerr != nil {
		return nil
	}
	defer release()
	normRef := normalizeRef(ref)
	nodes, err := r.unsealedNodes(normRef)
	if err != nil {
		return nil
	}
	var out []string
	for _, dir := range sortedDirNames(nodes) {
		n := nodes[dir]
		for name := range n.del {
			path := name
			if dir != "" {
				path = dir + "/" + name
			}
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out
}

// ── tag ───────────────────────────────────────────────────────

// Tags 列出所有 tag，返回 name -> commit SHA。
func (r *Repo) Tags() (map[string]string, error) {
	out := map[string]string{}
	root := filepath.Join(r.Path, "refs", "tags")
	err := r.FS().WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if isNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return nil
		}
		b, rerr := r.FS().ReadFile(p)
		if rerr != nil {
			return nil
		}
		sha := strings.TrimSpace(string(b))
		if strings.HasPrefix(sha, "ref: ") {
			sha, _ = r.Resolve(strings.TrimSpace(strings.TrimPrefix(sha, "ref: ")))
		}
		if validSHA(sha) == nil {
			out[filepath.ToSlash(rel)] = sha
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// packed-refs 里的 tag
	if b, rerr := r.FS().ReadFile(filepath.Join(r.Path, "packed-refs")); rerr == nil {
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
				continue
			}
			sha, name, ok := strings.Cut(line, " ")
			if ok && strings.HasPrefix(name, "refs/tags/") && validSHA(sha) == nil {
				if _, dup := out[strings.TrimPrefix(name, "refs/tags/")]; !dup {
					out[strings.TrimPrefix(name, "refs/tags/")] = sha
				}
			}
		}
	}
	return out, nil
}

// Tag 给某个分支的当前状态打一个轻量 tag。
//
// 轻量 tag 就是一个指向 commit 的 ref，不带 tagger 信息。
// 记忆库不需要 annotated tag 的那套元数据——要记「为什么打这个标」
// 就写在切片里，那才是这套系统的正文。
// TagWithMessage 建一个 annotated tag，正文是调用方给的摘要。
//
// 与 Tag 的区别：Tag 是轻量 tag（一个 ref 文件指向 commit，存不下任何话）；
// 这个会在对象库里写一个 tag 对象，正文就是「这一批记忆讲了什么」。
//
// 为什么摘要要挂在 tag 上而不是单独存一份：tag 本身就在 git 里，
// 随 push 到远端，`git show <tag>` 直接能读。它天然是「里程碑 + 摘要」，
// 不需要再发明一个格式。
func (r *Repo) TagWithMessage(name, ref, message string) (string, error) {
	if err := ValidateBranch(name); err != nil {
		return "", fmt.Errorf("invalid tag name: %w", err)
	}
	sha, err := r.Resolve(normalizeRef(ref))
	if err != nil {
		return "", err
	}
	if sha == "" {
		return "", fmt.Errorf("%s has no commit to tag", ref)
	}
	tagSHA, err := r.writeTagObject(name, sha, message, time.Now())
	if err != nil {
		return "", err
	}
	if err := r.updateRef("refs/tags/"+name, tagSHA); err != nil {
		return "", err
	}
	return tagSHA, nil
}

func (r *Repo) Tag(name, ref string) error {
	// updateRef 会校验拼好的 ref，但那里报的是「ref 非法」。
	// 这里先校验一次是为了让错误信息说清是「tag 名」。
	if err := ValidateBranch(name); err != nil {
		return fmt.Errorf("invalid tag name: %w", err)
	}
	sha, err := r.Resolve(ref)
	if err != nil {
		return err
	}
	if sha == "" {
		return fmt.Errorf("branch %q does not exist; cannot tag", ref)
	}
	return r.updateRef("refs/tags/"+name, sha)
}

// Untag 删除一个 tag（挪到 refs/tags-removed/，不真删）。
//
// 为什么要留档：tag 往往标记「重构前的那个状态」。删掉它就等于
// 扔掉唯一的入口，而这个操作最容易在事后才被发现是错的。
func (r *Repo) Untag(name string) error {
	if err := ValidateBranch(name); err != nil {
		return fmt.Errorf("invalid tag name: %w", err)
	}
	src := filepath.Join(r.Path, "refs", "tags", filepath.FromSlash(name))
	b, err := r.FS().ReadFile(src)
	if err != nil {
		return fmt.Errorf("tag %q does not exist", name)
	}
	dstDir := filepath.Join(r.Path, "refs", "tags-removed")
	if err := r.FS().MkdirAll(dstDir, 0o750); err != nil {
		return err
	}
	stamp := time.Now().Format("20060102-150405")
	dst := filepath.Join(dstDir, strings.ReplaceAll(name, "/", "_")+"."+stamp)
	if err := r.FS().WriteFile(dst, b, 0o644); err != nil {
		return err
	}
	return r.FS().Remove(src)
}

// ── 跨分支操作 ─────────────────────────────────────────────────

// Copy 把一个路径的内容从 from 分支复制到 to 分支的同名路径。
func (r *Repo) Copy(from, to, path string) error {
	return r.CopyAs(from, path, to, path)
}

// CopyAs 把 srcPath 的内容复制到 dstPath。
//
// 跨分支搬运时源路径和目标路径经常不同（比如把带日期的切片挪进
// quarantine/xxx.md），所以必须分开传。只传一个 path 的版本在
// 「改了目标路径」时会静默用源路径落盘——不报错，只是放错地方。
func (r *Repo) CopyAs(from, srcPath, to, dstPath string) error {
	data, err := r.Read(from, srcPath)
	if err != nil {
		return err
	}
	// mode 用 Stat 取，不用 List。
	//
	// 2026-12-10 实测：`cp <一个文件>` 跨分支要 17.3 秒。查下来这里
	// 为了拿**一个** mode 把整条源分支物化了一遍——`List` 是 O(文件数)，
	// main.record 10920 条 × 约 0.8 ms ≈ 8.5 秒，剩下的在别处（已另修）。
	// 而 Stat 只走路径深度，是 O(dirs)。
	//
	// 这个参数根本不影响正确性：mode 只有 content / exec / symlink 三种，
	// 记忆库里全是 content。但既然有 O(dirs) 的取法，就没有理由用 O(n) 的。
	mode := ModeContent
	if e, found, serr := r.Stat(from, srcPath); serr == nil && found {
		mode = e.Mode
	}
	return r.Write(to, dstPath, data, mode)
}

// Move 把路径从 from 分支移到 to 分支：在 from 打墓碑，在 to 写入。
//
// 两个分支最终会被各自的 maintain 周期提交成两个独立 commit，
// 所以中间有一个瞬间是「两边都有」。这不是缺陷——真要原子跨分支
// 移动，就得放弃「一个分支一个 ref」的 Git 模型。
func (r *Repo) Move(from, to, path string) error {
	return r.MoveAs(from, path, to, path)
}

// MoveAs 把 srcPath 移到 dstPath（可以在不同分支）。
func (r *Repo) MoveAs(from, srcPath, to, dstPath string) error {
	if err := r.CopyAs(from, srcPath, to, dstPath); err != nil {
		return err
	}
	return r.Delete(from, srcPath)
}

// ── 分支比对 ───────────────────────────────────────────────────

// Change 是一条差异。
type Change struct {
	Path string
	// Kind: "added" / "modified" / "deleted"
	Kind string
	// Hash 是 to 那边的 blob SHA；deleted 时为空。
	//
	// 命令流同步要用它：树到树的差分最终表示成一串 set/delete 命令，
	// 没有目标 SHA 就只能退回「重发整棵树」。只给路径不给 SHA 的
	// 差分对同步没有意义。
	Hash string
	// Mode 同理，set 命令要带文件模式。
	Mode Mode
}

// Diff 比对两个分支的内容，返回相对 from 而言 to 有哪些变化。
//
// 比对的是**路径 + blob SHA**，不是文件内容。内容寻址让这件事变成
// 纯哈希比较：同一个 SHA 必然同内容，不需要读任何 blob。
//
// from 为空串表示「和空树比」，即列出 to 的全部文件——
// 第一次扫某个工作层流分支时就是这个用法。
func (r *Repo) Diff(from, to string) ([]Change, error) {
	// 两个参数可以是分支名，也可以是 40 位 commit SHA。
	//
	// 为什么要支持 SHA：启动时用快照恢复索引，需要比对「快照记录的
	// 那个 commit」与「现在的 head」——前者只能是一个 SHA，它已经不是
	// 任何分支的 head 了。早先直接传给 List(commitOf→Resolve)，
	// 而 Resolve 会去 refs/heads/<40位十六进制> 找一个不存在的名字，
	// 返回空 → 两边都当空树 → 差量恒为 0。
	// 症状是「快照加载成功、差量应用 0 条、新写的内容搜不到」。
	listAt := func(ref string) ([]Entry, error) {
		if len(ref) == 40 {
			if err := validSHA(ref); err == nil {
				return r.listAtCommit(ref)
			}
		}
		return r.List(ref)
	}

	oldEntries := map[string]Entry{}
	if from != "" {
		list, err := listAt(from)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", from, err)
		}
		for _, e := range list {
			oldEntries[e.Path] = e
		}
	}

	newList, err := listAt(to)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", to, err)
	}

	var out []Change
	newSeen := map[string]bool{}
	for _, e := range newList {
		newSeen[e.Path] = true
		old, existed := oldEntries[e.Path]
		switch {
		case !existed:
			out = append(out, Change{Path: e.Path, Kind: "added", Hash: e.Hash, Mode: e.Mode})
		case old.Hash != e.Hash:
			out = append(out, Change{Path: e.Path, Kind: "modified", Hash: e.Hash, Mode: e.Mode})
		}
	}
	for p := range oldEntries {
		if !newSeen[p] {
			out = append(out, Change{Path: p, Kind: "deleted"})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind < out[j].Kind
		}
		return out[i].Path < out[j].Path
	})
	return out, nil
}

// Exists 判断某分支下某个路径是否存在。
func (r *Repo) Exists(ref, path string) bool {
	_, err := r.Read(ref, path)
	return err == nil
}

// ArchiveRef 把一个分支的 ref 移到 refs/archived/ 下。
//
// 按「不真删」的规矩：分支从 refs/heads/ 消失（不再出现在列表里），
// 但内容完好地留在 refs/archived/，随时可以移回来。
func (r *Repo) ArchiveRef(branch string) error {
	name := normalizeRef(branch)
	if err := ValidateBranch(name); err != nil {
		return fmt.Errorf("invalid branch name: %w", err)
	}
	sha, err := r.Resolve(name)
	if err != nil || sha == "" {
		return fmt.Errorf("branch %q does not exist", branch)
	}
	dstDir := filepath.Join(r.Path, "refs", "archived")
	if err := r.FS().MkdirAll(dstDir, 0o750); err != nil {
		return err
	}
	if err := r.FS().WriteFile(filepath.Join(dstDir, name), []byte(sha+"\n"), 0o644); err != nil {
		return err
	}
	return r.deleteRef("refs/heads/" + name)
}

// deleteRef 彻底移除一个 ref，两种存放方式都要处理。
//
// 为什么不能只 os.Remove：ref 有两种落盘方式——松散文件（refs/ 下的
// 一个小文件）和打包（packed-refs 里的一行）。git pack-refs、git gc、
// 以及 clone 出来的裸仓库都会把分支放进 packed-refs，此时 refs/heads/
// 目录是空的。早先这里只删松散文件，于是对打包过的仓库必然失败：
//
//	remove .../refs/heads/zero: no such file or directory
//
// 而 archive 的调用顺序是「先 Fork 出 -archived 分支，再移走源分支」，
// 失败发生在第二步，于是留下一条 <branch>-archived 残枝，源分支却还
// 在——实测 archive BlackEggAI/zero@zero 就是这个结果。
//
// 顺序：先写 packed-refs（去掉那一行），再删松散文件。反过来的话，
// 中间态是两个位置都指向不同 sha，读到谁全看运气。
func (r *Repo) deleteRef(ref string) error {
	ref = strings.TrimPrefix(strings.TrimSpace(ref), "/")
	if ref == "" || strings.Contains(ref, "..") {
		return fmt.Errorf("invalid ref: %q", ref)
	}
	if err := r.deletePackedRef(ref); err != nil {
		return err
	}
	if err := r.FS().Remove(r.refPath(ref)); err != nil && !isNotExist(err) {
		return err
	}
	return nil
}

// deletePackedRef 从 packed-refs 里抹掉一个 ref（连同它的 peeled 行）。
//
// peeled 行（以 ^ 开头）属于**上一行那个 tag**，删掉 tag 时必须一起删，
// 否则留下的 ^sha 会挂到别的 ref 上——下次读 packed-refs 的人会把它
// 当成那一条的解析结果。
func (r *Repo) deletePackedRef(ref string) error {
	path := filepath.Join(r.Path, "packed-refs")
	b, err := r.FS().ReadFile(path)
	if err != nil {
		if isNotExist(err) {
			return nil
		}
		return err
	}
	lines := strings.Split(string(b), "\n")
	out := make([]string, 0, len(lines))
	changed := false
	skipPeeled := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "^") {
			if skipPeeled {
				changed = true
				continue
			}
			out = append(out, line)
			continue
		}
		skipPeeled = false
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			if _, name, ok := strings.Cut(trimmed, " "); ok && name == ref {
				changed = true
				skipPeeled = true
				continue
			}
		}
		out = append(out, line)
	}
	if !changed {
		return nil
	}
	return r.FS().WriteAtomicSync(path, []byte(strings.Join(out, "\n")), 0o644)
}

// Branches 列出该仓库所有的分支名（refs/heads/ 下的短名）。
// Branches 列出本地分支（短名）。
//
// 依赖 Refs 合并 packed-refs：git clone --bare 出来的仓库把分支全放在
// packed-refs 里，refs/heads 是空目录。早先直接走目录，于是这样的仓库
// 被判定为「没有分支」，索引为 0 块，而服务照常报 ok:true。
func (r *Repo) Branches() []string {
	refs, err := r.Refs("refs/heads/")
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(refs))
	for _, name := range refs {
		out = append(out, strings.TrimPrefix(name, "refs/heads/"))
	}
	return out
}

// PendingRefs 列出工作层里有待折叠改动的分支名。
// 先等写入队列排空，确保看到最新状态。
func (r *Repo) PendingRefs() []string {
	_ = r.syncDirtyWriter()
	leave, err := r.beginWorkLayerRead()
	if err != nil {
		return nil
	}
	defer leave()
	refs, _ := r.unsealedRefs()
	return refs
}

// listAtCommit 列出一个具体 commit 的树（不进工作层）。
//
// 与 List 的区别：List 是「这条分支现在有什么」（含未折叠的工作层），
// 这里问的是「那个 commit 当时有什么」——历史快照，不该被工作层污染。
func (r *Repo) listAtCommit(sha string) ([]Entry, error) {
	if err := validSHA(sha); err != nil {
		return nil, err
	}
	typ, body, err := r.readObject(sha)
	if err != nil {
		return nil, err
	}
	// 也接受树对象。
	//
	// 命令流同步要做「对端手上那棵树 → 我现在的树」的差分，两边都是
	// 裸树 SHA（内容寻址算出来的，不对应任何提交）。只认 commit 的话
	// 这条路直接断掉，只能退回重发整棵树——实测每次提交后 18,446 条
	// 里只有 1 条真的变了。
	if typ == "tree" {
		out := map[string]Entry{}
		if err := r.loadTree(sha, "", out); err != nil {
			return nil, err
		}
		list := make([]Entry, 0, len(out))
		for _, e := range out {
			list = append(list, e)
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Path < list[j].Path })
		return list, nil
	}
	if typ != "commit" {
		return nil, fmt.Errorf("%s is not a commit or tree but %s", sha, typ)
	}
	c := parseCommit(body)
	out := map[string]Entry{}
	if c.Tree != "" {
		if err := r.loadTree(c.Tree, "", out); err != nil {
			return nil, err
		}
	}
	list := make([]Entry, 0, len(out))
	for _, e := range out {
		list = append(list, e)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Path < list[j].Path })
	return list, nil
}

// BackpressureCount 返回该仓库因为队列满而等待过的次数。
func (r *Repo) BackpressureCount() int64 {
	return r.backpressure.Load()
}

// ReadBlob 直接按 blob SHA 读内容，跳过「解析 commit → 逐层走 tree」。
//
// # 为什么需要它
//
// Read(ref, path) 每次都要 commitOf(ref) + findInTree 逐层解压树对象。
// 对单次读取这没问题。但扫描一条分支时，Entry 里已经带着 blob SHA
// （Entry.Hash 来自 List），却仍然走完整路径解析——于是同一个目录的
// tree 对象被反复解压 N 次。
//
// 实测 3,000 个对象串行 Read：1.147 ms/个。这个数字对本地 SSD 来说慢了
// 两个数量级，全部花在重复的树遍历上。
//
// 调用方必须确认 SHA 属于当前分支：扫描时它来自 List(ref) 的同一份
// 条目，天然成立。这条路径**不做权限判断、不看工作层**，它只是「按哈希
// 取内容」——内容寻址存储本来就是这个语义。
func (r *Repo) ReadBlob(sha string) ([]byte, error) {
	if sha == "" {
		return nil, fmt.Errorf("empty blob sha")
	}
	typ, body, err := r.readObject(sha)
	if err != nil {
		return nil, err
	}
	if typ != "blob" {
		return nil, fmt.Errorf("object %s is a %s, not a blob", sha, typ)
	}
	return body, nil
}
