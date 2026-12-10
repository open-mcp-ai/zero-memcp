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

	// MinIDF 是**邻居候选**的最低逆文档频率。
	//
	// **这是过滤样板词的正解**，因为它对语料规模不敏感：
	// 一个词出现在 90% 的文档里（endpoint、source、2026），
	// 无论在 1000 篇还是 100 万篇的库里，idf 都趋近 0。
	//
	// 实测（84023 篇）的分离度很干净：
	//
	//	endpoint(81739)  idf=0.71   ← 样板
	//	2026(84416)      idf=0.68   ← 样板
	//	the(55320)       idf=0.92   ← 样板
	//	─────────────── idf=1.5 是分界线 ───────────────
	//	context(19883)   idf=1.65
	//	内容(11372)      idf=2.09
	//	记忆(11864)      idf=2.09
	//	规则(5451)       idf=2.79
	//	冒领(211)        idf=5.99
	//
	// # 为什么它只约束「邻居」而不约束「查询词」
	//
	// 这是两个不同的闸，早先合在一起导致只能二选一：
	//
	//   闸 1：给不给这个词联想（宽松）
	//   闸 2：什么样的词够格当它的邻居（严格）
	//
	// 合在一起的症状：MinIDF=2.2 时「规则」的邻居变得很好
	// （注入/rules/判断/结论），但「记忆」(df=11874, idf=2.09)
	// 因为够不到 2.2 而完全没有联想了。
	//
	// 拆开之后：记忆 照常给联想（它是个正经词），
	// 但「不是」「什么」「没有」这些够不到门槛的词不再出现在
	// 任何人的邻居列表里。
	//
	// 0 表示不设下限。
	MinIDF float64

	// MaxDF 是可选的**成本**上界，不是质量开关。
	//
	// 早先这里是唯一的滤样板机制，设成 3000。实测它误杀了 72% 的
	// 业务词（规则 5451 / 配置 5641 / 测试 6557 / 提交 5145 /
	// 分支 6146 / 记忆 11864 / 用户 5742 …），症状是
	// 「recall 规则 完全没有联想行」。
	//
	// 真正要限制的是**预热成本**：一个 df=24000 的词要扫
	// 24000 × 294 ≈ 700 万次。所以它保留，但语义上只表示
	// 「这个词太贵，不值得为它预热」，不表示「它是垃圾」。
	// 0 表示不设上界。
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
	case o.MinIDF < 0:
		return errBadOption("MinIDF must be >= 0")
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

	// thr 是碎片判据的数值门槛，可运行时替换（Thresholds）。
	//
	// 用 atomic.Pointer 而不是普通字段：改门槛要走 MCP 动词，那条路径
	// 与 recall 并发，而 recall 在几万个词的循环里反复读它。
	thr atomic.Pointer[Thresholds]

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

	// warming 报告预热是否正在进行（状态区用）。
	warming atomic.Bool

	// filling 记录正在后台补算的词，避免同一个词被并发算多遍。
	filling sync.Map

	// fillWG 等所有在飞的补算退出，CloseStore 用。
	//
	// 为什么必须有：补算是后台协程，而 CloseStore 会关掉 disk 的文件。
	// 不等的话，关文件之后协程才算出结果、往里写——轻则这次结果丢掉，
	// 重则写到已关的句柄上。实测（2026-12-10）表现为 TempDir 清理报
	// "unlinkat ...wordgraph.nb: The process cannot access the file"。
	fillWG sync.WaitGroup

	// disk 是邻居表的磁盘版本：算过一次的词，结果追加进文件，
	// 重启后直接读盘，不再重算。见 nbstore.go 顶部的完整理由。
	disk *nbStore
}

// OpenNBStore 打开邻居表的磁盘文件。
func OpenNBStore(path string) (*nbStore, error) { return openNBStore(path) }

// UseStore 挂上磁盘邻居表。必须在开始查询之前调用。
func (g *Graph) UseStore(st *nbStore) { g.disk = st }

// CloseStore 关掉磁盘邻居表（先刷盘）。停服务时调用。
func (g *Graph) CloseStore() error {
	if g == nil || g.disk == nil {
		return nil
	}
	// 先在飞的补算跑完，再刷盘关文件。顺序不能反：先关文件的话，
	// 补算出来的邻居写到已关闭的句柄上，那一次结果白算。
	g.fillWG.Wait()
	g.disk.Flush()
	return g.disk.Close()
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
	def := DefaultThresholds()
	g.thr.Store(&def)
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

// eligible 判断一个词能不能被查联想（闸 1，宽松）。
//
// 只挡长尾（df 太小，连出来的边没有统计意义）与成本上界。
// **不挡 idf** —— 常用词照样应该能查联想，它只是邻居会被闸 2 筛。
func (g *Graph) eligible(df int) bool {
	if df < g.opts.MinDF {
		return false
	}
	if g.opts.MaxDF > 0 && df > g.opts.MaxDF {
		return false
	}
	return true
}

// neighborEligible 判断一个词够不够格当别人的邻居（闸 2，严格）。
//
// 三道条件，缺一不可：
//
//	eligible(df)              不是长尾、不超成本上界
//	eligibleWord(tok)         不是 id 碎片 / hash 片段 / 填充串（看词形）
//	isFunctionWord(tok)       不是封闭类虚词（看词类）
//	isCrossBoundaryBigram(tok) 不以单字虚词起头（看词形，见 filter.go）
//	idf >= MinIDF             不是样板词（看分布）
//
// 前两轮修复把它们散在三个调用点：cooccurNeighbors 里连着调
// neighborEligible 与 eligibleWord，semanticNeighbors 里又各调一遍，
// 于是任何一处漏掉都会让两条边给出不同答案。收进这里之后只有一份。
func (g *Graph) neighborEligible(tok Token, df int, th Thresholds) bool {
	if !g.neighborEligibleBasic(tok, df) {
		return false
	}
	return !g.isFragmentCandidate(tok, df, th)
}

// neighborEligibleBasic 是 neighborEligible 去掉碎片判定。
//
// # 为什么要拆开（实测：一次联想查询 3 分 11 秒）
//
// 碎片判定要抽样读文档词序列，单次约 64 篇 × 500 词。共现统计会
// 对**每个出现过的候选词**问一次（实测一次查询约 5 万个候选），
// 于是单次查询变成 16 亿次 token 读取——CPU profile 显示
// isFragmentQueryWith 占 66% 的样本（2026-12-09）。
//
// 而最终只输出 TopK（默认 8）个。所以判定应该只在**排进前列的
// 少数候选**上做，见 cooccurNeighbors 末尾。
func (g *Graph) neighborEligibleBasic(tok Token, df int) bool {
	if !g.eligible(df) || !eligibleWord(tok) || isFunctionWord(tok) || isCrossBoundaryBigram(tok) {
		return false
	}
	if g.opts.MinIDF > 0 && g.idf(df) < g.opts.MinIDF {
		return false
	}
	return true
}

// isFragmentCandidate 判断一个候选词是不是「别人的切分碎片」。
//
// # 与查询侧 isFragmentQuery 同一条判据，方向相反
//
// 查询侧问的是「我要查的这个词是不是碎片」（围过 ⊂ 搜索范围过宽）；
// 候选侧问的是「我要推荐的这个词是不是碎片」。同一个形状，同一个答案，
// 只是它此前只装在查询侧，于是候选侧漏出了一批。
//
// 实测（2026-12-07，weft 库）：q = 范围 的联想里曾出现 索范 / 围过，
// 它们是「搜索范围过宽」的滑窗碎片，而 搜索 另有大量篇——兄弟更常见，
// 判据成立。查询侧早就会判掉它们，候选侧没有这一道，于是从另一头漏进来。
//
// # 已知边界：兄弟一样常见的挡不住
//
// 云厂 与 厂商 的文档集合完全相同（都是提到「云厂商」的那 6 篇），谁也不
// 比谁常见，判据要求「兄弟更常见」故不成立。它们其实都只是「云厂商」的
// 半截，但统计上无法与「锁匙 / 匙孔」这类真词对区分（见
// TestFragmentQueryNeedsBothConditions）——误杀真词对的代价比漏掉一个碎片
// 更高，所以这里不做。
func (g *Graph) isFragmentCandidate(tok Token, df int, th Thresholds) bool {
	return g.isFragmentQueryWith(tok, df, th)
}

// eligibleWord 在 eligible 之上再加一层词形过滤。
//
// # 为什么需要它（实测漏出来的垃圾）
//
//   - 会话 id 碎片：0b03db04cd78 / 01a23604 / 6e2e
//   - hash 片段：75bf / b9ae / d3cb1facd4dd
//   - 填充串：uuuuuu
//
// 它们 df 都不高，阈值拦不住，但作为「联想词」毫无意义——
// 用户看到 `关联: 共现 义关 0b03db04cd78 6e2e` 只会觉得这功能坏了。
//
// # 判据
//
// 关键在于「有意义的字母骨架 + 少量数字」（bm25 / backup-node / bge-m3）
// 与「纯十六进制碎片」的区别。不能只看有没有元音——
// 十六进制里的 a/e 就是元音，6e2e 看起来「有元音」。
// 所以必须**先**判纯十六进制，那条规则优先。
//
// 中英文真词不会误伤：汉字不参与这条判断；settle / wake / shard
// 含 a-f 之外的字母，不是纯十六进制。
func eligibleWord(tok Token) bool {
	s := string(tok)
	if s == "" {
		return false
	}
	runes := []rune(s)
	// 同一字符连续 >= 4 次：uuuuuu 这类填充串。
	if len(runes) >= 4 {
		run := 1
		for i := 1; i < len(runes); i++ {
			if runes[i] == runes[i-1] {
				run++
				if run >= 4 {
					return false
				}
			} else {
				run = 1
			}
		}
	}

	for _, r := range runes {
		if r >= 0x4e00 && r <= 0x9fff {
			return true // 汉字：直接放行
		}
	}

	// 纯十六进制且含数字：id / hash 片段。
	//
	// 长度 >= 4 才判——「add」「cab」这类真英文词恰好都在 a-f 里，
	// 不该被杀。而实测的 id 片段都 >= 4 位。
	allHex, hasDigit := true, false
	for _, r := range runes {
		c := r | 0x20
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			if c >= '0' && c <= '9' {
				hasDigit = true
			}
			continue
		}
		allHex = false
		break
	}
	if allHex && hasDigit && len(runes) >= 4 {
		return false
	}

	// 纯数字：日期或计数。
	allDigit := true
	for _, r := range runes {
		if r < '0' || r > '9' {
			allDigit = false
			break
		}
	}
	if allDigit {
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
