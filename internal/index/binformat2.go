package index

// zmb2：随机可访问的索引快照格式，供 mmap 直接读取。
//
// # 为什么需要第二种格式
//
// zmb1（binformat.go）是**顺序** varint 流：要读到第 k 个词的倒排，
// 必须把前 k-1 个词全部解出来。它唯一的用途是「启动时一次性反序列化
// 成内存结构」，而那份内存结构就是 2026-12-08 实测 10.6 GB 的来源：
//
//	postingEntry{Addr string, TF int}  3548 万条 × 24B  =  812 MB
//	byAddr map[string]int              41 万个 map     ≈ 1015 MB
//	docTokens []Token                  6931 万个 × 16B  ≈ 1270 MB
//	vecBlock.vecs []float32            140047 × 1024×4B =  547 MB
//	—— 以上还只是「活对象」，pprof 实测 6049 MB，
//	   其余是 addMany/removeMany 复制切片的残留。
//
// 这些结构全部是为了「在内存里随机访问」。而随机访问本来就可以直接
// 发生在映射到地址空间的文件上：一次 page fault 就是一次磁盘读，
// 操作系统会自己决定哪些页值得留在物理内存里。那正是我们要的
// ——不需要自己写 LRU，也不需要常驻。
//
// # 布局
//
// 全部小端。所有「表」都是定宽 u64/u32，可以 O(1) 定位：
//
//	magic       "zmb2"
//	版本        u32
//	文档数 D    u32
//	词数   T    u32
//	保留        u32
//	addrs       D × (u32 len + bytes)      地址（文档键）
//	addrOff     D × u64                    第 i 个地址在 addrs 里的偏移
//	terms       T × (u32 len + bytes)      词
//	termOff     T × u64                    第 i 个词在 terms 里的偏移
//	docs        D × (u32 docLen, u32 docSize, i64 docTime)   24B 定宽
//	postOff     T × u64                    第 i 个词的倒排在 posts 里的偏移
//	postCnt     T × u32                    第 i 个词的倒排条目数
//	tokOff      D × u64                    第 i 篇的 token 序列在 toks 里的偏移
//	tokCnt      D × u32                    第 i 篇的 token 数
//	posts       Σ (u32 addrIdx, u32 tf)    倒排条目，8B 定宽
//	toks        Σ u32 termIdx              token 序列，4B 定宽
//
// # 为什么这样排
//
// 把同类数据聚在一起（SoA），查询一个词时只碰 postOff/postCnt 两个
// 数组的相邻项 + posts 里连续的一段——都是顺序访问。若按词交错排布
// （AoS），8 字节的条目会被 len 前缀割裂，每次读取跨越两页。
//
// 地址与词本身用 len 前缀的变长串而不是定宽：地址实测平均 79 字节，
// 定宽 96 会浪费 20%；而 addrOff/termOff 已经给出定宽跳板，
// 变长不影响随机访问。

import (
	"encoding/binary"
	"fmt"
	"os"
	"sort"
)

const binV2Magic = "zmb2"

// 各部分在文件里的偏移量，由 header 计算得出。
type v2Layout struct {
	docs, terms int

	addrsOff, addrOffOff   int
	termsOff, termOffOff   int
	docTableOff            int
	postOffOff, postCntOff int
	tokOffOff, tokCntOff   int
	postsOff, toksOff      int
	postsCount, toksCount  int
	total                  int
}

const v2HeaderSize = 20 // magic4 + ver4 + docs4 + terms4 + pad4

// v2LayoutFor 按各表规模算出整体布局。
//
// 抽成纯函数是为了让写端和读端用同一份计算：两处各写一遍，某天
// 一边改了字段顺序，读端会把 token 偏移当成倒排偏移用——症状是
// 「搜索返回了别的文档的词」，完全不报错。
func v2LayoutFor(docs, terms, postsCount, toksCount int) v2Layout {
	var l v2Layout
	l.docs, l.terms = docs, terms
	l.postsCount, l.toksCount = postsCount, toksCount

	off := v2HeaderSize
	l.addrsOff = off
	off += 0 // addrs 是变长区，先占位；其长度由 writeV2 填入
	l.termsOff = 0
	l.docTableOff = 0
	l.postOffOff = 0
	l.postCntOff = 0
	l.tokOffOff = 0
	l.tokCntOff = 0
	l.postsOff = 0
	l.toksOff = 0
	l.total = 0
	return l
}

// v2Reader 是快照上的只读视图。
//
// 它不持有任何解码后的结构：每次查询都按偏移就地读。数据落在
// 操作系统的 page cache 里，进程的常驻内存只包含真正被摸过的页。
//
// 字节从哪来由 src 决定，有两个实现：mmap（零拷贝切片）与文件
// （ReadAt + 分块缓存）。两者共用同一套偏移计算，所以快照格式
// 不会因为「这台机器能不能 mmap」而分叉。
type v2Reader struct {
	src dataSource

	docs, terms int

	// 各表的基址与步长。全部定宽，所以是 base + i*step。
	addrOffBase  int
	termOffBase  int
	docTableBase int
	postOffBase  int
	postCntBase  int
	tokOffBase   int
	tokCntBase   int
	postsBase    int
	toksBase     int

	// addrsBase / termsBase 是变长串区起点。
	addrsBase int
	termsBase int
}

func (r *v2Reader) u32(off int) uint32 {
	return binary.LittleEndian.Uint32(r.src.at(off, 4))
}

func (r *v2Reader) u64(off int) uint64 {
	return binary.LittleEndian.Uint64(r.src.at(off, 8))
}

func (r *v2Reader) i64(off int) int64 {
	return int64(binary.LittleEndian.Uint64(r.src.at(off, 8)))
}

// strAt 读一个 len 前缀的变长串。off 指向长度字段。
// strAt 返回串区里偏移 off 处的字符串（长度前缀 u32 + 字节）。
//
// # 为什么这里是复制，而不是 unsafe.String 零拷贝
//
// 试过了，会悬空。基座是 mmap 的只读映射，用 unsafe.String 指过去
// 可以完全免掉这次分配——实测这一项在 inuse_space 里是 269 MB
// （2026-12-08，140047 篇时）。
//
// 但这些 string 会**逃出借用期**：PostingsOf 返回的 postingEntry.Addr、
// DocTokensOf 返回的 []Token、SearchCoveredReal 返回的命中地址，都是
// 指进映射的字符串。借用（baseReaders）只在调用内部有效，一返回就
// 释放；此时如果恰好换基座，旧映射被 unmap，这些字符串立刻悬空——
// 读它们拿到的是别的进程的页，或者直接访问违例。
//
// 要安全地零拷贝，前提是让这些下标一直以整数形式传下去（u32 下标，
// 到最外层再拼字符串），或者把借用期延长到整个请求。两者都是独立
// 的改造，不在这一步里做。先要正确，再要省。
func (r *v2Reader) strAt(off int) string {
	n := int(r.u32(off))
	return string(r.src.at(off+4, n))
}

// addr 返回第 i 篇的地址。
func (r *v2Reader) addr(i int) string {
	return r.strAt(r.addrsBase + int(r.u64(r.addrOffBase+i*8)))
}

// term 返回第 i 个词。
func (r *v2Reader) term(i int) string {
	return r.strAt(r.termsBase + int(r.u64(r.termOffBase+i*8)))
}

// termIndex 在词表里二分查找。词表按字节序升序排列（写端保证）。
func (r *v2Reader) termIndex(tok string) (int, bool) {
	lo, hi := 0, r.terms
	for lo < hi {
		mid := (lo + hi) / 2
		s := r.term(mid)
		if s == tok {
			return mid, true
		}
		if s < tok {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return 0, false
}

// docLayout 是第 i 篇的三个标量。
func (r *v2Reader) docLayout(i int) (docLen, docSize int, docTime int64) {
	base := r.docTableBase + i*24
	return int(r.u32(base)), int(r.u32(base + 4)), r.i64(base + 8)
}

// postings 返回第 ti 个词的倒排条目（就地解码，不分配）。
//
// 返回的是 buf 上的一个 [][2]uint32 视图——调用方只读，且不可保留
// 超过本次查询（文件可能被重新映射）。要留下就自己复制。
func (r *v2Reader) postings(ti int) []byte {
	if ti < 0 || ti >= r.terms {
		return nil
	}
	n := int(r.u32(r.postCntBase + ti*4))
	if n == 0 {
		return nil
	}
	off := r.postsBase + int(r.u64(r.postOffBase+ti*8))*8
	return r.src.at(off, n*8)
}

// tokens 返回第 di 篇的 token 下标序列（就地视图，同 postings 的约束）。
func (r *v2Reader) tokenIdx(di int) []byte {
	if di < 0 || di >= r.docs {
		return nil
	}
	n := int(r.u32(r.tokCntBase + di*4))
	if n == 0 {
		return nil
	}
	off := r.toksBase + int(r.u64(r.tokOffBase+di*8))*4
	return r.src.at(off, n*4)
}

// countDocs 是文档数。
func (r *v2Reader) countDocs() int { return r.docs }

// countTerms 是词数。
func (r *v2Reader) countTerms() int { return r.terms }

// v2Layout 算快照里五个定宽表的起点。
//
// # 为什么单独一份
//
// 两处需要它：openV2 要定位各表才能读，fileSource.prime 要知道
// 「热区该读到哪」。写成两遍的后果是它们迟早分叉，而分叉的表现是
// 「有的词查得到有的查不到」——比慢可怕得多。
//
// 全部是纯函数，不需要一个字节的快照内容。
func v2TablesEnd(docs, terms int) int {
	return v2HeaderSize + docs*8 + terms*8 + docs*24 + terms*8 + terms*4 + docs*8 + docs*4
}
func v2AddrOffBase(docs int) int         { return v2HeaderSize }
func v2TermOffBase(docs, terms int) int  { return v2AddrOffBase(docs) + docs*8 }
func v2DocTableBase(docs, terms int) int { return v2TermOffBase(docs, terms) + terms*8 }
func v2PostOffBase(docs, terms int) int  { return v2DocTableBase(docs, terms) + docs*24 }
func v2PostCntBase(docs, terms int) int  { return v2PostOffBase(docs, terms) + terms*8 }
func v2TokOffBase(docs, terms int) int   { return v2PostCntBase(docs, terms) + terms*4 }
func v2TokCntBase(docs, terms int) int   { return v2TokOffBase(docs, terms) + docs*8 }
func v2AddrsBase(docs, terms int) int    { return v2TablesEnd(docs, terms) }

// openV2 校验一个 zmb2 数据源并定位各表。
//
// 只做边界校验，不做内容校验：快照是缓存，坏了就整体重建
// （调用方收到错误后走全量重建，那是 40 分钟，但仍比读到错数据好）。
func openV2(src dataSource) (*v2Reader, error) {
	size := src.size()
	if size < v2HeaderSize {
		return nil, fmt.Errorf("snapshot too short: %d bytes", size)
	}
	if magic := string(src.at(0, 4)); magic != binV2Magic {
		return nil, fmt.Errorf("bad snapshot magic %q", magic)
	}
	r := &v2Reader{src: src}
	r.docs = int(r.u32(8))
	r.terms = int(r.u32(12))

	// 表按固定顺序紧接头部。布局只在 v2Layout 里算一次——
	// ReadAt 模式的预读（fileSource.prime）用的是同一组函数，
	// 两份偏移数学一先一后改动，症状是「有的词查得到有的查不到」。
	r.addrOffBase = v2AddrOffBase(r.docs)
	r.termOffBase = v2TermOffBase(r.docs, r.terms)
	r.docTableBase = v2DocTableBase(r.docs, r.terms)
	r.postOffBase = v2PostOffBase(r.docs, r.terms)
	r.postCntBase = v2PostCntBase(r.docs, r.terms)
	r.tokOffBase = v2TokOffBase(r.docs, r.terms)
	r.tokCntBase = v2TokCntBase(r.docs, r.terms)
	p := v2TablesEnd(r.docs, r.terms)

	// 变长区（地址串、词串）紧接在定宽表之后。它们的长度不是定值，
	// 但 addrOff/termOff 的最后一项 + 串长给出了终点。
	r.addrsBase = p
	if r.docs > 0 {
		last := int(r.u64(r.addrOffBase + (r.docs-1)*8))
		p += last + 4 + int(r.u32(r.addrsBase+last))
	}
	r.termsBase = p
	if r.terms > 0 {
		last := int(r.u64(r.termOffBase + (r.terms-1)*8))
		p += last + 4 + int(r.u32(r.termsBase+last))
	}
	r.postsBase = p
	// posts/toks 的长度同样由最后一项推出。
	if r.terms > 0 {
		lastOff := int(r.u64(r.postOffBase + (r.terms-1)*8))
		lastCnt := int(r.u32(r.postCntBase + (r.terms-1)*4))
		p += (lastOff + lastCnt) * 8
	}
	r.toksBase = p
	if r.docs > 0 {
		lastOff := int(r.u64(r.tokOffBase + (r.docs-1)*8))
		lastCnt := int(r.u32(r.tokCntBase + (r.docs-1)*4))
		p += (lastOff + lastCnt) * 4
	}

	if p > size {
		return nil, fmt.Errorf("snapshot truncated: tables need %d bytes, have %d", p, size)
	}
	return r, nil
}

// v2FileSize 给写端算最终文件大小。
func v2FileSize(addrs []string, terms []string, postsCount, toksCount int) int {
	n := v2HeaderSize
	n += len(addrs)*8 + len(terms)*8
	n += len(addrs) * 24
	n += len(terms)*8 + len(terms)*4
	n += len(addrs)*8 + len(addrs)*4
	for _, a := range addrs {
		n += 4 + len(a)
	}
	for _, t := range terms {
		n += 4 + len(t)
	}
	n += postsCount * 8
	n += toksCount * 4
	return n
}

// WriteV2 把一份视图写成 zmb2，并返回文件大小。
//
// 写入顺序必须与 openV2 的定位顺序完全一致：两边各写一遍表顺序，
// 某天一边改了顺序就会把倒排当 token 读，而且不报错。
func WriteV2(path string, v *RawView, sortedTerms []Token) (int64, error) {
	// 词表必须排序：读端用二分查找定位词。未排序的话查找会漏，
	// 表现为「某些词永远搜不到」——最难查的那种 bug。
	addrs := make([]string, 0, len(v.DocLen))
	for a := range v.DocLen {
		addrs = append(addrs, a)
	}
	sort.Strings(addrs)

	terms := make([]string, len(sortedTerms))
	for i, t := range sortedTerms {
		terms[i] = string(t)
	}

	// 先算总长，一次分配写完。分段 append 会让写端自己也吃一份内存，
	// 而这个函数的目的恰恰是不吃内存。
	postsCount, toksCount := 0, 0
	for _, t := range sortedTerms {
		postsCount += len(v.Postings[t])
	}
	for _, a := range addrs {
		toksCount += len(v.DocTokens[a])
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

	// 变长区：地址串
	addrBlob := p
	for i, a := range addrs {
		binary.LittleEndian.PutUint64(buf[addrOffBase+i*8:], uint64(p-addrBlob))
		binary.LittleEndian.PutUint32(buf[p:], uint32(len(a)))
		copy(buf[p+4:], a)
		p += 4 + len(a)
	}
	// 变长区：词串
	termBlob := p
	for i, t := range terms {
		binary.LittleEndian.PutUint64(buf[termOffBase+i*8:], uint64(p-termBlob))
		binary.LittleEndian.PutUint32(buf[p:], uint32(len(t)))
		copy(buf[p+4:], t)
		p += 4 + len(t)
	}
	// 文档标量表
	for i, a := range addrs {
		base := docTableBase + i*24
		binary.LittleEndian.PutUint32(buf[base:], uint32(v.DocLen[a]))
		binary.LittleEndian.PutUint32(buf[base+4:], uint32(v.DocSize[a]))
		binary.LittleEndian.PutUint64(buf[base+8:], uint64(v.DocTime[a]))
	}
	// 倒排：按词顺序连续写，偏移以「条目下标」为单位（8B/条）
	addrIdx := make(map[string]int, len(addrs))
	for i, a := range addrs {
		addrIdx[a] = i
	}
	postsBlob := p
	pi := 0
	for i, t := range sortedTerms {
		m := v.Postings[t]
		binary.LittleEndian.PutUint64(buf[postOffBase+i*8:], uint64(pi))
		binary.LittleEndian.PutUint32(buf[postCntBase+i*4:], uint32(len(m)))
		for a, tf := range m {
			if ai, ok := addrIdx[a]; ok {
				binary.LittleEndian.PutUint32(buf[postsBlob+pi*8:], uint32(ai))
				binary.LittleEndian.PutUint32(buf[postsBlob+pi*8+4:], uint32(tf))
				pi++
			}
		}
	}
	p += postsCount * 8
	// token 序列：偏移以「下标」为单位（4B/条）
	toksBlob := p
	ti := 0
	for i, a := range addrs {
		idx := make([]int, 0, len(v.DocTokens[a]))
		for _, tk := range v.DocTokens[a] {
			if j, ok := sort.SearchStrings(terms, string(tk)), true; ok {
				if j < len(terms) && terms[j] == string(tk) {
					idx = append(idx, j)
				}
			}
		}
		binary.LittleEndian.PutUint64(buf[tokOffBase+i*8:], uint64(ti))
		binary.LittleEndian.PutUint32(buf[tokCntBase+i*4:], uint32(len(idx)))
		for _, j := range idx {
			binary.LittleEndian.PutUint32(buf[toksBlob+ti*4:], uint32(j))
			ti++
		}
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o644); err != nil {
		return 0, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return 0, err
	}
	return int64(len(buf)), nil
}

// WriteV2Snapshot 把一份已摊平的 Snapshot 写成 zmb2。
//
// # 为什么不用 WriteV2
//
// WriteV2 接收 *RawView（map 套 map），那是**写盘前重建一份索引**：
// 140047 篇时它在内存里造 35.78M 个 map 条目，峰值再加 1 GB 以上。
// 而 Snapshot 已经是紧凑的并行切片（Addrs/DocLen/Postings/Tokens 全
// 按下标对齐），直接按顺序写就是 zmb2 的布局，一次分配都不用多。
//
// 换句话说：这条路径存在的意义就是「写盘时不比索引本身更占内存」。
func WriteV2Snapshot(s *Snapshot, path string) (int64, error) {
	// 词表必须排序：读端靠二分定位词。
	//
	// Snapshot 的 Terms 来自 map 遍历，顺序随机，所以这里必须排——
	// 但只排一份下标，不动 s.Terms 本身（它可能与调用方的其他用途共享）。
	termOrder := make([]int, len(s.Terms))
	for i := range termOrder {
		termOrder[i] = i
	}
	sort.Slice(termOrder, func(a, b int) bool {
		return s.Terms[termOrder[a]] < s.Terms[termOrder[b]]
	})
	// termNew[i] = 旧下标 i 在排序后的新位置，写 token 序列时要用。
	termNew := make([]int32, len(s.Terms))
	for newIdx, oldIdx := range termOrder {
		termNew[oldIdx] = int32(newIdx)
	}
	terms := make([]string, len(termOrder))
	for i, oldIdx := range termOrder {
		terms[i] = s.Terms[oldIdx]
	}

	postsCount, toksCount := 0, 0
	for _, e := range s.Postings {
		postsCount += len(e)
	}
	for _, t := range s.Tokens {
		toksCount += len(t)
	}

	buf := make([]byte, v2FileSize(s.Addrs, terms, postsCount, toksCount))
	copy(buf[:4], binV2Magic)
	binary.LittleEndian.PutUint32(buf[4:], 2)
	binary.LittleEndian.PutUint32(buf[8:], uint32(len(s.Addrs)))
	binary.LittleEndian.PutUint32(buf[12:], uint32(len(terms)))

	p := v2HeaderSize
	addrOffBase := p
	p += len(s.Addrs) * 8
	termOffBase := p
	p += len(terms) * 8
	docTableBase := p
	p += len(s.Addrs) * 24
	postOffBase := p
	p += len(terms) * 8
	postCntBase := p
	p += len(terms) * 4
	tokOffBase := p
	p += len(s.Addrs) * 8
	tokCntBase := p
	p += len(s.Addrs) * 4

	addrBlob := p
	for i, a := range s.Addrs {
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
	for i := range s.Addrs {
		base := docTableBase + i*24
		binary.LittleEndian.PutUint32(buf[base:], uint32(s.DocLen[i]))
		binary.LittleEndian.PutUint32(buf[base+4:], uint32(s.DocSize[i]))
		binary.LittleEndian.PutUint64(buf[base+8:], uint64(s.DocTime[i]))
	}

	// 倒排按词的新顺序连续写。s.Postings 是旧下标，用 termOrder 换算。
	postsBlob := p
	pi := 0
	for newIdx, oldIdx := range termOrder {
		entries := s.Postings[oldIdx]
		binary.LittleEndian.PutUint64(buf[postOffBase+newIdx*8:], uint64(pi))
		binary.LittleEndian.PutUint32(buf[postCntBase+newIdx*4:], uint32(len(entries)))
		for _, e := range entries {
			binary.LittleEndian.PutUint32(buf[postsBlob+pi*8:], uint32(e.AddrIdx))
			binary.LittleEndian.PutUint32(buf[postsBlob+pi*8+4:], uint32(e.TF))
			pi++
		}
	}
	p += postsCount * 8

	// token 序列：s.Tokens 里存的是旧词下标，写成新下标。
	toksBlob := p
	ti := 0
	for i := range s.Addrs {
		toks := s.Tokens[i]
		binary.LittleEndian.PutUint64(buf[tokOffBase+i*8:], uint64(ti))
		binary.LittleEndian.PutUint32(buf[tokCntBase+i*4:], uint32(len(toks)))
		for _, oldIdx := range toks {
			if oldIdx >= 0 && oldIdx < len(termNew) {
				binary.LittleEndian.PutUint32(buf[toksBlob+ti*4:], uint32(termNew[oldIdx]))
				ti++
			}
		}
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o644); err != nil {
		return 0, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return 0, err
	}
	return int64(len(buf)), nil
}
