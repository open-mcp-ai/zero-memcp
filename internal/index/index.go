// Package index 把可索引的块变成倒排表。
//
// 只做一件事：词 → 块。没有语义、没有模型、没有网络。
// 复杂度全部花在「哪些词值得记」上，因为噪音词会让联想变成随机数。
package index

import (
	"encoding/binary"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// Token 是一个索引词。
//
// 中文按二元组切分（"记忆服务" → 记忆/忆服/服务），英文按词切分并小写化。
// 不做词性标注、不做同义词扩展——那需要模型，而这一层刻意不用模型。
type Token string

// postingEntry 是倒排表里的一条：某篇文档、词频。
type postingEntry struct {
	Addr string
	TF   int
}

// postingList 是一个词的倒排列表（不可变，发布后不再修改）。
//
// # 为什么没有 byAddr 索引
//
// 早先这里有一个 map[string]int 供撤销时 O(1) 定位。实测（2026-12-08，
// 140047 篇 / 413990 词 / 3548 万条倒排）它值 908 MB —— 平均每词
// 86 条，一个 map 摊 2.3 KB，而它唯一服务的是「单条 add/remove」。
//
// 撤销的批量路径（removeMany/RemoveBatch）本来就不查它，一直是线性扫。
// 单条路径改成线性扫的代价实测是 0.21 ms/次（495 token × 平均 df 86
// × 5ns），而 put 本身要走网络、读盘、分词——这 0.21 ms 不在关键路径上。
//
// 换句话说：908 MB 换 0.21 ms。手机装不下前者，等得起后者。
type postingList struct {
	entries []postingEntry
}

// postingSlot 是一个词的写入槽：一槽令牌串行化对该词的追加/撤销，
// list 原子发布不可变切片。
//
// 为什么按词分段而不是整个索引一把锁：常见词有几千篇文档，
// 罕见词只有一篇。全局锁会让「写一个罕见词」等「写一个常见词」。
type postingSlot struct {
	tok  chan struct{}
	list atomic.Pointer[postingList]
}

func newPostingSlot() *postingSlot {
	s := &postingSlot{tok: make(chan struct{}, 1)}
	s.list.Store(&postingList{})
	return s
}

// acquire 取该词的写令牌。
func (ps *postingSlot) acquire() func() {
	select {
	case ps.tok <- struct{}{}:
		return func() { <-ps.tok }
	default:
	}
	// 慢路径：等到有上界，而不是无限挂住。
	t := time.NewTimer(5 * time.Second)
	defer t.Stop()
	select {
	case ps.tok <- struct{}{}:
		return func() { <-ps.tok }
	case <-t.C:
		// 超时也放行：索引写入不是事务，丢掉一次更新比让写者永久
		// 阻塞要好——下一次全量重建会补齐。
		return func() {}
	}
}

func (ps *postingSlot) load() *postingList {
	if l := ps.list.Load(); l != nil {
		return l
	}
	return &postingList{}
}

// add 往该词的倒排里加一条。返回是否有变化。
func (ps *postingSlot) add(addr string, tf int) {
	release := ps.acquire()
	defer release()
	cur := ps.load()
	// 线性找一遍；已在表里就原地换 tf，否则追加。
	//
	// 早先这里先查 byAddr 再做线性扫（查不到才扫），等于两条路都要走。
	// 现在只剩一条：平均 86 条，扫完约 0.4 µs。见 postingList 的说明。
	for i := range cur.entries {
		if cur.entries[i].Addr == addr {
			next := make([]postingEntry, len(cur.entries))
			copy(next, cur.entries)
			next[i].TF = tf
			ps.list.Store(&postingList{entries: next})
			return
		}
	}
	next := make([]postingEntry, len(cur.entries), len(cur.entries)+1)
	copy(next, cur.entries)
	next = append(next, postingEntry{Addr: addr, TF: tf})
	ps.list.Store(&postingList{entries: next})
}

// addMany 一次写入该词的多个 (addr, tf)，只做一次拷贝。
//
// # 为什么必须有它
//
// entries 是不可变切片，每次 add 都要整份复制（那是为了让读侧免锁）。
// 单条 add 在活系统里没问题——一次只加一篇。但冷建是「N 篇文档共享
// 同一批常见词」，逐条 add 就退化成 O(N²)：一个出现在全部 5,000 篇里的
// 中文二元组，累计复制 0+1+…+4,999 ≈ 1,250 万条记录。
//
// 实测 5,000 篇冷建：分词 20ms，倒排写入 7.04 秒（348 倍）。也就是说
// 分词从来不是瓶颈，全耗在重复拷贝上。
//
// addMany 把「该词在这批里的所有文档」一次合并进去：每词一次令牌、
// 一次分配、一次拷贝，总量降到 O(N)。
func (ps *postingSlot) addMany(pairs []postingEntry) {
	if len(pairs) == 0 {
		return
	}
	release := ps.acquire()
	defer release()

	cur := ps.load()
	// 已存在同一 addr 的不该出现（冷建时索引为空），但活系统合并写入
	// 可能遇到，按「后写覆盖」处理，与 add 的语义一致。
	merged := make([]postingEntry, 0, len(cur.entries)+len(pairs))
	updated := make(map[string]int, len(pairs))
	for _, e := range pairs {
		updated[e.Addr] = e.TF
	}
	seen := make(map[string]bool, len(pairs))
	for _, e := range cur.entries {
		if tf, ok := updated[e.Addr]; ok {
			merged = append(merged, postingEntry{Addr: e.Addr, TF: tf})
			seen[e.Addr] = true
			continue
		}
		merged = append(merged, e)
	}
	for _, e := range pairs {
		if seen[e.Addr] {
			continue
		}
		merged = append(merged, e)
	}

	ps.list.Store(&postingList{entries: merged})
}

// remove 从该词的倒排里删掉一条。返回该词是否已空。
func (ps *postingSlot) remove(addr string) bool {
	release := ps.acquire()
	defer release()
	cur := ps.load()
	pos := -1
	for i := range cur.entries {
		if cur.entries[i].Addr == addr {
			pos = i
			break
		}
	}
	if pos < 0 {
		return len(cur.entries) == 0
	}
	next := make([]postingEntry, 0, len(cur.entries)-1)
	next = append(next, cur.entries[:pos]...)
	next = append(next, cur.entries[pos+1:]...)
	ps.list.Store(&postingList{entries: next})
	return len(next) == 0
}

// removeMany 一次撤掉该词的多个 addr，只做一次拷贝。
//
// 与 remove 的区别就是拷贝次数：remove 撤一个 addr 就整份复制一遍
// entries，而「换掉一整条分支」要撤掉两万篇共同命中的常见词——
// 实测 20,448 篇逐条 remove 要 4m33s，按词聚合后是同一个量级里的
// 零头。语义与 remove 一致：撤掉的 addr 不存在时不算错。
func (ps *postingSlot) removeMany(gone map[string]bool) bool {
	if len(gone) == 0 {
		return false
	}
	release := ps.acquire()
	defer release()
	cur := ps.load()
	next := make([]postingEntry, 0, len(cur.entries))
	for _, e := range cur.entries {
		if gone[e.Addr] {
			continue
		}
		next = append(next, e)
	}
	if len(next) == len(cur.entries) {
		// 一个都没命中：不写回，也不复制。
		return len(cur.entries) == 0
	}
	ps.list.Store(&postingList{entries: next})
	return len(next) == 0
}

// Index 是倒排表。
//
// # 为什么没有锁
//
// 五个维度都拆成「每 key 独立」的原子容器：
//
//   - postings：词 → postingSlot（一槽令牌串行化同词、跨词并行）
//   - docLen / docSize / docTime / docTokens：sync.Map，每文档独立
//   - totalDocs / sumDocLen：atomic
//
// 读者全程只做 Load，永不阻塞写者，写者永不阻塞读者。
//
// 早先这里是一片裸 map，靠调用方（Server）用一把全局 RWMutex 保护。
// 那条纪律漏了两次，第二次是 fatal error: concurrent map iteration
// and map write —— 进程直接没掉，三方瞬间失明。
type Index struct {
	postings  sync.Map // Token -> *postingSlot
	docLen    sync.Map // addr -> int
	docSize   sync.Map // addr -> int
	docTime   sync.Map // addr -> int64
	docTokens sync.Map // addr -> []Token
	// totalDocs 是块总数；sumDocLen 是长度总和（avgLen 的分子）。
	// 缓存 sumDocLen 是为了让 Search 不必遍历全部文档算平均长度。
	totalDocs atomic.Int64
	sumDocLen atomic.Int64

	// base 是只读的磁盘基座（见 diskindex.go），可为 nil。
	//
	// # 为什么是「基座」而不是「另一份索引」
	//
	// 140047 篇的倒排表解码进内存是 2058 MB，而它全是只读数据。
	// 把它留在 mmap 里按偏移读，常驻成本从「2058 MB」降到
	// 「真正被查到的那些页」——没被搜过的词根本不进内存。
	//
	// 新写入的东西塞不进只读映射，所以完整形态是两层：
	// 读时先查 mem 层（新写入 + 覆盖），未命中再查 base（历史全量）。
	// 写入永不碰 base；当 mem 层积累到一定量时整体重写快照
	// （见 Compact），这是 LSM 的思路但只有两层、不需要合并树。
	base atomic.Pointer[diskIndex]

	// baseDocs/baseTerms 是 base 的规模，用于 Docs()/Terms() 在
	// 有基座时把两层的数量相加（而不是只报 mem 层）。
	baseDocs  atomic.Int64
	baseTerms atomic.Int64

	// tombstones 记录「已经从基座里删掉」的地址。
	//
	// # 为什么必须有
	//
	// 基座是 mmap 的只读映射，删不了。而删除在记忆库里是日常操作
	// （换掉一整条分支要撤两万篇）。没有墓碑的话：
	//
	//	Remove(addr) → mem 层的倒排条目删掉了
	//	              → base 层的那条还在
	//	              → 下次 PostingsOf 合并两层，它**又回来了**
	//
	// 症状是「文件删了但还能 recall 到」——而 Git 里确实没有了，
	// 调用方读它报 not found。搜得到读不到，比搜不到更贵。
	//
	// # 为什么不直接重写快照
	//
	// 重写要 40 分钟级（140047 篇全量），而删除是秒级操作。
	// 墓碑让删除保持 O(1)，代价是查询时多一次 map 查找。
	// 墓碑攒到一定量才触发 Compaction 重写快照。
	// 值是该地址在基座里的词数（docLen）：移除时要能从
	// 「基座总词数」里扣掉它，否则 avgLen 会一直按未删的算。
	tombstones sync.Map // addr -> int64

	// tombDocs/tombLen 是墓碑的汇总，供 Docs()/Search 的 N 与 avgLen 使用。
	// 用原子量而不是每次遍历 tombstones：后者在检索热路径上。
	tombDocs atomic.Int64
	tombLen  atomic.Int64
}

// tomb 给基座里的一篇文档立墓碑（幂等）。
//
// # 为什么值里要存长度
//
// Docs() = baseDocs + memDocs - tombDocs，avgLen 的分子同理要减
// tombLen。不记长度就只能遍历 tombstones 求和，而 Docs()/Search
// 都在热路径上。
func (ix *Index) tomb(addr string) {
	d, done := ix.baseView()
	defer done()
	if d == nil {
		return
	}
	_, inBase := d.docIdx(addr)
	if !inBase {
		return
	}
	dl := int64(d.docLenOf(addr))
	if _, loaded := ix.tombstones.LoadOrStore(addr, dl); loaded {
		return // 已经立过，不能重复计数
	}
	ix.tombDocs.Add(1)
	ix.tombLen.Add(dl)
}

// New 创建一个空索引。
func New() *Index { return &Index{} }

// docLenOf 读某篇的词数；不存在返回 0。
func (ix *Index) docLenOf(addr string) int {
	if v, ok := ix.docLen.Load(addr); ok {
		n, _ := v.(int)
		return n
	}
	// mem 层没有：这篇可能只存在于只读基座里。
	d, done := ix.baseView()
	defer done()
	if d != nil {
		// 墓碑优先：这篇已从基座删除。不查这一步的话，删除之后
		// 它仍会以「有词、有时间」的样子被读到（见 tombstones 的说明）。
		if _, dead := ix.tombstones.Load(addr); dead {
			return 0
		}
		return d.docLenOf(addr)
	}
	return 0
}

func (ix *Index) docTimeOf(addr string) int64 {
	if v, ok := ix.docTime.Load(addr); ok {
		t, _ := v.(int64)
		return t
	}
	d, done := ix.baseView()
	defer done()
	if d != nil {
		// 墓碑优先：这篇已从基座删除。不查这一步的话，删除之后
		// 它仍会以「有词、有时间」的样子被读到（见 tombstones 的说明）。
		if _, dead := ix.tombstones.Load(addr); dead {
			return 0
		}
		return d.docTimeOf(addr)
	}
	return 0
}

func (ix *Index) docTokensOf(addr string) []Token {
	if v, ok := ix.docTokens.Load(addr); ok {
		t, _ := v.([]Token)
		return t
	}
	d, done := ix.baseView()
	defer done()
	if d != nil {
		// 墓碑优先：这篇已从基座删除。不查这一步的话，删除之后
		// 它仍会以「有词、有时间」的样子被读到（见 tombstones 的说明）。
		if _, dead := ix.tombstones.Load(addr); dead {
			return nil
		}
		return d.tokensOf(addr)
	}
	return nil
}

// postingsOfMerged 返回一个词的**合并倒排**：mem 层（新写入/覆盖）+ base 层（历史）。
//
// # 为什么不直接给 postingSlot
//
// 读侧要的是「这个词出现在哪些文档里」，而答案分布在两个地方：
// mem 层的 postingSlot（本次运行写进去的）和只读基座里的 mmap 段
// （快照那一刻的全量）。基座是只读映射，不可能、也不该把它读进
// 一个 postingSlot 里——那正是要消除的 859 MB。
//
// 所以合并发生在**读的时候**，而且是按需的：只有调用方真正查的
// 那个词才付合并的代价，没被查过的词一个字节都不搬。
//
// # 语义
//
// mem 层的条目优先：同一地址在两层都出现时，以 mem 为准（它可能是
// 改过内容的新版本，base 里那份是旧的）。墓碑地址一律不返回。
//
// 返回的切片是新建的（调用方可能持有它），但只在两层都非空时才分配。
func (ix *Index) postingsOfMerged(tok Token) []postingEntry {
	var memEntries []postingEntry
	if v, ok := ix.postings.Load(tok); ok {
		if ps, _ := v.(*postingSlot); ps != nil {
			memEntries = ps.load().entries
		}
	}
	d, done := ix.baseView()
	defer done()
	if d == nil {
		return memEntries
	}
	basePosts, ok := d.postsOf(tok)
	if !ok || len(basePosts) == 0 {
		return memEntries
	}
	out := make([]postingEntry, 0, len(memEntries)+len(basePosts))
	out = append(out, memEntries...)
	if len(memEntries) == 0 {
		for _, e := range basePosts {
			if _, dead := ix.tombstones.Load(e.Addr); dead {
				continue
			}
			out = append(out, e)
		}
		return out
	}
	seen := make(map[string]struct{}, len(memEntries))
	for _, e := range memEntries {
		seen[e.Addr] = struct{}{}
	}
	for _, e := range basePosts {
		if _, dup := seen[e.Addr]; dup {
			continue
		}
		if _, dead := ix.tombstones.Load(e.Addr); dead {
			continue
		}
		out = append(out, e)
	}
	return out
}

// slot 取（或建）一个词的写槽。
func (ix *Index) slot(tok Token) *postingSlot {
	if v, ok := ix.postings.Load(tok); ok {
		ps, _ := v.(*postingSlot)
		return ps
	}
	ps := newPostingSlot()
	v, loaded := ix.postings.LoadOrStore(tok, ps)
	if loaded {
		old, _ := v.(*postingSlot)
		return old
	}
	return ps
}

// RawView 是索引的一次性只读视图，用于落盘与全量导出。
//
// 它把内部的无锁结构一次性摊平成普通 map/slice —— 这些操作只在
// 重建或落盘时发生，此时天然没有并发写，所以摊平是安全的。
type RawView struct {
	Postings  map[Token]map[string]int
	DocLen    map[string]int
	DocSize   map[string]int
	DocTime   map[string]int64
	DocTokens map[string][]Token
	TotalDocs int
}

// View 摊平出一份只读视图。
func (ix *Index) View() *RawView {
	v := &RawView{
		Postings:  make(map[Token]map[string]int),
		DocLen:    make(map[string]int),
		DocSize:   make(map[string]int),
		DocTime:   make(map[string]int64),
		DocTokens: make(map[string][]Token),
		TotalDocs: int(ix.totalDocs.Load()),
	}
	ix.docLen.Range(func(k, val any) bool {
		n, _ := val.(int)
		v.DocLen[k.(string)] = n
		return true
	})
	ix.docSize.Range(func(k, val any) bool {
		n, _ := val.(int)
		v.DocSize[k.(string)] = n
		return true
	})
	ix.docTime.Range(func(k, val any) bool {
		t, _ := val.(int64)
		v.DocTime[k.(string)] = t
		return true
	})
	ix.docTokens.Range(func(k, val any) bool {
		t, _ := val.([]Token)
		v.DocTokens[k.(string)] = t
		return true
	})
	ix.postings.Range(func(k, val any) bool {
		ps, _ := val.(*postingSlot)
		if ps == nil {
			return true
		}
		list := ps.load()
		if len(list.entries) == 0 {
			return true
		}
		m := make(map[string]int, len(list.entries))
		for _, e := range list.entries {
			m[e.Addr] = e.TF
		}
		v.Postings[k.(Token)] = m
		return true
	})

	// 把只读基座的内容并进来。
	//
	// # 为什么这一步不能省
	//
	// View 是写快照的数据源。挂上基座之后，历史全量都在 base 里、
	// mem 层只有新写入的几百篇。如果 View 只返回 mem 层，下一次写出的
	// 快照就只有那几百篇——**整个历史在这一步被静默丢掉**。
	//
	// 它不会报错，也不会少文件：快照照样写成功，文档数从 140047
	// 变成几百。下次启动用它，记忆看起来「消失」了，而 Git 里
	// 内容一个字节都没少。这种一致性缺口必须在源头堵住。
	//
	// base 里的文档数远大于 mem（140047 vs 几百），所以这里必须
	// 走 base 自己的顺序遍历，不能只补「mem 里没有的」——那样仍然
	// 会漏掉 base 独有的全部历史。
	d, done := ix.baseView()
	defer done()
	if d != nil {
		// 先记下 mem 已经覆盖的地址：同一地址以 mem 为准（它可能是
		// 内容改过的新版本，base 里那份是旧的）。
		seen := make(map[string]struct{}, len(v.DocLen))
		for a := range v.DocLen {
			seen[a] = struct{}{}
		}
		for i := 0; i < d.docs(); i++ {
			a := d.rd.addr(i)
			if _, dup := seen[a]; dup {
				continue
			}
			if _, dead := ix.tombstones.Load(a); dead {
				continue
			}
			dl, ds, dt := d.rd.docLayout(i)
			v.DocLen[a] = dl
			v.DocSize[a] = ds
			v.DocTime[a] = dt
			v.DocTokens[a] = d.tokensOf(a)
		}
		// 倒排：base 里每个词的条目都要进 v.Postings，与 mem 的合并。
		for ti := 0; ti < d.terms(); ti++ {
			tok := Token(d.rd.term(ti))
			raw := d.rd.postings(ti)
			if len(raw) == 0 {
				continue
			}
			m, had := v.Postings[tok]
			if !had {
				m = make(map[string]int, len(raw)/8)
			}
			for k := 0; k+8 <= len(raw); k += 8 {
				ai := int(binary.LittleEndian.Uint32(raw[k:]))
				tf := int(binary.LittleEndian.Uint32(raw[k+4:]))
				addr := d.rd.addr(ai)
				if _, dup := seen[addr]; dup {
					continue // mem 层已覆盖这篇，以 mem 的 tf 为准
				}
				if _, dead := ix.tombstones.Load(addr); dead {
					continue // 已删除，写进快照就是让它复活
				}
				m[addr] = tf
			}
			if len(m) > 0 {
				v.Postings[tok] = m
			}
		}
	}
	return v
}

// Add 把一个块加入索引，时间戳默认为 0。
func (ix *Index) Add(addr string, text string) {
	ix.AddWithTime(addr, text, 0)
}

// AddWithTime 把一个块连同其修改时间加入索引。
//
// 已存在的地址会被**替换**（先撤旧再写新），否则旧词条会残留，
// 导致「内容改了但还能被旧词搜到」。
func (ix *Index) AddWithTime(addr string, text string, modTime int64) {
	ix.Remove(addr)

	tokens := Tokenize(text)
	if len(tokens) == 0 {
		ix.docTime.Store(addr, modTime)
		return
	}
	ix.docTime.Store(addr, modTime)
	ix.docLen.Store(addr, len(tokens))
	ix.docSize.Store(addr, len(text))
	ix.docTokens.Store(addr, tokens)
	ix.totalDocs.Add(1)
	ix.sumDocLen.Add(int64(len(tokens)))

	// 同一个词在本文里出现多次 → 词频累加。
	freq := make(map[Token]int, len(tokens))
	for _, tok := range tokens {
		freq[tok]++
	}
	for tok, tf := range freq {
		ix.slot(tok).add(addr, tf)
	}
}

// Remove 从索引里精确撤销一个块。
//
// 返回是否真的删掉了（不存在时返回 false，不报错——调用方通常在
// 「把旧树换掉」的循环里调它，重复删除是正常的）。
//
// # 两层归属：这是挂基座之后最容易算错的一处
//
// 一篇文档可能在 mem 层、在 base 层、或两层都在（改写过的）。三层
// 情况要扣的计数完全不同：
//
//	只在 mem   → 撤 mem 的倒排、扣 mem 的计数；不动 base
//	只在 base  → 立墓碑（藏起 base 那份）；**不动 mem 的计数**
//	两层都在   → 两边都做：立墓碑 + 撤 mem
//
// 早先这里无条件扣 totalDocs，对「只在 base」的文档就多扣了 1，
// 于是删掉一篇历史文档后文档数从 140047 变成 140045——
// 而实际只少了一篇。（测试 TestOverwriteInMemWinsOverBase 钉住这条。）
func (ix *Index) Remove(addr string) bool {
	// mem 层是否有这篇：docTime 对每篇都写（含空正文），是可靠标记。
	_, memHas := ix.docTime.Load(addr)
	var memToks []Token
	if v, ok := ix.docTokens.Load(addr); ok {
		memToks, _ = v.([]Token)
	}
	// memCounted 区分「正常文档」与「空正文文档」。
	//
	// AddWithTime 对空正文只写 docTime 就返回，**不加** totalDocs /
	// sumDocLen。所以删除时也不能扣——否则空文档会把文档数拖到负数，
	// 而它从来没被计入过。（测试 TestRemoveBatchEquivalence 用一篇
	// Text:"" 的边界文档钉住这条，它就是为这个场景留的。）
	_, memCounted := ix.docLen.Load(addr)
	_, baseHas := ix.baseDocsHas(addr)
	if !memHas && !baseHas {
		return false
	}

	// ① 基座里那份：立墓碑藏起来（幂等）。基座是只读映射，删不掉，
	//    不留墓碑的话下次合并查询它会「复活」，症状是「删了还能搜到」。
	if baseHas {
		ix.tomb(addr)
	}

	// ② mem 层那份：撤倒排 + 扣计数。只在 mem 真的有时才动。
	if memHas {
		if memToks != nil {
			// 词频去重后逐个撤：同一个词撤一次即可（posting 带 tf）。
			seen := make(map[Token]struct{}, len(memToks))
			for _, tok := range memToks {
				if _, dup := seen[tok]; dup {
					continue
				}
				seen[tok] = struct{}{}
				if empty := ix.slot(tok).remove(addr); empty {
					// 词表里清掉空槽，避免 postings 无限膨胀。
					if v, ok := ix.postings.Load(tok); ok {
						ps, _ := v.(*postingSlot)
						if ps != nil && len(ps.load().entries) == 0 {
							ix.postings.CompareAndDelete(tok, ps)
						}
					}
				}
			}
		}
		// 扣的是 **mem 层的** docLen，不是 docLenOf 的合并结果——
		// 后者可能回落到 base，扣错量级。
		if memCounted {
			if v, ok := ix.docLen.Load(addr); ok {
				if n, _ := v.(int); n > 0 {
					ix.sumDocLen.Add(-int64(n))
				}
			}
			ix.totalDocs.Add(-1)
		}
		ix.docTokens.Delete(addr)
		ix.docLen.Delete(addr)
		ix.docSize.Delete(addr)
		ix.docTime.Delete(addr)
	}
	return true
}

// RemoveBatch 批量撤销一批文档，语义与逐条 Remove 完全一致。
//
// # 为什么必须有它
//
// 逐条 Remove 是 O(N²)：entries 是不可变切片，每撇一个 (doc, token)
// 对都要整份复制一遍。而「重建一条分支的索引」意味着先把整条分支的
// 两万篇全撤掉——它们共同命中同一批常见词，于是每次复制都是一万
// 多条记录。实测 20,448 篇逐条 Remove 要 4m33s，而分词只要 1~2 秒。
//
// 这里把「要撤的 addr」按词聚合，每个词只复制一次。
func (ix *Index) RemoveBatch(addrs []string) {
	if len(addrs) == 0 {
		return
	}

	// ① 逐条分类：mem 层的撤倒排、base 层的立墓碑。
	//
	// 早先这里对每个 addr 无条件扣 mem 的计数，而挂上基座之后
	// 「换掉一整条分支」撤掉的两万篇里绝大多数只在 base 里。
	// 无条件扣的后果是文档数变成负数级别地错，而搜出来的东西
	// 看起来还正常——只有 status 上的数字对不上。
	byToken := make(map[Token]map[string]bool, 4096)
	docs := 0
	var sumLen int64
	for _, addr := range addrs {
		_, memHas := ix.docTime.Load(addr)
		_, baseHas := ix.baseDocsHas(addr)
		if baseHas {
			ix.tomb(addr)
		}
		if !memHas {
			continue // 只在 base 里：墓碑立完就没有别的要做
		}
		// 空正文文档只记了 docTime、不计入 totalDocs/sumDocLen，
		// 所以撤它的时候也不能扣（与 Remove 同一套语义）。
		_, memCounted := ix.docLen.Load(addr)
		tokens := ix.docTokensOf(addr)
		if tokens != nil {
			// 同一个词在同一篇里出现多次，撤一次就够（posting 里带 tf）。
			seen := make(map[Token]struct{}, len(tokens))
			for _, tok := range tokens {
				if _, dup := seen[tok]; dup {
					continue
				}
				seen[tok] = struct{}{}
				set := byToken[tok]
				if set == nil {
					set = make(map[string]bool, 1)
					byToken[tok] = set
				}
				set[addr] = true
			}
		}
		if memCounted {
			if v, ok := ix.docLen.Load(addr); ok {
				if n, _ := v.(int); n > 0 {
					sumLen += int64(n)
				}
			}
			docs++
		}
		ix.docTokens.Delete(addr)
		ix.docLen.Delete(addr)
		ix.docSize.Delete(addr)
		ix.docTime.Delete(addr)
	}
	if docs > 0 {
		ix.totalDocs.Add(-int64(docs))
	}
	if sumLen > 0 {
		ix.sumDocLen.Add(-sumLen)
	}

	// ② 每个词只复制、只写回一次。
	for tok, gone := range byToken {
		if empty := ix.slot(tok).removeMany(gone); empty {
			if v, ok := ix.postings.Load(tok); ok {
				ps, _ := v.(*postingSlot)
				if ps != nil && len(ps.load().entries) == 0 {
					ix.postings.CompareAndDelete(tok, ps)
				}
			}
		}
	}
}

// Hit 是一条检索结果。
type Hit struct {
	Addr  string
	Score float64
	// Matched 是命中的词，按贡献降序，用于解释「为什么它被选中」。
	Matched []Token
	// Coverage 是这条命中覆盖了查询的多少比例（0~1，按唯一词计）。
	//
	// 它必须露出来，因为「分数低」本身不足以判断该不该信：BM25 的绝对
	// 分数随语料规模、词频分布、文档长度一起漂，换一个库就是另一个量纲。
	// 而覆盖率是有界的比例——库里根本没有这个概念时，最相关的那条也只能
	// 覆盖查询里的虚词碎片，覆盖率自然低。
	Coverage float64
	// MatchedN / QueryN 是覆盖率的分子分母，供调用方解释「为什么它不算」。
	MatchedN int
	QueryN   int
	// KeyTerm 是查询里**最能分辨**的那个真词（语料里 df 最小的那个）。
	//
	// 为什么需要它：「覆盖率达标」与「答上了」不是一回事。查询「目录结构
	// 日期优先」在库里根本没有后者时，命中仍然能靠 目录/结构 这两个到处
	// 都有的词把覆盖率抬到 0.8——于是返回三条看起来像答案的记录。
	//
	// 判据用 df，不新增阈值：最稀的词由语料自己定。命中里没有它，
	// 就说明这些命中只是被常见词拉进来的。
	KeyTerm string
	// KeyMatched 表示这条命中里到底有没有 KeyTerm。
	KeyMatched bool
}

// Search 返回与 query 最相关的块。
//
// 打分用 BM25 的骨架，但做了两处针对记忆场景的调整：
//
//  1. IDF 有下限。在几十个块的小语料里，一个词若出现在所有块中，
//     IDF 会趋近 0；若只出现在一个块中，IDF 会很大。后者会让某个块
//     靠一个罕见词霸占全部结果。用 idfFloor 压住上限。
//  2. 词频饱和。同一个词出现十次不该比出现两次强五倍——记忆条目本来
//     就短，重复通常是措辞而非主题。
//
// WeightFunc 返回一个地址的被读频次。nil 表示不加权。
// FilterFunc 判断某个地址是否参与检索。空表示不限制。
type FilterFunc func(addr string) bool

type WeightFunc func(addr string) int

func (ix *Index) Search(query string, limit int, idfFloor float64) []Hit {
	return ix.SearchWeighted(query, limit, idfFloor, nil)
}

// SearchWeighted 是未过滤检索的便捷包装。
func (ix *Index) SearchWeighted(query string, limit int, idfFloor float64, wf WeightFunc) []Hit {
	return ix.SearchWeightedFiltered(query, limit, idfFloor, wf, nil)
}

// SearchWeightedFiltered 按照 filter 预筛选候选集合，再做 BM25 打分与排序。
//
// 为什么必须在打分前过滤，而不是打完分之后再抛弃：
// 当索引包含多个分支时，如果不加过滤，全局 top-N
// 很容易全被其他分支的同名词占满——随后的权限过滤把它们全部拦下，
// 最终返回「无命中」。
//
// 过滤是安全边界，也是检索相关性的边界：在这张凭证的可见范围里算出来的
// top-N，才是它该看见的最佳答案。
// SearchWeightedFiltered 按权重和外部过滤器打分。
func (ix *Index) SearchWeightedFiltered(query string, limit int, idfFloor float64, wf WeightFunc, filter FilterFunc) []Hit {
	return ix.SearchCovered(query, limit, idfFloor, 0, wf, filter)
}

// RealWordFunc 判断一个查询词是不是「真词」——可以当覆盖率分母的。
//
// # 为什么需要它
//
// 覆盖率的分母是查询切出的唯一词数，而中文二元切分会在词边界上
// 产生碎片：`为什么备份要证明没丢数据` 切成
//
//	为什 什么 么备 备份 份要 要证 证明 明没 没丢 丢数 数据
//
// 其中 为什/份要/要证/明没/没丢/丢数 是跨词边界的产物，**没有任何
// 文档能匹配它们**。它们却都进了分母（11 个），而真正可命中的只有
// 备份/证明/数据（3 个）——覆盖率的上限就是 3/11 = 0.27，
// 永远低于 0.5 的门槛。
//
// 实测（2026-12-07，weft 库）：`recall 为什么备份要证明没丢数据`
// 三条命中全部被标 `[weak match - address only: 5 of 11 query words]`，
// 正文一条都不给。而这条查询的意思很清楚，库里也有对应内容——
// 不是查询的问题，是分母把不可命中的碎片算进了「应该命中多少」。
//
// 传 nil 表示不区分（退回旧行为：分母是全部唯一词）。
type RealWordFunc func(Token) bool

// SearchCovered 增加了最小查询词覆盖率（minCoverage）。
//
// 为什么需要它：中日韩文字按二元组（bigram）分词，任何较长的中文查询
// 几乎都能撞上一两个常见词（例如「量子计算机退相干」里的「计算」「算机」）。
// BM25 会给这些偶然重合打出大于 0 的分数，导致与事实完全无关的查询
// 在每层都「命中」——这不仅向模型输出无关正文，还让 '||' 回落链彻底
// 失效（因为第一层总是「命中」，后面两层永远不会被执行）。
//
// 覆盖率 = 命中的不同查询词数 / 查询里去重后的总词数。
// 阈值 0.5 意味着至少一半的查询词必须出现在文档里才算命中；
// 0 表示关掉覆盖率检查，保持纯 BM25 行为。
func (ix *Index) SearchCovered(query string, limit int, idfFloor, minCoverage float64, wf WeightFunc, filter FilterFunc) []Hit {
	return ix.SearchCoveredReal(query, limit, idfFloor, minCoverage, wf, filter, nil)
}

// SearchCoveredReal 与 SearchCovered 相同，但把覆盖率的分母限制在
// real 认作真词的查询词上。real 为 nil 时行为完全等同于 SearchCovered。
func (ix *Index) SearchCoveredReal(query string, limit int, idfFloor, minCoverage float64, wf WeightFunc, filter FilterFunc, real RealWordFunc) []Hit {
	qtokens := Tokenize(query)
	// total 必须是「两层的总文档数」。
	//
	// 只用 mem 层的 totalDocs 会让 IDF 全错：挂基座后 mem 层只有几百篇
	// （本次新写的），而 base 里有 14 万篇。IDF 公式里的 N 若用几百，
	// 每个词的「稀有度」都会被算成一个荒谬的小值，排序整个失真——
	// 而且不报错，只是「搜出来的东西越来越不对」。
	total := ix.totalDocs.Load()
	baseLen := int64(0)
	d, done := ix.baseView()
	defer done()
	if d != nil {
		// N 要减墓碑：从基座删掉的文档不能还占着文档总数，
		// 否则 IDF 里的 N 比真实语料大，每个词都显得比实际更稀有。
		total += ix.baseDocs.Load() - ix.tombDocs.Load()
		// 基座的总词数从文档标量表直接累加（140047 次 mmap 内读，约 3 ms）。
		// 不算它的话 avgLen 只有真实值的零头，BM25 的长度归一化整个偏掉。
		// 墓碑那份也要扣掉。
		baseLen = d.sumDocLen() - ix.tombLen.Load()
	}
	if len(qtokens) == 0 || total == 0 {
		return nil
	}

	// 去重，但保留查询里重复词的权重意义有限，这里按集合处理。
	seen := make(map[Token]bool, len(qtokens))
	uniq := make([]Token, 0, len(qtokens))
	for _, t := range qtokens {
		if !seen[t] {
			seen[t] = true
			uniq = append(uniq, t)
		}
	}

	// b 有意取小值。BM25 默认 b=0.75 会重罚长文档，但在记忆场景里
	// 「更长」通常意味着「包含更多说明」，尤其订正页总是比被订正的旧页长。
	// 用 b=0.3 保留一点长度影响，但不让它压过内容相关度。
	const (
		k1 = 1.2
		b  = 0.3
	)

	// avgLen 用缓存的 sumDocLen 直接算，不必遍历全部文档——
	// 那曾经是每次检索都要扫两万次 map 的开销。
	avgLen := 1.0
	if total > 0 {
		avgLen = float64(ix.sumDocLen.Load()+baseLen) / float64(total)
	}
	if avgLen == 0 {
		avgLen = 1
	}

	// 整个搜索期间借用基座一次，循环里不再逐条进出。
	//
	// 借用的语义见 diskindex.go 的 baseView：它保证映射在借用期内
	// 不被 unmap。这里把粒度从「每条倒排一项」放大到「整次查询」，
	// 是安全的——换基座会等它归还（最多等 30 秒）。
	baseHot := newHotView(ix)
	defer baseHot.release()

	scores := make(map[string]float64)
	matched := make(map[string][]Token)

	// keyTok 跟踪查询里最有分辨力的真词（df 最小）。从查得的 postings
	// 里定，不从「猜的常见度」里定。
	keyTok := Token("")
	keyDF := 0

	for _, tok := range uniq {
		// 走两层合并视图，不是只读 mem 层。
		//
		// # 这里换成 postingsOfMerged 的原因
		//
		// 挂上基座之后，14 万篇历史文档的倒排全在 base 里，mem 层只有
		// 本次运行新写的几百篇。直接读 ix.postings 会让检索**只看到
		// 新写入的内容**——历史记忆一篇都搜不到，而 read 读得到
		// （它走 Git）。这种「一半内容可读不可搜」是最贵的故障，
		// 因为调用方会以为自己记错了。
		entries := ix.postingsOfMerged(tok)
		if len(entries) == 0 {
			continue
		}
		df := len(entries)
		// 只让真词参加关键判定：碎片（跨词边界切出来的片）df 天然极小，
		// 拿它当关键会把全部命中都判成「没答上」。
		if real == nil || real(tok) {
			if keyTok == "" || df < keyDF {
				keyTok, keyDF = tok, df
			}
		}
		idf := math.Log(1 + (float64(total)-float64(df)+0.5)/(float64(df)+0.5))
		if idfFloor > 0 && idf > idfFloor {
			idf = idfFloor
		}

		for _, e := range entries {
			// 这里**不**调 filter。原因见函数末尾的"权限过滤放在最后"。
			//
			// 走 baseHot 而不是 docLenOf：后者每次都要 baseView()
			// （一对原子加减）+ 一次墓碑查。对一个 df=18268 的词，
			// 那就是 18268 次进出借用；实测整个查询 16.7 秒里有
			// 绝大部分耗在这条路径上（2026-12-09，修完 DocFreq 之后）。
			// 这里把借用提到循环外，一次借完整轮。
			dl := float64(baseHot.docLen(e.Addr))
			if dl == 0 {
				dl = 1
			}
			tf := float64(e.TF)
			num := tf * (k1 + 1)
			den := tf + k1*(1-b+b*dl/avgLen)
			scores[e.Addr] += idf * num / den
			matched[e.Addr] = append(matched[e.Addr], tok)
		}
	}

	// 找最大时间戳，作为基准
	maxTime := int64(0)
	docTimes := make(map[string]int64, len(scores))
	for addr := range scores {
		t := baseHot.docTime(addr)
		docTimes[addr] = t
		if t > maxTime {
			maxTime = t
		}
	}

	hits := make([]Hit, 0, len(scores))
	// real 是纯函数（同一个词永远同一答案），但下面要对**每个候选文档
	// 的每个匹配词**问一次。实测（2026-12-09）：一个 df=18268 的词，
	// 每次 IsRealWord 约 500 微秒（它要 DocFreq + PostingsOf + 抽样
	// 读文档词序列），18268 × 若干词 = 上万次调用，一次查询直接
	// 1.15 秒打底、服务端实测到十几秒甚至几分钟。
	//
	// 所以在这里 memo 一层。缓存范围是**单次查询**，随函数返回就消失，
	// 与「索引常驻内存缓存」是两件事——用户否决的是后者。
	realMemo := make(map[Token]bool, len(uniq))
	isReal := func(t Token) bool {
		if v, ok := realMemo[t]; ok {
			return v
		}
		v := real(t)
		realMemo[t] = v
		return v
	}
	if real == nil {
		isReal = nil
	}

	// 分母只数真词（见 RealWordFunc）。全被过滤掉时退回全部唯一词——
	// 分母为 0 会让每个候选的覆盖率都变成 NaN/0，反而把全部命中标成 weak。
	totalQueryTerms := float64(len(uniq))
	if isReal != nil {
		n := 0
		for _, t := range uniq {
			if isReal(t) {
				n++
			}
		}
		if n > 0 {
			totalQueryTerms = float64(n)
		}
	}
	covOf := make(map[string]float64, len(scores))
	matchedN := make(map[string]int, len(scores))
	keyMatched := make(map[string]bool, len(scores))
	for addr, mTokens := range matched {
		for _, t := range mTokens {
			if keyTok != "" && t == keyTok {
				keyMatched[addr] = true
				break
			}
		}
	}
	for addr, s := range scores {
		// 覆盖率不达标**不丢**，只降权。
		//
		// 早先这里是 continue：覆盖率低于门槛的候选直接不进结果。
		// 但覆盖率的分母是查询切出的全部唯一词，而中文二元切分会
		// 在词边界上产生碎片——查询「海马体 和我的记忆体比咋样」
		// 得到 10 个词，其中 和我 / 我的 / 的记 / 体比 是碎片，
		// 几乎没有任何文档能匹配。于是分母虚高，真正的答案（含
		// 海马 / 马体 / 记忆）覆盖率只有 0.40，被 0.5 的门槛当场杀掉。
		//
		// 实测（2026-11-27，3060，Issue #13）：
		//   11-15 那条正确记录 coverage 0.40 → 被丢
		//   当天回声 thought   coverage 0.40 → 也被丢
		// 两边一起被丢，而结果是「只剩几条刚好达标的回声」——
		// 门槛没有挡住噪声，它挡住了不如它幸运的那一条。
		//
		// 改成线性折减：恰好达标 1.0，覆盖率降到 0 时 0.5。
		// 为什么不能完全不抑：多词查询里“只命中一个超高频词”的
		// 长文仍会靠 tf 冲上来；保留一个下限折减就是那道护栏。
		covPenalty := 1.0
		if minCoverage > 0 && totalQueryTerms > 0 {
			mTokens := matched[addr]
			seenM := make(map[Token]bool, len(mTokens))
			for _, t := range mTokens {
				// 分子必须和分母口径一致，否则覆盖率会大于 1，
				// 折减系数变成负数、分数被反号。
				if isReal != nil && !isReal(t) {
					continue
				}
				seenM[t] = true
			}
			coverage := float64(len(seenM)) / totalQueryTerms
			if coverage < minCoverage {
				covPenalty = 0.5 + 0.5*(coverage/minCoverage)
			}
			covOf[addr] = coverage
			matchedN[addr] = len(seenM)
		}

		// 时间增益：距离最新条目越近，给 1.0 ~ 1.25x 的乘数
		boost := 1.0
		if maxTime > 0 && docTimes[addr] > 0 {
			ageSec := float64(maxTime - docTimes[addr])
			if ageSec >= 0 {
				// 30 天半衰到 1.1x，当天 1.25x
				boost = 1.0 + 0.60/(1.0+ageSec/(30*86400))
			}
		}
		freqBoost := 1.0
		if wf != nil {
			// 对数增长：1 次 1.10x，5 次 1.27x，10 次 1.36x，30 次 1.51x。
			// 上限 1.6x：绝不能盖过 BM25 本身的判定，重读多只在相关度相近时决胜。
			c := wf(addr)
			if c > 0 {
				freqBoost = 1.0 + 0.15*math.Log1p(float64(c))
				if freqBoost > 1.6 {
					freqBoost = 1.6
				}
			}
		}
		hits = append(hits, Hit{
			Addr:     addr,
			Score:    s * boost * freqBoost * covPenalty,
			Matched:  matched[addr],
			Coverage: covOf[addr],
			MatchedN: matchedN[addr],
			// QueryN 是覆盖率的**分母**，必须与计算时用的那个一致，
			// 否则渲染出的「3 of 11」和 coverage 对不上，读的人会
			// 以为分母是 11、覆盖率却按 3 算——两句话互相矛盾。
			QueryN:     int(totalQueryTerms),
			KeyTerm:    string(keyTok),
			KeyMatched: keyMatched[addr],
		})
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}
		return hits[i].Addr < hits[j].Addr // 稳定排序，结果可复现
	})

	// 权限过滤放在**排序之后**，按分数从高到低走，凑够 limit 就停。
	//
	// 这里曾经把 filter 放在最内层的 posting 循环里，代价是：查询的每个词
	// 在索引里出现的**每一条 posting** 都要跑一次完整的权限链
	// （SplitID → branchVisible → roleAllowsPath → allowed → 挂载表 → ACL）。
	// 常见词在 6.4 万块的库里有几万条 posting，于是实测：
	//
	//	recall 的        → 9.5~11.2s   （root 凭证同一句 31ms）
	//	recall 记忆      → 2.2~9.2s
	//	recall <生僻词>  → 2.5~3.4s   （只命中 1 篇，仍要 3 秒）
	//
	// 最后一条是决定性证据：命中数只有 1，耗时却和热门词同量级——说明
	// 成本在"扫了多少 posting"，不在"返回多少结果"。
	//
	// 为什么可以移到后面：BM25 对每篇文档的打分只依赖它自己的 tf 和
	// 全局 avgLen，与别的文档是否被过滤无关；覆盖率、时间增益、频次增益
	// 同样是逐文档可算的。所以"先全量算分再按序过滤"与"边算边过滤"
	// 得到的是同一个集合、同一个顺序。
	//
	// 为什么不会让别人的内容占名额：过滤仍然是**按分数顺序**做的，
	// 遇到无权访问的就跳过继续往下取，直到凑够 limit。被跳过的那些
	// 不会挤掉任何有权的文档——这正是原来那条注释担心的情形。
	if filter != nil {
		kept := hits[:0]
		for _, h := range hits {
			if !filter(h.Addr) {
				continue
			}
			kept = append(kept, h)
			if limit > 0 && len(kept) >= limit {
				break
			}
		}
		hits = kept
	}
	if limit > 0 && len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}

// Docs 返回索引里的块数。
func (ix *Index) Docs() int {
	// base（历史全量）+ mem（本次新写入）- 墓碑（从 base 删掉的）。
	//
	// 三项缺一不可：
	//   不加 base     → 挂上基座后文档数从 140047 掉到几百
	//   不减墓碑      → 删掉的文档仍然计数（而它已经搜不到了，
	//                   于是「文档数」与「可搜索集合」静默不一致）
	//   直接加 base   → 改写过的文档被算两次
	//
	// 改写为什么不会重复计数：AddWithTime 先调 Remove，后者对基座里
	// 存在的地址立墓碑（base 侧 -1），再往 mem 层写入（mem 侧 +1）。
	n := int(ix.totalDocs.Load())
	if ix.base.Load() != nil {
		n += int(ix.baseDocs.Load()) - int(ix.tombDocs.Load())
	}
	if n < 0 {
		return 0
	}
	return n
}

// TombDiag 报出墓碑计数与三层账（诊断用）。
func (ix *Index) TombDiag() (tombDocs, totalDocs, baseDocs, docs int) {
	if ix == nil {
		return 0, 0, 0, 0
	}
	return int(ix.tombDocs.Load()), int(ix.totalDocs.Load()), int(ix.baseDocs.Load()), ix.Docs()
}

// MemDocs 返回 mem 层（本次运行新写入/改写的文档）的篇数。
//
// 为什么要有这个便宜的接口：MemReport 为了报准字节数会遍历
// docTokens（实测 3700 万个 token）和整张倒排表，调用一次几十毫秒
// 到几百毫秒。而「mem 层是不是该合并了」这个问题只关心篇数——
// totalDocs 本来就是这个计数，读一个原子量即可。
//
// 用途见 internal/server/maintain.go：mem 层堆到阈值就立刻合并，
// 不等那个十分钟的周期。
func (ix *Index) MemDocs() int {
	if ix == nil {
		return 0
	}
	return int(ix.totalDocs.Load())
}

// MemReport 把索引的真实字节占用拆开报出来。
//
// 为什么逐项遍历而不是估算：估算要把「sync.Map 条目开销」「切片扩容
// 余量」「string header」都猜一遍，而 2026-12-08 那次就是这样估出
// 3.4 GB、实测 14.18 GB——差四倍，猜错了也看不出错在哪。
// 这里直接数条目数与元素数，乘上各自的确切宽度，不乘模糊系数。
//
// 代价是 O(词数 + 文档数)，只在 status 里调用，不在热路径上。
type MemReport struct {
	Docs      int   `json:"docs"`
	Terms     int   `json:"terms"`
	DocTokens int64 `json:"doc_tokens"` // token 槽位总数
	TokenCap  int64 `json:"token_cap"`  // 切片容量总和（决定真实分配）
	Postings  int64 `json:"postings"`   // 倒排条目总数
	Bytes     int64 `json:"bytes"`      // 合计估算
}

func (ix *Index) MemReport() MemReport {
	var r MemReport
	if ix == nil {
		return r
	}
	r.Docs = int(ix.totalDocs.Load())

	// 64 位下：string header 16B，interface 16B，sync.Map 每个条目
	// 摊到 entry(16) + 桶位。取 48B 当「一条 key→value」的总开销。
	const mapEntry = 48
	const sliceHeader = 24

	ix.docTokens.Range(func(_, v any) bool {
		toks, _ := v.([]Token)
		r.DocTokens += int64(len(toks))
		r.TokenCap += int64(cap(toks))
		return true
	})
	// 切片本体：容量 × 16B（string header） + 每篇 24B 切片头
	r.Bytes += r.TokenCap*16 + int64(r.Docs)*sliceHeader

	ix.postings.Range(func(k, v any) bool {
		r.Terms++
		ps, _ := v.(*postingSlot)
		if ps == nil {
			return true
		}
		list := ps.load()
		r.Postings += int64(len(list.entries))
		return true
	})
	// 倒排：每条 24B（Addr string 16 + TF int 8），词表本身与 sync.Map 开销
	r.Bytes += r.Postings*24 + int64(r.Terms)*mapEntry

	// docLen / docSize / docTime：三张每文档一条的 sync.Map
	r.Bytes += int64(r.Docs) * mapEntry * 3
	return r
}

// Terms 返回索引里的词数。
func (ix *Index) Terms() int {
	n := 0
	ix.postings.Range(func(_, _ any) bool {
		n++
		return true
	})
	d, done := ix.baseView()
	defer done()
	if d != nil {
		// mem 与 base 的词会重叠：词表是「出现过」的集合，不是相加。
		// 这里用 mem 里已有的词去重，代价是 O(mem 词数)——而 mem 层
		// 只装新写入的部分，正常情况下是几十到几百个词。
		dup := 0
		ix.postings.Range(func(k, _ any) bool {
			if _, ok := d.rd.termIndex(string(k.(Token))); ok {
				dup++
			}
			return true
		})
		n += d.terms() - dup
	}
	return n
}

// DocTime 查出一个块的逻辑时间（Unix 秒）。未知返回 0。
//
// 供 log 排序与时效衰减复用：避免 log 每次执行都把全库切片
// 从 git 裸库里解包重读一次 frontmatter。
func (ix *Index) DocTime(addr string) int64 {
	if ix == nil {
		return 0
	}
	return ix.docTimeOf(addr)
}

// Tokenize 把文本切成索引词。
//
// 规则：
//   - 连续的中日韩文字按二元组切分
//   - 连续的字母数字按整词切分并小写
//   - 其他字符（标点、空白、符号）作为分隔
//
// 单字中文不单独成词：单字在中文里太泛，检索价值低于噪音成本。
func Tokenize(text string) []Token {
	var out []Token
	var han []rune
	var word []rune

	flushHan := func() {
		if len(han) >= 2 {
			for i := 0; i+1 < len(han); i++ {
				out = append(out, Token(string(han[i:i+2])))
			}
		} else if len(han) == 1 {
			out = append(out, Token(string(han)))
		}
		han = han[:0]
	}
	flushWord := func() {
		if len(word) > 0 {
			out = append(out, Token(strings.ToLower(string(word))))
			word = word[:0]
		}
	}

	for _, r := range text {
		switch {
		case unicode.Is(unicode.Han, r):
			flushWord()
			han = append(han, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushHan()
			word = append(word, r)
		default:
			flushHan()
			flushWord()
		}
	}
	flushHan()
	flushWord()
	return out
}

// BatchDoc 是一条待批量索引的文档。
type BatchDoc struct {
	Addr    string
	Text    string
	ModTime int64
}

// AddBatch 并行分词、分段写索引。
//
// # 为什么需要它
//
// AddWithTime 是纯串行的：分词是 CPU 密集（Unicode 查表、中文二元切分、
// 词频统计），而主循环一次只喂一篇。实测冷建 5,000 篇耗时 6.1 秒，
// 其中 3.5 秒（57%）都在这条串行路径上——多核机器上只跑满一个核。
//
// # 为什么可以安全并行
//
// postingSlot 本来就是按词分段的（每词一槽令牌 + 原子发布不可变切片），
// 设计目的就是让「写罕见词」不必等「写常见词」。于是分词可以在 N 个
// goroutine 里同时进行，只在最后按词写入时短暂串行——而不同词之间
// 互不阻塞，所以总吞吐随核数上升。
//
// # 冷建为什么能省掉 Remove
//
// AddWithTime 每篇都先 Remove(addr) 再写，是为了「内容改了但旧词还能
// 搜到」这个正确性要求。冷建时索引是全新的，Remove 必然空转
// （查 docTokens、查 docTime 全部 miss）。批量路径直接跳过它。
func (ix *Index) AddBatch(docs []BatchDoc, workers int) {
	if len(docs) == 0 {
		return
	}
	if workers <= 0 {
		workers = 1
	}
	if workers > len(docs) {
		workers = len(docs)
	}

	type tokenized struct {
		idx     int
		tokens  []Token
		size    int
		skipped bool
	}
	out := make([]tokenized, len(docs))

	work := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				toks := Tokenize(docs[i].Text)
				out[i] = tokenized{idx: i, tokens: toks, size: len(docs[i].Text), skipped: len(toks) == 0}
			}
		}()
	}
	for i := range docs {
		work <- i
	}
	close(work)
	wg.Wait()

	// 写入阶段：
	//
	// 如果索引不是空的（增量更新），先撤旧条目，防止「内容改了但旧词仍能搜到」
	// （见 TestAddBatchOverwriteSameAddr 钉住的行为）。
	// 冷建时 totalDocs==0，这一步直接跳过，零开销。
	//
	// 走 RemoveBatch 而不是逐条 Remove：批量版按词聚合，每个词只复制
	// 一次倒排表。逐条版在「整条分支重建」这个场景下是 O(N²)——
	// 20,448 篇实测 4m33s。
	if ix.Docs() > 0 {
		addrs := make([]string, len(docs))
		for i := range docs {
			addrs[i] = docs[i].Addr
		}
		ix.RemoveBatch(addrs)
	}
	for i := range out {
		d := docs[i]
		ix.docTime.Store(d.Addr, d.ModTime)
		if out[i].skipped {
			continue
		}
		ix.docLen.Store(d.Addr, len(out[i].tokens))
		ix.docSize.Store(d.Addr, out[i].size)
		ix.docTokens.Store(d.Addr, out[i].tokens)
		ix.totalDocs.Add(1)
		ix.sumDocLen.Add(int64(len(out[i].tokens)))
	}

	// 按词聚合，每词只写一次（addMany）。
	//
	// 逐条 add 是 O(N²)：entries 是不可变切片，每次都要整份复制。
	// 5,000 篇共享同一批常见词时，一个中文二元组的倒排累计复制上千万条
	// 记录——实测这一步 7.04 秒，而分词只有 20 毫秒。
	byToken := make(map[Token][]postingEntry, 4096)
	for i := range out {
		if out[i].skipped {
			continue
		}
		addr := docs[i].Addr
		freq := make(map[Token]int, len(out[i].tokens))
		for _, tok := range out[i].tokens {
			freq[tok]++
		}
		for tok, tf := range freq {
			byToken[tok] = append(byToken[tok], postingEntry{Addr: addr, TF: tf})
		}
	}
	for tok, pairs := range byToken {
		ix.slot(tok).addMany(pairs)
	}
}

// baseDocsHas 报告基座里是否有这篇文档。
//
// 单独抽出来是因为它出现的次数不少，而每个调用点都要写一遍
// nil 判断 + 两次接口跳转，容易漏判 nil。
func (ix *Index) baseDocsHas(addr string) (int64, bool) {
	d, done := ix.baseView()
	defer done()
	if d == nil {
		return 0, false
	}
	_, ok := d.docIdx(addr)
	if !ok {
		return 0, false
	}
	return int64(d.docLenOf(addr)), true
}
