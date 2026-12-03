// Package wordgraph 维护「词关联图」：给一个词，吐出跟它相关的词。
//
// # 它补的是 recall 不回答的那半句
//
// recall 回答「哪些记忆提到了 X」。它不回答「X 还跟什么有关」。
// 一个概念进来，跟它常一起出现、语义相邻的概念应该自动浮上来——
// 人脑没有向量索引，但有词云。
//
// # 两道边必须分开
//
//	语义边   嵌入余弦     谁是邻居（装鱼↔冒领，哪怕从没同篇出现过）
//	共现边   同篇共现次数  哪条边更硬（装鱼+冒领 7 次 > 装鱼+像框 2 次）
//
// 只记共现会漏：从没同篇出现过的近义词永远连不上。
// 只记语义会糊：所有词都连着，分不出主次。
//
// # 为什么不做「写时增量维护共现边」
//
// 实测线上库（84023 篇，54 万唯一词，平均每篇 572 词 / 294 个不同词）：
//
//	同篇全配对          = C(294,2) × 84023 ≈ 36 亿条边
//	只连 df∈[3,3000] 的词也要 440 亿次累加（约 75 秒/8 核）
//
// 而且**写完就没法增量更新**：一篇新文档进来会改变它里面每个词的
// top-K 排名，重算一个 df=3000 的词的排名要 3000×294≈88 万次比较
// （约 12ms），一篇文档有 200 个这样的词，一次 put 就要 2.4 秒。
// 那正是 issue 里说的「不阻塞写入」的反面。
//
// 所以共现邻居是**惰性算 + 缓存**：查一个词算一次，算完缓存，
// 写入时把受影响的词作废。成本按需分摊，热路径零维护。
//
// # 为什么原始共现计数不能直接用
//
// 实测：任何词的 top 邻居都是 endpoint / source / created / 2026 /
// session 这些 frontmatter 样板词——它们出现在几乎所有篇里。
// 所以边权按 idf 乘积加权：两个都罕见的词撞在一起才是强信号。
//
// 装鱼(df=7, idf≈9.4) × 冒领(df=9, idf≈9.4) → 88
// 装鱼(df=7, idf≈9.4) × endpoint(df=81334, idf≈0.03) → 0.28
//
// 差 300 倍。这就是分母的作用。
//
// # 并发模型
//
// 沿用索引那套「不可变发布」：读者拿到的切片永不修改，
// 写者整块替换 atomic.Pointer。缓存用分片锁，不做全局互斥。
package wordgraph

import (
	"sync"
	"sync/atomic"

	"github.com/open-mcp-ai/zero-memcp/internal/index"
	"github.com/open-mcp-ai/zero-memcp/internal/vecindex"
)

// Token 是词。与 index.Token 同类型，免去每层转换。
type Token = index.Token

// Kind 说明一条边从哪来。读侧要分开显示，因为它们回答不同问题。
type Kind string

const (
	// KindCooccur 是共现边：两个词在同一篇记忆里出现过。
	KindCooccur Kind = "cooccur"
	// KindSemantic 是语义边：两个词的上下文向量相近，
	// 即使从没同篇出现过。
	KindSemantic Kind = "semantic"
)

// Neighbor 是一个邻居词及其权重。
//
// Weight 的量纲随 Kind 变：共现边是 idf 加权后的强度（无上界），
// 语义边是余弦（0..1）。调用方不该跨 Kind 比较数值，
// 只能在各 Kind 内部排序——这也是为什么每条边都带 Kind。
type Neighbor struct {
	Word   Token   `json:"word"`
	Weight float32 `json:"weight"`
	Kind   Kind    `json:"kind"`
}

// Corpus 是本包需要从索引读的东西。
//
// 用接口而不是直接依赖 *index.Index：测试里可以喂一份手写的语料，
// 不必为了测一个排序逻辑去建 8 万篇文档。
type Corpus interface {
	// DocFreq 返回词出现在多少篇里。词不存在返回 0。
	DocFreq(tok Token) int
	// PostingsOf 返回词的倒排列表（不可变切片）。
	PostingsOf(tok Token) []index.Posting
	// DocTokensOf 返回某篇的索引词（含重复）。
	DocTokensOf(addr string) []Token
	// Docs 返回语料里的文档总数，用于算 idf。
	Docs() int
}

// VectorSearch 是语义边需要的向量检索能力。
//
// 只要两件事：查某篇的向量、按向量找最相似的篇。
// 这样本包可以复用语义索引已有的分片、落盘、模型切换逻辑，
// 不必另建一层向量存储。
type VectorSearch interface {
	// VectorOf 返回某个 id 的向量。不存在返回 nil。
	VectorOf(id string) []float32
	// Dim 返回向量维度。
	Dim() int
}

// 确保真实类型满足接口。
var (
	_ Corpus       = (*index.Index)(nil)
	_ VectorSearch = (*vecindex.Index)(nil)
)

// Options 是建图的阈值。
//
// 零值不合法，必须显式给。理由：这些阈值直接决定输出质量，
// 而「合理」取决于库的规模与内容。悄悄给一套默认值，等于让
// 调用方以为自己配置过。
type Options struct {
	// MinDF 是参与连边的最小文档频次。低于它的词只记词频，不连边——
	// 只出现过一两次的词，连出来的边没有统计意义。
	MinDF int

	// MaxDF 是参与连边的最大文档频次。高于它的词视为样板词
	// （endpoint / source / created / 日期），不参与连边。
	// 0 表示不设上界——但实测那样每个词的 top 邻居都是样板词。
	MaxDF int

	// SemanticMinDF 是参与语义连边的最小文档频次。
	//
	// 比 MinDF 高，理由：语义边要算上下文向量（df(w) × dim 次乘加），
	// 而长尾词的向量基本等于它那一两篇的向量，没有代表性。
	SemanticMinDF int

	// TopK 是每个词最多返回的邻居个数（两种边合计）。
	TopK int

	// CooccurTopK / SemanticTopK 是两种边各自的候选上限。
	CooccurTopK  int
	SemanticTopK int

	// SemanticDocs 是算语义邻居时取多少个最相似的文档来统计词。
	SemanticDocs int

	// CacheSize 是缓存多少个词的邻居。0 表示不缓存。
	CacheSize int
}

// Validate 检查阈值是否自洽。
func (o Options) Validate() error {
	switch {
	case o.MinDF < 1:
		return errBadOption("MinDF must be >= 1")
	case o.SemanticMinDF < o.MinDF:
		return errBadOption("SemanticMinDF must be >= MinDF")
	case o.MaxDF != 0 && o.MaxDF <= o.MinDF:
		return errBadOption("MaxDF must be 0 (no cap) or > MinDF")
	case o.TopK < 1:
		return errBadOption("TopK must be >= 1")
	case o.CooccurTopK < 0 || o.SemanticTopK < 0:
		return errBadOption("per-kind TopK must be >= 0")
	case o.SemanticTopK > 0 && o.SemanticDocs < 1:
		return errBadOption("SemanticDocs must be >= 1 when SemanticTopK > 0")
	case o.CacheSize < 0:
		return errBadOption("CacheSize must be >= 0")
	}
	return nil
}

type errBadOption string

func (e errBadOption) Error() string { return "wordgraph: " + string(e) }

// Graph 是词关联图。
//
// 它自己不存「边表」——边是从索引的倒排列表现算的（见包注释）。
// 它只存三样东西：算邻居用的语料引用、语义检索用的向量引用、邻居缓存。
type Graph struct {
	opts Options
	corp Corpus
	vs   VectorSearch

	// gen 在每次写入后递增，用于让缓存整体失效。
	//
	// 为什么用「整体代数」而不是「按词作废」：一篇新文档会影响
	// 它里面所有词的邻居，而那些词又各自有自己的邻居——
	// 精确作废要维护一张反向依赖图，成本远大于收益。
	// 代数失效的代价只是「写入后第一次查询重算」，可接受。
	gen atomic.Uint64

	cache *neighborCache

	// warm 是冷启动预计算好的邻居表（词 → 邻居）。整表原子发布，
	// 读者零锁。见 Warm 的注释：惰性算一个词要 40-300ms，
	// 而 recall 一次要问五六个词，惰性算会把 recall 拖成慢查询。
	warm atomic.Pointer[map[Token][]Neighbor]
}

// New 创建一个图。
//
// corpus 是必需的；vs 可以为 nil——没有向量检索就没有语义边，
// 共现边照常工作。这个降级是有意的：容器里可能没配嵌入服务，
// 而共现边不依赖任何外部服务。
func New(opts Options, corpus Corpus, vs VectorSearch) (*Graph, error) {
	if err := opts.Validate(); err != nil {
		return nil, err
	}
	if corpus == nil {
		return nil, errBadOption("corpus is required")
	}
	g := &Graph{opts: opts, corp: corpus, vs: vs}
	if opts.CacheSize > 0 {
		g.cache = newNeighborCache(opts.CacheSize)
	}
	return g, nil
}

// Options 返回建图时的阈值（只读副本）。
func (g *Graph) Options() Options { return g.opts }

// Docs 返回语料里的文档数。
func (g *Graph) Docs() int { return g.corp.Docs() }

// HasSemantic 报告语义边是否可用（配了嵌入服务才有）。
func (g *Graph) HasSemantic() bool { return g.vs != nil && g.vs.Dim() > 0 }

// Invalidate 让全部缓存失效。写入之后调用。
func (g *Graph) Invalidate() {
	g.gen.Add(1)
	if g.cache != nil {
		g.cache.clear()
	}
}

// idf 算逆文档频率。
//
// log(1 + N/df)：df 小（罕见词）时值大，df 接近 N（样板词）时趋近 0。
// 加 1 是为了 df > N 的异常情况（索引与语料不同步时）不产生负数。
func (g *Graph) idf(df int) float64 {
	n := float64(g.corp.Docs())
	if df <= 0 || n <= 0 {
		return 0
	}
	return log1p(n / float64(df))
}

// eligible 判断一个词能否参与连边。
func (g *Graph) eligible(df int) bool {
	if df < g.opts.MinDF {
		return false
	}
	if g.opts.MaxDF > 0 && df > g.opts.MaxDF {
		return false
	}
	return true
}

// semanticEligible 判断一个词能否参与语义连边。
func (g *Graph) semanticEligible(df int) bool {
	return g.HasSemantic() && df >= g.opts.SemanticMinDF &&
		(g.opts.MaxDF == 0 || df <= g.opts.MaxDF)
}

// neighborCache 是邻居缓存。
//
// # 为什么是 sync.Map 而不是带锁的 map
//
// 本仓有一道全局门禁（internal/guard/nomutex.go）禁止裸 sync.Mutex，
// 理由是「锁的纪律会漏」——而这条路恰好满足 sync.Map 的适用条件：
// **每个键完全独立，没有跨键不变量**。查「甲的邻居」与查「乙的邻居」
// 之间没有任何关系，所以不需要一把锁把它们串起来。
//
// # 为什么不做 LRU
//
// LRU 需要跨键的顺序结构（链表头尾），那正是「跨键不变量」——
// 为它引入一把锁，等于把门禁想避免的东西请回来。
//
// 这里的替代是**整代淘汰**：写入让代数 +1，读到旧代数的条目即失效。
// 代价是「旧代条目占着内存直到下次清理」，而这恰好不是问题——
// 一次 recall 涉及的词也就几十个，旧代条目在下一次写入时整表丢弃。
//
// 容量上界用 Count 判：超过 cap 就整表清空。粗糙，但不会错，
// 而且真实场景里根本到不了——写入比查询频繁时，代数淘汰先起作用。
type neighborCache struct {
	m   sync.Map // Token -> cacheEntry
	cap int
	n   atomic.Int64
}

type cacheEntry struct {
	val []Neighbor
	gen uint64
}

func newNeighborCache(size int) *neighborCache {
	return &neighborCache{cap: size}
}

func (c *neighborCache) get(tok Token, gen uint64) ([]Neighbor, bool) {
	v, ok := c.m.Load(tok)
	if !ok {
		return nil, false
	}
	e, _ := v.(cacheEntry)
	if e.gen != gen {
		return nil, false
	}
	return e.val, true
}

func (c *neighborCache) put(tok Token, gen uint64, val []Neighbor) {
	if c.cap > 0 && c.n.Load() >= int64(c.cap) {
		c.clear()
	}
	if _, loaded := c.m.Swap(tok, cacheEntry{val: val, gen: gen}); !loaded {
		c.n.Add(1)
	}
}

func (c *neighborCache) clear() {
	c.m.Range(func(k, _ any) bool {
		c.m.Delete(k)
		return true
	})
	c.n.Store(0)
}
