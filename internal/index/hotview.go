package index

// hotView 是一次查询内对基座的「一次性借用」。
//
// # 为什么需要它
//
// 基座是真值来源，但每次读它的单篇属性（词数、时间）都要：
//
//	baseView()            → 一对全局原子加减（16 个预热 worker 抢同一行）
//	tombstones.Load()     → 一次 sync.Map 查
//	d.docIdx(addr)        → 一次 140k 条 map 查
//
// 单次几百纳秒看起来无所谓，但搜索是**按倒排条目逐条**读的：
// df=18268 的词就是 18268 次。实测（2026-12-09）一次单词查询光
// 这一项就花掉十几秒，而排序本身只需要几十毫秒。
//
// 这里把借用的粒度从「一条」放大到「一次查询」：进循环前借一次，
// 循环里全部走本地字段，出循环归还。语义完全不变——借用期内映射
// 仍然不会被 unmap（换基座会等它，见 diskIndex.swapBase）。
//
// # 为什么不缓存到 map 里
//
// 用户明确否决过「内存缓存」：正文与索引一律走文件。这个类型没有
// 缓存任何东西，它只是把「借还」这个动作做粗一点——数据仍然每次
// 从 mmap 读。
type hotView struct {
	ix   *Index
	d    *diskIndex
	done func()
}

func newHotView(ix *Index) *hotView {
	d, done := ix.baseView()
	return &hotView{ix: ix, d: d, done: done}
}

func (h *hotView) release() {
	if h.done != nil {
		h.done()
		h.done = nil
	}
}

// docLen 返回一篇文档的词数；mem 层优先，墓碑优先于一切。
func (h *hotView) docLen(addr string) int {
	if v, ok := h.ix.docLen.Load(addr); ok {
		n, _ := v.(int)
		return n
	}
	if h.d == nil {
		return 0
	}
	if _, dead := h.ix.tombstones.Load(addr); dead {
		return 0
	}
	return h.d.docLenOf(addr)
}

// docTime 返回一篇文档的时间；mem 层优先，墓碑优先于一切。
func (h *hotView) docTime(addr string) int64 {
	if v, ok := h.ix.docTime.Load(addr); ok {
		t, _ := v.(int64)
		return t
	}
	if h.d == nil {
		return 0
	}
	if _, dead := h.ix.tombstones.Load(addr); dead {
		return 0
	}
	return h.d.docTimeOf(addr)
}
