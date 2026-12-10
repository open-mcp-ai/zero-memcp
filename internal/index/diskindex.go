package index

import (
	"encoding/binary"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// diskIndex 把一个 zmb2 快照文件当成索引本体来读，不再解码进内存。
//
// # 为什么要有它
//
// 2026-12-08 实测：140047 篇 / 413990 词 / 5944 万次词出现 / 3578 万
// 条倒排。把它全部解码成 Go 对象是 2058 MB —— 这是进程常驻内存的
// 最大单项，而其中没有任何一个是「运算中间状态」：
//
//	[]Token       5944 万 × 16B(string header) = 907 MB
//	postingEntry  3578 万 × 24B(string+int)    = 819 MB
//	地址表/词表   ~290 MB
//
// 这些全是**只读的表**。它们本来就躺在 344 MB 的磁盘文件里，
// 唯一的问题是那个文件带 gzip（不能随机访问），于是只能在启动时
// 整个解压成对象。
//
// zmb2 去掉了 gzip，改成「定宽偏移表 + 变长串区」，于是同一份数据
// 可以 mmap 进来按偏移直接读：查一个词的倒排是两次数组访问，
// 不分配、不复制、不占 Go 堆。常驻成本从 2058 MB 降到页缓存里
// 被真正读到的那几页——没被查过的词根本不占内存。
//
// # 这是只读基座，不是替代品
//
// 新写入的东西不可能塞进一个 mmap 的只读文件。所以完整形态是
// 「mem 层（新写入）+ disk 层（只读基座）」，读时先查 mem 再查
// disk。本类型只负责后者；两层的合并见 hybridIndex。
//
// # 为什么不用 sync.Map/Mutex
//
// mmap 之后整块缓冲区不可变，所有读都是纯函数，天然并发安全。
// 唯一的锁是 open/close 时的文件句柄，而那是启动/关闭期的一次性动作。
type diskIndex struct {
	rd    *v2Reader
	buf   []byte
	unmap func()

	// termTbl 是词表字符串的一次性解包（见 termTable）。
	// 指针而非值：发布用 atomic.Pointer，读侧零竞争。
	termTbl atomic.Pointer[[]Token]

	// addrOf 是 addr -> 文档下标。这个反查表必须有：调用方拿地址来
	// 读倒排（"这篇文档有哪些词"），而磁盘上是按文档下标排的。
	//
	// 140047 条 ≈ 6 MB，是这份设计里唯一无法避免的常驻内存。
	// 换成排序数组 + 二分可以再省一半，但 6 MB 不值得多一层间接。
	addrOf map[string]uint32
}

// --- 基座代际回收（RCU-lite）---

// baseReaders 是「正在读基座的调用」数量，用来决定什么时候能安全 unmap
// 旧那份。
//
// # 为什么需要它（实测崩溃）
//
// 2026-12-08 进程在一次换基座之后崩掉：
//
//	fatal error: fault
//	unexpected fault address 0x152a0049764
//	v2Reader.u64 → diskIndex.postsOf → Index.DocFreq
//
// 0x152a00... 是 mmap 区地址。原因是 AttachBase 在 Swap 之后立刻
// `old.close()`，而另一个 goroutine 已经拿到了旧指针、正在按偏移读它
// 的页——映射没了，读就是访问违例。Go 这边看不到任何报错，直接
// 是整个进程消失。
//
// # 做法
//
// 读者先 +1 再 Load，读完 -1；换基座先 Swap，然后等计数归零再 unmap。
// 读者在 Swap 之前 +1 的，一定被等到；在 Swap 之后 +1 的，Load 到的
// 已经是新基座，不会碰旧的。所以「等到 0」是安全的。
//
// 等待用轮询而不是条件变量：本仓库禁用 sync.Mutex/Cond
// （internal/guard/nomutex.go），而换基座每十分钟才一次、读者又都是
// 微秒级的读，轮询几轮就归零了。
var baseReaders atomic.Int64

// baseView 借出当前基座。调用方必须 defer done()，否则旧基座永远不 unmap。
func (ix *Index) baseView() (d *diskIndex, done func()) {
	baseReaders.Add(1)
	return ix.base.Load(), baseDone
}

// baseDone 归还借出的基座。
func baseDone() { baseReaders.Add(-1) }

// BaseReaders 报出当前在途的基座借用数（诊断用）。
//
// 归零才是正常状态。长期不为 0 说明有调用借了没还——那会让下一次
// swapBase 卡住，而 swapBase 在保存快照的写锁里，会把整个服务拖住。
func (ix *Index) BaseReaders() int64 { return baseReaders.Load() }

// swapBase 换成新基座，并等没有读者之后才 unmap 旧那份。
//
// # 为什么等待必须有上限
//
// 早先这里是 `for baseReaders.Load() != 0 { runtime.Gosched() }` ——
// 无界自旋。一旦有调用借了基线没还，这个循环就永远不会退出；而它
// 运行在保存快照的写锁里，于是：
//
//	维护协程: swapBase 空转（CPU 100%）
//	recall:   要读正文 → 拿 s.mu 读锁 → 被写锁挡住 → 永久挂起
//
// 实测（2026-12-09）：服务 WorkingSet 涨到 5 GB、CPU 累计 5000+ 秒，
// `recall` 全部超时，而 `status` 正常（它不拿那把锁）——症状看起来
// 像「检索坏了」，实际是「写锁被一个死循环占着」。
//
// 现在的策略：最多等 30 秒；超时就**放弃 unmap**（把映射泄漏掉），
// 打一条日志。泄漏一个 566 MB 的映射是可控的代价，把整个服务挂死
// 不是。这条日志出现即说明有借用没还，是必须查的 bug 信号。
const baseSwapWait = 30 * time.Second

func (ix *Index) swapBase(d *diskIndex) *diskIndex {
	old := ix.base.Swap(d)
	if old == nil {
		return nil
	}
	deadline := time.Now().Add(baseSwapWait)
	for baseReaders.Load() != 0 {
		if time.Now().After(deadline) {
			if baseSwapLogf != nil {
				baseSwapLogf("base swap: %d reader(s) still active after %s; leaking the old mapping instead of unmapping under them", baseReaders.Load(), baseSwapWait)
			}
			return old
		}
		time.Sleep(time.Millisecond)
	}
	old.close()
	return old
}

// baseSwapLogf 由服务端注入，用于把换基座超时这件事写进日志。
// 默认 nil（index 包不依赖日志框架）。
var baseSwapLogf func(format string, args ...any)

// SetBaseSwapLogger 注入日志函数（服务端启动时调用一次）。
func SetBaseSwapLogger(f func(format string, args ...any)) { baseSwapLogf = f }

// close 解除映射。
func (d *diskIndex) close() {
	if d.unmap != nil {
		d.unmap()
		d.unmap = nil
	}
}

// mmap 开关。
//
// 它是进程级的部署事实（这台机器的文件系统支不支持 mmap），不是一次调用
// 的参数，所以放在包里一次设定、全局生效——把它顺着 4 层调用链往下传，
// 只会让每个中间函数多一个自己用不到的参数。
//
// 默认开。关掉之后不走映射，改走 ReadAt 按需读文件（见 fileSource）：
// 内存只占一个 256 KB 的块，与快照大小无关。
var noMap atomic.Bool

// SetNoMap 关掉 mmap（进程级，启动时设一次）。
func SetNoMap(v bool) { noMap.Store(v) }

// NoMapEnabled 报告当前是否关掉了 mmap。
func NoMapEnabled() bool { return noMap.Load() }

// openSnapshot 把一个快照文件变成 dataSource。
//
// 三条路，按优先顺序：
//
//  1. mmap——文件页映射进地址空间，读是切片。常驻的只有摸过的页，
//     内存紧张时 OS 直接丢掉。这是最省的一条。
//  2. ReadAt——不映射、不整读，查一个词就读那几个字节，加一个
//     256 KB 的块缓存兜住顺序扫描。mmap 用不了（9p、网络挂载、
//     容器、盘满）时的正解。
//  3. 读进堆——最后兜底，整个文件变成一个 []byte。这条路很贵
//     （538 MB 的活跃对象），只在 1、2 都失败时走，总比启动失败好。
func openSnapshot(path string) (dataSource, error) {
	if !noMap.Load() {
		buf, unmap, err := mmapFile(path)
		if err == nil {
			return &mmapSource{buf: buf, unmap: unmap}, nil
		}
		// mmap 失败就当场降到 ReadAt，**不往上抛**。
		//
		// 上层的反应是「回落到 v1 旧格式」→ ReadBinary 把倒排表解码成
		// Go 对象（实测 2058 MB，比它想避开的 538 MB 还大四倍）。
		// mmap 失败几乎总是环境原因，而环境原因不代表这份快照读不了。
		baseSwapLogf("snapshot: mmap unavailable (%v); reading through ReadAt", err)
	}
	if s, err := openFileSource(path); err == nil {
		return s, nil
	}
	return openHeapSource(path)
}

// openFileSource 用 os.File + ReadAt 打开快照，并把热区（表 + 字符串）读进堆。
func openFileSource(path string) (dataSource, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil || fi.Size() <= 0 {
		f.Close()
		return nil, os.ErrInvalid
	}
	s := &fileSource{f: f, n: int(fi.Size())}
	if err := s.prime(); err != nil {
		f.Close()
		return nil, err
	}
	return s, nil
}

// prime 把 [0, 词串区末尾) 读进堆。
//
// 边界靠与 openV2 同一套偏移公式算出来。宁可把一段不用的字节多读
// 进堆，也不把布局算两遍——两份布局数学迟早一先一后改动，而症状是
// 「有的词查得到有的查不到」，比慢可怕得多。所以这里**保守**取到
// 词串区末尾（postings 的起点），而那之后才是两段大的。
func (s *fileSource) prime() error {
	header := make([]byte, v2HeaderSize)
	if _, err := s.f.ReadAt(header, 0); err != nil {
		return err
	}
	if string(header[:4]) != binV2Magic {
		return nil // 交给 openV2 报错（它有一致的错误信息）
	}
	docs := int(binary.LittleEndian.Uint32(header[8:]))
	terms := int(binary.LittleEndian.Uint32(header[12:]))
	if docs < 0 || terms < 0 {
		return nil
	}

	// 五个定宽表紧接头部。
	tablesEnd := v2TablesEnd(docs, terms)
	if tablesEnd > s.n {
		return nil
	}
	tables := make([]byte, tablesEnd)
	if _, err := s.f.ReadAt(tables, 0); err != nil {
		return err
	}
	// 两个串区（地址串、词串）的长度由各自最后一项的偏移 + 长度给出。
	// 那最后一项的偏移就在刚读上来的表里，而长度得去串区里取——两次 4 字节读。
	addOff := v2AddrsBase(docs, terms)
	strEnd := addOff
	if docs > 0 {
		probe := make([]byte, 4)
		last := int(binary.LittleEndian.Uint64(tables[v2AddrOffBase(docs)+(docs-1)*8:]))
		if _, err := s.f.ReadAt(probe, int64(addOff+last)); err != nil {
			return nil // 热区没预读成，退回按需读：性能差但正确
		}
		strEnd = addOff + last + 4 + int(binary.LittleEndian.Uint32(probe))
	}
	termOff := strEnd
	if terms > 0 {
		probe := make([]byte, 4)
		last := int(binary.LittleEndian.Uint64(tables[v2TermOffBase(docs, terms)+(terms-1)*8:]))
		if _, err := s.f.ReadAt(probe, int64(termOff+last)); err != nil {
			return nil
		}
		strEnd = termOff + last + 4 + int(binary.LittleEndian.Uint32(probe))
	}
	if strEnd > s.n {
		return nil
	}

	s.hot = make([]byte, strEnd)
	copy(s.hot, tables)
	if strEnd > tablesEnd {
		if _, err := s.f.ReadAt(s.hot[tablesEnd:], int64(tablesEnd)); err != nil {
			s.hot = nil
			return nil
		}
	}
	return nil
}

// openHeapSource 把整个文件读进堆（最后兜底）。
func openHeapSource(path string) (dataSource, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return nil, os.ErrInvalid
	}
	return &bytesSource{buf: b}, nil
}

// openDiskIndex 打开一个 zmb2 快照。
//
// 只校验头部与边界（见 openV2）：快照是派生缓存，坏了就重建，
// 绝不能「读到一半发现不对再返回错误」——那会让调用方拿到
// 半份正确的检索结果，比整体失败更难查。
func openDiskIndex(path string) (*diskIndex, error) {
	src, err := openSnapshot(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	rd, err := openV2(src)
	if err != nil {
		src.close()
		return nil, err
	}
	di := &diskIndex{rd: rd, unmap: func() { _ = src.close() }}
	// 地址反查表：140047 次 mmap 内读，约 10 ms。
	di.addrOf = make(map[string]uint32, rd.countDocs())
	for i := 0; i < rd.countDocs(); i++ {
		di.addrOf[rd.addr(i)] = uint32(i)
	}
	return di, nil
}

// --- 读接口：与内存版 Index 的语义一一对应 ---

func (d *diskIndex) docs() int { return d.rd.countDocs() }

// sumDocLen 是基座里全部文档的词数总和（avgLen 的分子的一部分）。
//
// 从文档标量表直接累加：每篇一次 24B 的 mmap 内读，140047 篇约 3 ms。
// 不缓存它是有意的——缓存要跟着墓碑调整，而「读的时候顺手算一遍」
// 没有一致性负担，且只在 Search 开头调一次。
func (d *diskIndex) sumDocLen() int64 {
	var n int64
	for i := 0; i < d.rd.countDocs(); i++ {
		dl, _, _ := d.rd.docLayout(i)
		n += int64(dl)
	}
	return n
}
func (d *diskIndex) terms() int { return d.rd.countTerms() }

// docIdx 返回地址对应的文档下标。
func (d *diskIndex) docIdx(addr string) (int, bool) {
	i, ok := d.addrOf[addr]
	return int(i), ok
}

func (d *diskIndex) docLenOf(addr string) int {
	i, ok := d.docIdx(addr)
	if !ok {
		return 0
	}
	n, _, _ := d.rd.docLayout(i)
	return n
}

func (d *diskIndex) docSizeOf(addr string) int {
	i, ok := d.docIdx(addr)
	if !ok {
		return 0
	}
	_, sz, _ := d.rd.docLayout(i)
	return sz
}

func (d *diskIndex) docTimeOf(addr string) int64 {
	i, ok := d.docIdx(addr)
	if !ok {
		return 0
	}
	_, _, t := d.rd.docLayout(i)
	return t
}

// postsOf 返回某词的倒排，形如 [(addr, tf), ...] 的就地视图。
//
// 返回的切片指向 mmap 缓冲区，**不可修改**，且只在 d 有效期内有效。
// 调用方要么当场用完，要么自己复制。
// postCount 只数某个词有多少条倒排，不物化。
//
// # 为什么必须有这条路径（实测 37 秒 → 毫秒）
//
// postsOf 会把整张倒排变成 []postingEntry，而每条 postingEntry 里
// 有一个**新复制的地址字符串**（约 79 字节）。对一个 df=18268 的词，
// 单次调用就分配 18268 × (24 + 79) ≈ 1.9 MB。
//
// 而上层最常见的问题只是「这个词有多常见」——
// IsRealWord → isFragmentQueryWith 会对每个候选词调 DocFreq，
// 一次查询里几万次。实测（2026-12-09）：
//
//	DIAG-T search done in 36.96s (hits=12)     ← 一个词的查询
//	DIAG-T foldHits done in 86ms
//
// 37 秒里有 36.9 秒全在这里。磁盘上一次 df 只需要读一个 u32。
func (d *diskIndex) postCount(tok Token) (int, bool) {
	ti, ok := d.rd.termIndex(string(tok))
	if !ok {
		return 0, false
	}
	return int(d.rd.u32(d.rd.postCntBase + ti*4)), true
}

func (d *diskIndex) postsOf(tok Token) ([]postingEntry, bool) {
	ti, ok := d.rd.termIndex(string(tok))
	if !ok {
		return nil, false
	}
	raw := d.rd.postings(ti)
	if len(raw) == 0 {
		return nil, true // 词在表里但倒排为空
	}
	n := len(raw) / 8
	out := make([]postingEntry, n)
	for i := 0; i < n; i++ {
		ai := binary.LittleEndian.Uint32(raw[i*8:])
		tf := binary.LittleEndian.Uint32(raw[i*8+4:])
		out[i] = postingEntry{Addr: d.rd.addr(int(ai)), TF: int(tf)}
	}
	return out, true
}

// tokensOf 返回某篇的索引词序列（含重复，保持原顺序）。
func (d *diskIndex) tokensOf(addr string) []Token {
	i, ok := d.docIdx(addr)
	if !ok {
		return nil
	}
	raw := d.rd.tokenIdx(i)
	if len(raw) == 0 {
		return nil
	}
	n := len(raw) / 4
	tbl := d.termTable()
	out := make([]Token, n)
	for k := 0; k < n; k++ {
		ti := int(binary.LittleEndian.Uint32(raw[k*4:]))
		if ti < len(tbl) {
			out[k] = tbl[ti]
			continue
		}
		out[k] = Token(d.rd.term(ti))
	}
	return out
}

// termTable 把整个词表解成字符串，只做一次。
//
// # 为什么必须做（实测：单次联想查询 3 分 11 秒）
//
// tokensOf 原本对**每个 token** 调 r.term(ti)，而 term 内部是
// strAt → string(buf[a:b])，也就是一次字符串复制。140047 篇、
// 每篇约 500 个 token，共现统计扫 2000 篇就是 100 万次复制；
// CPU profile（2026-12-09）显示 65.7% 的样本在 tokensOf，
// 其中 38.3% 在 strAt、20.4% 在 term —— 全是重复解同一批词。
//
// 词表只有 413990 条（约 6 MB），解一次常驻，之后每次取词是
// 一次切片下标，零分配。
//
// # 与「不要内存缓存」的关系
//
// 用户否决的是「正文与索引数据常驻内存」——那是几百 MB 级的
// 重复驻留。这里 6 MB 是词表本身，而词表永远是同一个：
// 它不含正文、不随查询变化、不会失效。省掉的是每篇文档
// 500 次字符串复制的 CPU 与 GC 压力。
//
// 用 atomic.Pointer 发布而不是加锁：读侧零竞争，与文件里其余
// 只读结构的做法一致（guard 也禁用 Mutex）。
func (d *diskIndex) termTable() []Token {
	if p := d.termTbl.Load(); p != nil {
		return *p
	}
	n := d.rd.countTerms()
	tbl := make([]Token, n)
	for i := 0; i < n; i++ {
		tbl[i] = Token(d.rd.term(i))
	}
	// 并发场景下可能几个 goroutine 各自建了一份，最后发布的那份
	// 胜出；重复建的几份随 GC 走，不影响正确性。
	d.termTbl.Store(&tbl)
	return tbl
}

// TermsContaining 返回所有**包含子串** sub 的词。
//
// # 为什么需要它
//
// grep 的语义是「正文里出现这段字面量」，而索引里的 token 是切分后
// 的词元。两者不是一回事：`grep term` 要命中 `termcp` 内部的
// `term`，但倒排里只有 `termcp`。所以按词元精确查会漏。
//
// 这里反过来：先找出「所有包含这段子串的词」，取它们的倒排并集。
// 正文含 `term` 的文档，必然含某个词元包含 `term`（最坏就是整个词
// 本身），所以这个并集是**超集**，不会漏——之后再用字面量逐篇核对。
//
// 代价是一次词表扫描：41 万词、6 MB 常驻内存，实测 ~20ms。
// 比读 14 万篇正文（53 秒）便宜三个数量级。
func (ix *Index) TermsContaining(sub string) []Token {
	sub = strings.ToLower(sub)
	seen := map[Token]bool{}
	var out []Token
	add := func(t Token) {
		if seen[t] {
			return
		}
		seen[t] = true
		out = append(out, t)
	}
	// 基座（历史全量）与 mem 层（新写入）都要查：只看基座会让刚写进去的
	// 内容在 grep 收窄里消失，只看 mem 则历史全丢。
	if d, done := ix.baseView(); d != nil {
		for _, t := range d.termTable() {
			if strings.Contains(strings.ToLower(string(t)), sub) {
				add(t)
			}
		}
		done()
	}
	ix.postings.Range(func(k, _ any) bool {
		if t, ok := k.(Token); ok && strings.Contains(strings.ToLower(string(t)), sub) {
			add(t)
		}
		return true
	})
	return out
}

// allAddrs 返回全部地址（顺序即磁盘上的文档顺序）。
func (d *diskIndex) allAddrs() []string {
	n := d.rd.countDocs()
	out := make([]string, n)
	for i := 0; i < n; i++ {
		out[i] = d.rd.addr(i)
	}
	return out
}

// allTerms 返回全部词。
func (d *diskIndex) allTerms() []Token {
	n := d.rd.countTerms()
	out := make([]Token, n)
	for i := 0; i < n; i++ {
		out[i] = Token(d.rd.term(i))
	}
	return out
}

// sortedTerms 返回排好序的词表，供 WriteV2 使用。
func (d *diskIndex) sortedTerms() []Token {
	out := d.allTerms()
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// --- 对外：把基座挂到 Index 上 / 摘下来 ---

// AttachBase 把一个 zmb2 快照挂成只读基座。
//
// # 语义
//
// 挂上之后，所有读方法（PostingsOf / DocFreq / DocTokensOf / RangeDocs /
// DocTime / docLenOf）在 mem 层未命中时会回落到基座，两层结果自动合并。
// **写方法永远不碰基座**——它是 mmap 的只读映射，改不了也不该改。
//
// 已经挂着基座时先摘掉旧的（并 unmap），这样「重新加载快照」是幂等的。
//
// # 为什么要校验而不是直接挂
//
// 快照是缓存，可能是上一版程序写的、可能写到一半断电。openDiskIndex
// 只做边界校验，校验失败就返回错误——调用方应当回落到全量重建，
// 而不是带着一个坏基座继续服务（那会静默返回错结果）。
func (ix *Index) AttachBase(path string) (docs, terms int, err error) {
	d, err := openDiskIndex(path)
	if err != nil {
		return 0, 0, err
	}
	ix.swapBase(d)
	ix.baseDocs.Store(int64(d.docs()))
	ix.baseTerms.Store(int64(d.terms()))
	return d.docs(), d.terms(), nil
}

// SwapToMergedBase 挂上一份「已经包含 mem 层内容」的新基座，并立即收缩 mem 层。
//
// # 为什么必须成一个方法
//
// 保存快照时写出的内容 = 旧 base + mem。挂上它之后，mem 层里那些
// 文档在新 base 里**也有一份**，而 Docs() 的算法是
// 「base + mem - 墓碑」——直接 AttachBase 会让它们被数两次，
// 那次查询就成了「文档数 3、实际只有 2 篇」。
//
// 所以「挂一份合并后的基座」与「收缩 mem 层」必须同时发生。
// 拆成两步留给调用方，第一个忘记第二步的人就会让计数错掉，
// 而且症状只在 status 的数字上——检索看起来完全正常。
func (ix *Index) SwapToMergedBase(path string) (docs, nterms, freed, tombs int, err error) {
	if docs, nterms, err = ix.AttachBase(path); err != nil {
		return 0, 0, 0, 0, err
	}
	freed, tombs = ix.CompactWithBase()
	return docs, nterms, freed, tombs, nil
}

// DetachBase 摘掉基座并 unmap。基座没挂时是空操作。
func (ix *Index) DetachBase() {
	ix.swapBase(nil)
	ix.baseDocs.Store(0)
	ix.baseTerms.Store(0)
}

// HasBase 报告当前是否挂着磁盘基座。
func (ix *Index) HasBase() bool { return ix.base.Load() != nil }

// BaseCounts 返回基座里 (docs, terms)；没挂基座时返回 (0, 0)。
func (ix *Index) BaseCounts() (int, int) {
	return int(ix.baseDocs.Load()), int(ix.baseTerms.Load())
}

// WriteV2Merged 把「mem 层 + 只读基座」合并后直接写成 zmb2。
//
// # 为什么不走 TakeSnapshot + View
//
// View() 返回 map 套 map：140047 篇时它要在内存里造 3578 万个
// map 条目（每个至少 48B），写一次快照就是几个 GB 的临时峰值——
// 而这恰恰是我们花整轮改造要消除的东西。用一个几 GB 的峰值去
// 保存一份「本来就是为了省内存」的快照，等于白改。
//
// 这里改成两遍扫描、直接写进预分配的缓冲区：
//
//	第一遍：数清楚总条目数（决定 buffer 大小）
//	第二遍：按偏移填内容
//
// 峰值 = 输出缓冲区本身（约 344 MB）+ 地址/词两张小表（约 9 MB）。
// 没有中间 map，没有 []Posting 拷贝。
// 返回值是 (写入的文档数, 写入的词数, 文件字节数, 错误)。
//
// 文档数/词数由写盘方回报，而不是让调用方另外去数一遍：调用方数出来的
// 是「另一个瞬间」的状态，而头部（index-head.gob）里记的必须与这份
// 文件里真正写了什么完全一致。早先正是这个错位导致「文件 37683 篇、
// 头部 37682 篇」，差一篇就整份快照作废、全量重建 40 分钟。
func (ix *Index) WriteV2Merged(path string) (docs, nterms int, size int64, err error) {
	d, done := ix.baseView()
	defer done()

	// ---- 地址表：基座顺序 + mem 新增 ----
	addrs := make([]string, 0, 150000)
	addrIdx := make(map[string]int, 150000)
	if d != nil {
		for i := 0; i < d.docs(); i++ {
			a := d.rd.addr(i)
			if _, dead := ix.tombstones.Load(a); dead {
				continue
			}
			addrIdx[a] = len(addrs)
			addrs = append(addrs, a)
		}
	}
	// mem 层新写入的：已在表里的（改写）不重复加。
	ix.docLen.Range(func(k, _ any) bool {
		a := k.(string)
		if _, ok := addrIdx[a]; !ok {
			addrIdx[a] = len(addrs)
			addrs = append(addrs, a)
		}
		return true
	})
	sort.Strings(addrs)
	// 排序后地址下标全变了，重建。
	for i, a := range addrs {
		addrIdx[a] = i
	}

	// ---- 词表：基座词 ∪ mem 词，排序 ----
	termSet := make(map[string]struct{}, 420000)
	if d != nil {
		for i := 0; i < d.terms(); i++ {
			termSet[d.rd.term(i)] = struct{}{}
		}
	}
	ix.postings.Range(func(k, _ any) bool {
		termSet[string(k.(Token))] = struct{}{}
		return true
	})
	terms := make([]string, 0, len(termSet))
	for t := range termSet {
		terms = append(terms, t)
	}
	sort.Strings(terms)
	termPos := make(map[string]int, len(terms))
	for i, t := range terms {
		termPos[t] = i
	}

	// 倒排与 token 序列各算一次，存下来复用。
	//
	// # 为什么不做「先数一遍再写一遍」
	//
	// 两遍扫描要跑两次合并（每次都给每个词重建一个 seen map），
	// 413990 个词 × 2 遍 = 多出约 80 万个 map 分配。而这一步的
	// 全部开销本来就在 map 上。算一次存下来，峰值只多
	// 「所有倒排条目」这一份切片头 + 数据（约 300 MB 的 8B 条目）——
	// 比重复扫一遍便宜，而且只有保存快照时短暂存在。
	type termPosts struct {
		entries []mergedEntry
	}
	allPosts := make([]termPosts, len(terms))
	postsCount := 0
	for i, t := range terms {
		allPosts[i].entries = ix.mergedEntries(t, d, addrIdx)
		postsCount += len(allPosts[i].entries)
	}
	allToks := make([][]Token, len(addrs))
	toksCount := 0
	for i, a := range addrs {
		allToks[i] = ix.tokensForMerged(a)
		toksCount += len(allToks[i])
	}

	buf := make([]byte, v2FileSize(addrs, terms, postsCount, toksCount))
	copy(buf[:4], binV2Magic)
	binary.LittleEndian.PutUint32(buf[4:], 2)
	binary.LittleEndian.PutUint32(buf[8:], uint32(len(addrs)))
	binary.LittleEndian.PutUint32(buf[12:], uint32(len(terms)))

	p := v2HeaderSize
	addrOffBase := p
	p += len(addrs) * 8
	termOffBase := p
	p += len(terms) * 8
	docTableBase := p
	p += len(addrs) * 24
	postOffBase := p
	p += len(terms) * 8
	postCntBase := p
	p += len(terms) * 4
	tokOffBase := p
	p += len(addrs) * 8
	tokCntBase := p
	p += len(addrs) * 4

	addrBlob := p
	for i, a := range addrs {
		binary.LittleEndian.PutUint64(buf[addrOffBase+i*8:], uint64(p-addrBlob))
		binary.LittleEndian.PutUint32(buf[p:], uint32(len(a)))
		copy(buf[p+4:], a)
		p += 4 + len(a)
	}
	termBlob := p
	for i, t := range terms {
		binary.LittleEndian.PutUint64(buf[termOffBase+i*8:], uint64(p-termBlob))
		binary.LittleEndian.PutUint32(buf[p:], uint32(len(t)))
		copy(buf[p+4:], t)
		p += 4 + len(t)
	}

	// 文档标量表：mem 层有这篇就用 mem 的，否则用基座的。
	for i, a := range addrs {
		var dl, ds int
		var dt int64
		if v, ok := ix.docLen.Load(a); ok {
			dl, _ = v.(int)
			if sv, ok2 := ix.docSize.Load(a); ok2 {
				ds, _ = sv.(int)
			}
			if tv, ok2 := ix.docTime.Load(a); ok2 {
				dt, _ = tv.(int64)
			}
		} else if d != nil {
			if bi, ok2 := d.docIdx(a); ok2 {
				dl, ds, dt = d.rd.docLayout(bi)
			}
		}
		base := docTableBase + i*24
		binary.LittleEndian.PutUint32(buf[base:], uint32(dl))
		binary.LittleEndian.PutUint32(buf[base+4:], uint32(ds))
		binary.LittleEndian.PutUint64(buf[base+8:], uint64(dt))
	}

	// 倒排
	postsBlob := p
	pi := 0
	for ti := range terms {
		entries := allPosts[ti].entries
		binary.LittleEndian.PutUint64(buf[postOffBase+ti*8:], uint64(pi))
		binary.LittleEndian.PutUint32(buf[postCntBase+ti*4:], uint32(len(entries)))
		for _, e := range entries {
			binary.LittleEndian.PutUint32(buf[postsBlob+pi*8:], uint32(e.addrIdx))
			binary.LittleEndian.PutUint32(buf[postsBlob+pi*8+4:], uint32(e.tf))
			pi++
		}
	}
	p += postsCount * 8

	// token 序列
	toksBlob := p
	ti := 0
	for i := range addrs {
		idxs := allToks[i]
		binary.LittleEndian.PutUint64(buf[tokOffBase+i*8:], uint64(ti))
		binary.LittleEndian.PutUint32(buf[tokCntBase+i*4:], uint32(len(idxs)))
		for _, oldTok := range idxs {
			if pos, ok := termPos[string(oldTok)]; ok {
				binary.LittleEndian.PutUint32(buf[toksBlob+ti*4:], uint32(pos))
				ti++
			}
		}
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o644); err != nil {
		return 0, 0, 0, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return 0, 0, 0, err
	}
	return len(addrs), len(terms), int64(len(buf)), nil
}

// mergedEntry 是倒排写入时的临时形态（地址已解析成下标）。
type mergedEntry struct {
	addrIdx int
	tf      int
}

// mergedEntries 返回一个词在两层合并后的倒排（地址已转成下标）。
//
// mem 优先：同一地址在两层都有时以 mem 的 tf 为准（内容改过）。
// 墓碑与不在地址表里的地址都跳过（后者只可能来自并发删除）。
func (ix *Index) mergedEntries(tok string, d *diskIndex, addrIdx map[string]int) []mergedEntry {
	var out []mergedEntry
	seen := make(map[string]struct{}, 96)
	if v, ok := ix.postings.Load(Token(tok)); ok {
		if ps, _ := v.(*postingSlot); ps != nil {
			for _, e := range ps.load().entries {
				seen[e.Addr] = struct{}{}
				if ai, ok2 := addrIdx[e.Addr]; ok2 {
					out = append(out, mergedEntry{addrIdx: ai, tf: e.TF})
				}
			}
		}
	}
	if d == nil {
		return out
	}
	basePosts, ok := d.postsOf(Token(tok))
	if !ok {
		return out
	}
	for _, e := range basePosts {
		if _, dup := seen[e.Addr]; dup {
			continue
		}
		if _, dead := ix.tombstones.Load(e.Addr); dead {
			continue
		}
		if ai, ok2 := addrIdx[e.Addr]; ok2 {
			out = append(out, mergedEntry{addrIdx: ai, tf: e.TF})
		}
	}
	return out
}

// tokensForMerged 返回一篇文档在两层合并后的索引词序列。
func (ix *Index) tokensForMerged(addr string) []Token {
	if v, ok := ix.docTokens.Load(addr); ok {
		toks, _ := v.([]Token)
		return toks
	}
	d, done := ix.baseView()
	defer done()
	if d != nil {
		if _, dead := ix.tombstones.Load(addr); dead {
			return nil
		}
		return d.tokensOf(addr)
	}
	return nil
}

// CompactWithBase 在新基座挂上之后收缩 mem 层。
//
// # 为什么必须做
//
// 保存快照时写出的内容 = base + mem。写完之后 mem 层里那些**已经被
// 写进新基座**的文档就变成了纯副本：留着不但白占内存，还会让每次
// 合并查询都多走一遍去重。不做这一步的话，长期运行的实例 mem 层
// 会重新长回全量大小——等于白改。
//
// # 判据为什么是「等价」而不是「写过」
//
// 索引对一篇文档知道的全部就是 (词序列, 词数, 字节数, 时间)。
// 四项完全相同时，mem 里那份与新基座里那份对检索**不可区分**，
// 于是删掉 mem 那份不可能改变任何查询结果——这是可证明的等价，
// 不是「大概率对」。
//
// 不能用「地址相同就删」：保存过程要跑几秒到几十秒，这期间完全可能
// 有并发写入改掉同一篇。那样删掉的就不是副本，而是**唯一的新内容**。
// 四项比对能精确地把并发改写区分出来（它的词序列或时间必然不同）。
//
// 墓碑同理：新基座里已经不包含被删的地址，所以那批墓碑可以清掉；
// 但若新基座里**仍然有**那个地址（说明删除发生在快照读取之后），
// 墓碑必须留着——否则删除会凭空失效。
func (ix *Index) CompactWithBase() (docsFreed, tombstonesFreed int) {
	d, done := ix.baseView()
	defer done()
	if d == nil {
		return 0, 0
	}

	// ① 清掉与基座等价的 mem 文档。
	type victim struct {
		addr   string
		toks   []Token
		docLen int
	}
	var victims []victim
	ix.docLen.Range(func(k, v any) bool {
		addr := k.(string)
		bi, ok := d.docIdx(addr)
		if !ok {
			return true // 基座里没有这篇，它只存在于 mem，必须留着
		}
		memLen, _ := v.(int)
		baseLen, baseSize, baseTime := d.rd.docLayout(bi)
		if memLen != baseLen {
			return true
		}
		if sv, ok2 := ix.docSize.Load(addr); ok2 {
			if n, _ := sv.(int); n != baseSize {
				return true
			}
		}
		if tv, ok2 := ix.docTime.Load(addr); ok2 {
			if t, _ := tv.(int64); t != baseTime {
				return true
			}
		}
		memToks, _ := ix.docTokens.Load(addr)
		memTokens, _ := memToks.([]Token)
		if !sameTokenBag(memTokens, d.tokensOf(addr)) {
			return true // 内容不同（并发改写），mem 那份是唯一的新内容
		}
		victims = append(victims, victim{addr: addr, toks: memTokens, docLen: memLen})
		return true
	})

	if len(victims) > 0 {
		// 按词聚合一次撤完：逐条撤是 O(N²)（每个词都要整份复制 entries）。
		byTok := make(map[Token]map[string]bool, 4096)
		for _, v := range victims {
			seen := make(map[Token]struct{}, len(v.toks))
			for _, t := range v.toks {
				if _, dup := seen[t]; dup {
					continue
				}
				seen[t] = struct{}{}
				set := byTok[t]
				if set == nil {
					set = make(map[string]bool, 1)
					byTok[t] = set
				}
				set[v.addr] = true
			}
			ix.docTokens.Delete(v.addr)
			ix.docLen.Delete(v.addr)
			ix.docSize.Delete(v.addr)
			ix.docTime.Delete(v.addr)
			// 这篇被改写过的文档原先立过墓碑（藏旧基座里那份旧内容）。
			// 新基座里存的已经是它改写后的内容，墓碑继续留着只会
			// 把**正确的那份**藏起来——文档会凭空消失。必须一起清掉。
			if tv, ok := ix.tombstones.LoadAndDelete(v.addr); ok {
				dl, _ := tv.(int64)
				ix.tombDocs.Add(-1)
				ix.tombLen.Add(-dl)
				tombstonesFreed++
			}
		}
		for tok, gone := range byTok {
			if empty := ix.slot(tok).removeMany(gone); empty {
				if v, ok := ix.postings.Load(tok); ok {
					if ps, _ := v.(*postingSlot); ps != nil && len(ps.load().entries) == 0 {
						ix.postings.CompareAndDelete(tok, ps)
					}
				}
			}
		}
		ix.totalDocs.Add(-int64(len(victims)))
		var freed int64
		for _, v := range victims {
			freed += int64(v.docLen)
		}
		ix.sumDocLen.Add(-freed)
		docsFreed = len(victims)
	}

	// ② 清掉「新基座里已经没有这个地址」的墓碑。
	ix.tombstones.Range(func(k, v any) bool {
		addr := k.(string)
		if _, stillThere := d.docIdx(addr); stillThere {
			return true // 删除发生在快照读取之后，墓碑必须留着
		}
		dl, _ := v.(int64)
		if _, loaded := ix.tombstones.LoadAndDelete(addr); loaded {
			ix.tombDocs.Add(-1)
			ix.tombLen.Add(-dl)
			tombstonesFreed++
		}
		return true
	})
	return docsFreed, tombstonesFreed
}

// sameTokenBag 比较两个词序列是否等价（多重集相等，忽略顺序）。
//
// 忽略顺序是有意的：索引只用词频，顺序对检索没有任何影响。
// 按多重集比能让「分词顺序变了但内容相同」也判为等价——那同样
// 不可能改变查询结果。
func sameTokenBag(a, b []Token) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	counts := make(map[Token]int, len(a))
	for _, t := range a {
		counts[t]++
	}
	for _, t := range b {
		n, ok := counts[t]
		if !ok {
			return false
		}
		if n == 1 {
			delete(counts, t)
			continue
		}
		counts[t] = n - 1
	}
	return len(counts) == 0
}

// OpenSnapshotFile 把一份 zmb2 快照当成只读索引打开（供测试与工具使用）。
//
// 与 AttachBase 的区别：它返回一个独立对象而不是挂到某个 Index 上，
// 因此不受该 Index 的 mem 层影响——「这份文件里到底写了什么」
// 这个问题必须能独立回答，否则「头部记账 vs 文件内容」这类
// 一致性检查就没法做。
type SnapshotFile struct{ d *diskIndex }

// Close 解除映射。
func (f *SnapshotFile) Close() {
	if f != nil && f.d != nil {
		f.d.close()
	}
}

// Docs 是文件里的文档数。
func (f *SnapshotFile) Docs() int { return f.d.docs() }

// Terms 是文件里的词数。
func (f *SnapshotFile) Terms() int { return f.d.terms() }

// AllDocs 返回文件里的全部地址。
func (f *SnapshotFile) AllDocs() []string { return f.d.allAddrs() }

// OpenSnapshotFile 打开一个 zmb2 快照文件。
func OpenSnapshotFile(path string) (*SnapshotFile, error) {
	d, err := openDiskIndex(path)
	if err != nil {
		return nil, err
	}
	return &SnapshotFile{d: d}, nil
}
