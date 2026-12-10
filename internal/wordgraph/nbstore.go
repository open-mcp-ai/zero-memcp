package wordgraph

// 邻居表的磁盘存储：算过一次的词，结果追加进文件，下次直接读盘。
//
// # 为什么必须有这一层
//
// 惰性算一个词的共现邻居要遍历它的倒排、再回查每篇的词表：
// 实测 df=1999 的词 306ms，一次 recall 命中五六个词就是一秒以上
// （warm.go 顶部有完整实测）。而邻居是**语料的静态属性**，语料不变
// 时同一个词的邻居不变——每次查询重算、每次重启归零，纯浪费。
//
// 早先的答案是 Warm()：启动后花几分钟把全库算一遍，只放在内存里。
// 于是 `warm=false`（默认）等于「每次现算几秒」，`warm=true` 等于
// 「每次重启几分钟」。两条路都不对——它们都把邻居表当内存态。
// 索引本身早就想明白了：一份只读快照 + 增量写。邻居表也一样。
//
// # 格式
//
// 追加式记录，不自描述版本、不做对齐：
//
//	[u32 记录总长][u32 keyLen][key][u32 n][n × 边]
//	边：[u32 wordLen][word][f32 weight][u8 kind]
//
// 读侧只保留 key → (offset, length) 的偏移表（sync.Map），正文一律
// 用 ReadAt 现读。偏移表是全库词数 × 24B 量级（8.4 万词约 2MB），
// 正文不进堆——这正是索引层同一条原则。
//
// # 陈旧
//
// 语料增长后旧邻居会略旧（共现比例是统计量，差几个文档无感）。
// 不按语料版本分文件，否则每写一次就多一份全量文件。
// ponytail: 邻居表容忍陈旧，只在 `wordgraph rebuild` 时整体重算；
// 需要强一致再按 snapshot id 分代。

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// nbStore 是磁盘上的邻居表。零值不可用，用 openNBStore 打开。
type nbStore struct {
	f    *os.File
	offs sync.Map // Token -> nbRef

	// 所有写都排到这条队列上，由单一 goroutine 顺序追加——
	// 仓库门禁禁止裸 sync.Mutex，而追加本来就该单写者。
	ch   chan nbWrite
	done chan struct{}

	// closing 在关队列之前置位，Put 靠它拒绝关之后的写入。
	closing atomic.Bool

	size atomic.Int64
	err  atomic.Value // error
}

type nbRef struct {
	off int64
	n   int32
}

type nbWrite struct {
	tok Token
	nb  []Neighbor
	ack chan struct{} // 非 nil 表示「落盘后关掉我」
}

// openNBStore 打开（或新建）邻居表文件。
func openNBStore(path string) (*nbStore, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	s := &nbStore{
		f:    f,
		ch:   make(chan nbWrite, 256),
		done: make(chan struct{}),
	}
	if err := s.scan(); err != nil {
		f.Close()
		return nil, err
	}
	go s.loop()
	return s, nil
}

// scan 从头扫一遍，建 key → 偏移 的表。同一个 key 出现多次时后者覆盖
// 前者（追加式更新的语义）。
func (s *nbStore) scan() error {
	var hdr [4]byte
	var off int64
	for {
		if _, err := s.f.ReadAt(hdr[:], off); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			return err
		}
		n := int32(binary.LittleEndian.Uint32(hdr[:]))
		if n <= 8 || n > 1<<20 {
			// 尾部半条记录（上次进程在写一半时被杀）：截掉。
			_ = s.f.Truncate(off)
			break
		}
		buf := make([]byte, n)
		if _, err := s.f.ReadAt(buf, off+4); err != nil {
			_ = s.f.Truncate(off)
			break
		}
		kl := int(binary.LittleEndian.Uint32(buf[0:]))
		if 4+kl > len(buf) {
			_ = s.f.Truncate(off)
			break
		}
		key := Token(buf[4 : 4+kl])
		s.offs.Store(key, nbRef{off: off + 4, n: n})
		off += 4 + int64(n)
	}
	s.size.Store(off)
	return nil
}

// Get 读一个词的邻居。miss 返回 (nil,false)。
func (s *nbStore) Get(tok Token) ([]Neighbor, bool) {
	if s == nil {
		return nil, false
	}
	v, ok := s.offs.Load(tok)
	if !ok {
		return nil, false
	}
	ref, _ := v.(nbRef)
	buf := make([]byte, ref.n)
	if _, err := s.f.ReadAt(buf, ref.off); err != nil {
		return nil, false
	}
	nb, ok := decodeNBRecord(tok, buf)
	if !ok {
		return nil, false
	}
	return nb, true
}

// Has 报一个词是否已经在表里（不读正文）。
func (s *nbStore) Has(tok Token) bool {
	if s == nil {
		return false
	}
	_, ok := s.offs.Load(tok)
	return ok
}

// Put 追加一条记录。
//
// 走队列但不丢弃：队列满时阻塞到有位置——**丢一条就是下次白算 5 秒**，
// 而这已经是「算完的那一刻」，阻塞的时间远小于重算的代价。
//
// 队列本身是为了单写者：仓库门禁禁裸锁，追加天然适合单 goroutine。
func (s *nbStore) Put(tok Token, nb []Neighbor) {
	if s == nil || len(nb) == 0 {
		return
	}
	// 关掉之后不再接受写入。
	//
	// 补算是后台协程，它可能在 Close 之后才算完。没有这道门，
	// 那次 Put 就是 send on closed channel——直接 panic，
	// 而它发生在服务已经停下的时刻，没人能处理。
	//
	// 判 closing 而不是 done：done 要等 loop 退出才关，
	// 而 close(s.ch) 在它之前——那中间就是一段「队列已关、
	// done 还没关」的窗口，正是崩溃发生的地方。
	if s.closing.Load() {
		return
	}
	s.ch <- nbWrite{tok: tok, nb: nb}
}

// Flush 等队列里的写全部落盘。队列是 FIFO，所以一个哨兵就够了。
func (s *nbStore) Flush() {
	if s == nil {
		return
	}
	// 已关就别投哨兵：队列已经关了，投递就是 send on closed channel。
	// Server.Close 与测试清理可能各叫一次，幂等靠这里守。
	if s.closing.Load() {
		return
	}
	ack := make(chan struct{})
	s.ch <- nbWrite{ack: ack}
	<-ack
}

func (s *nbStore) loop() {
	defer close(s.done)
	lastSync := time.Now()
	for w := range s.ch {
		if w.ack != nil {
			close(w.ack)
			continue
		}
		data := encodeNBRecord(w.tok, w.nb)
		off := s.size.Load()
		if _, err := s.f.WriteAt(data, off); err != nil {
			s.err.Store(err)
			continue
		}
		s.size.Store(off + int64(len(data)))
		// 偏移与长度都要跳过最外层 4B 总长——Get 直接把它当记录正文解。
		// scan() 也是这么存的（read 回来走同一条解码路径）。
		s.offs.Store(w.tok, nbRef{off: off + 4, n: int32(len(data) - 4)})
		if time.Since(lastSync) > syncEvery {
			_ = s.f.Sync()
			lastSync = time.Now()
		}
	}
}

// syncEvery 是把 OS 缓冲刷到磁盘的间隔。
//
// 服务是被 `taskkill //F` 停的（见发布惯例），那条路径不给任何收尾机会——
// 只有内核缓冲里的字节是安全的。不定期 sync 的话，一次强杀就丢掉
// 最近算出来的全部邻居，下次重启又白算几秒。
//
// 5 秒：邻居表的追加量在一次发布周期里是几百条记录的量级，
// 这个频率的写放大可以忽略，而丢一条就是 5 秒白算。
const syncEvery = 5 * time.Second

// Close 关文件。调用前应先 Flush。
//
// 用 defer 关，而不是在每条 return 前自己写：早先的写法是
// 「先 return 队列错误，否则 return f.Close()」——一旦队列里有过写失败，
// 那个 return 就把关文件绕过去了，句柄活到进程结束。
// 实测（2026-12-10）：Server.Close 之后 wordgraph.nb 仍被占用，
// 测试的 TempDir 清理报 "The process cannot access the file"。
// 一个写错误不值得让资源泄漏，所以错误与释放分开：
// 文件无论如何关，错误照旧返回。
func (s *nbStore) Close() error {
	if s == nil {
		return nil
	}
	// 幂等：Server.Close 与测试清理都会叫它，第二次必须是空操作。
	if !s.closing.CompareAndSwap(false, true) {
		return nil
	}
	defer func() { _ = s.f.Close() }()
	close(s.ch)
	// 等 loop 把队列排空并退出，再关文件（defer 在返回时执行）。
	// 不等的话，f.Close() 会与 loop 里的 WriteAt 撞在一起。
	<-s.done
	if err, ok := s.err.Load().(error); ok && err != nil {
		return err
	}
	return nil
}

// ── 编解码 ────────────────────────────────────────────────────

// Kind 只有两种取值，落盘用一个字节。非共现一律按语义读回，
// 这样将来加第三种边也不会读出错值——只会读到「语义」。
func kindByte(k Kind) byte {
	if k == KindCooccur {
		return 1
	}
	return 0
}

func byteKind(b byte) Kind {
	if b == 1 {
		return KindCooccur
	}
	return KindSemantic
}

func encodeNBRecord(tok Token, nb []Neighbor) []byte {
	n := 4 + len(tok) + 4
	for _, e := range nb {
		n += 4 + len(e.Word) + 4 + 1
	}
	buf := make([]byte, 4+n)
	binary.LittleEndian.PutUint32(buf[0:], uint32(n))
	binary.LittleEndian.PutUint32(buf[4:], uint32(len(tok)))
	copy(buf[8:], tok)
	p := 8 + len(tok)
	binary.LittleEndian.PutUint32(buf[p:], uint32(len(nb)))
	p += 4
	for _, e := range nb {
		binary.LittleEndian.PutUint32(buf[p:], uint32(len(e.Word)))
		copy(buf[p+4:], e.Word)
		p += 4 + len(e.Word)
		binary.LittleEndian.PutUint32(buf[p:], math.Float32bits(e.Weight))
		p += 4
		buf[p] = kindByte(e.Kind)
		p++
	}
	return buf
}

// decodeNBRecord 解一条记录（buf 不含最外层的 4B 总长）。
func decodeNBRecord(tok Token, buf []byte) ([]Neighbor, bool) {
	if len(buf) < 4 {
		return nil, false
	}
	kl := int(binary.LittleEndian.Uint32(buf[0:]))
	if 4+kl+4 > len(buf) {
		return nil, false
	}
	if Token(buf[4:4+kl]) != tok {
		return nil, false
	}
	p := 4 + kl
	n := int(binary.LittleEndian.Uint32(buf[p:]))
	p += 4
	if n < 0 || n > len(buf) {
		return nil, false
	}
	out := make([]Neighbor, 0, n)
	for i := 0; i < n; i++ {
		if p+4 > len(buf) {
			return nil, false
		}
		wl := int(binary.LittleEndian.Uint32(buf[p:]))
		p += 4
		if p+wl+5 > len(buf) {
			return nil, false
		}
		w := Token(buf[p : p+wl])
		p += wl
		weight := math.Float32frombits(binary.LittleEndian.Uint32(buf[p:]))
		p += 4
		kind := byteKind(buf[p])
		p++
		out = append(out, Neighbor{Word: w, Weight: weight, Kind: kind})
	}
	return out, true
}

// String 给日志用。
func (s *nbStore) String() string {
	if s == nil {
		return "nbStore(nil)"
	}
	return fmt.Sprintf("nbStore(%d words)", s.size.Load())
}
