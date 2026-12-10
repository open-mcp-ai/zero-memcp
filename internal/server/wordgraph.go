package server

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/config"
	"github.com/open-mcp-ai/zero-memcp/internal/index"
	"github.com/open-mcp-ai/zero-memcp/internal/vecindex"
	"github.com/open-mcp-ai/zero-memcp/internal/wordgraph"
)

// 词关联图（联想层）在服务端的接入。
//
// # 它为什么是「适配器」而不是「持有一份索引」
//
// 索引是可被后台重建整体替换的（treesPtr 是 atomic.Pointer）。
// 如果图直接持有 *index.Index，一次 Reload 之后它就指向一份
// 已经被丢弃的旧索引——症状是「联想词永远是几分钟前的」，
// 而且不会有任何报错。
//
// 所以这里的语料只保存 *Server，每次调用现取 s.idxNow()。
// 代价是一次原子加载，收益是永不过期。

// graphCorpus 把服务端当前的索引适配成 wordgraph.Corpus。
type graphCorpus struct{ s *Server }

func (c graphCorpus) DocFreq(tok index.Token) int {
	if ix := c.s.idxNow(); ix != nil {
		return ix.DocFreq(tok)
	}
	return 0
}

func (c graphCorpus) PostingsOf(tok index.Token) []index.Posting {
	if ix := c.s.idxNow(); ix != nil {
		return ix.PostingsOf(tok)
	}
	return nil
}

func (c graphCorpus) DocTokensOf(addr string) []index.Token {
	if ix := c.s.idxNow(); ix != nil {
		return ix.DocTokensOf(addr)
	}
	return nil
}

func (c graphCorpus) Docs() int {
	if ix := c.s.idxNow(); ix != nil {
		return ix.Docs()
	}
	return 0
}

// RangeDocs 转发到当前索引。wordgraph.Warm 靠它枚举全部词。
func (c graphCorpus) RangeDocs(fn func(addr string, tokens []index.Token) bool) {
	if ix := c.s.idxNow(); ix != nil {
		ix.RangeDocs(fn)
	}
}

// graphVectors 把当前的语义向量索引适配成 wordgraph.VectorSearch。
//
// 同样不缓存索引指针：语义索引也会被后台重建替换。
type graphVectors struct{ s *Server }

// vectorIndexNow 返回当前可用的向量索引。
//
// 用主索引（active 快照）而不是「多套索引里挑一套」：词关联需要
// 一个稳定的语义空间，把不同模型的余弦混在一起没有意义——
// 它们本来就不可比。
func (s *Server) vectorIndexNow() *vecindex.Index {
	snap := s.semantic.getActive()
	if snap == nil {
		return nil
	}
	return snap.idx
}

func (v graphVectors) VectorOf(id string) []float32 {
	if ix := v.s.vectorIndexNow(); ix != nil {
		return ix.VectorOf(id)
	}
	return nil
}

func (v graphVectors) Dim() int {
	if ix := v.s.vectorIndexNow(); ix != nil {
		return ix.Dim()
	}
	return 0
}

func (v graphVectors) Search(query []float32, topN int, threshold float32) []vecindex.Hit {
	if ix := v.s.vectorIndexNow(); ix != nil {
		return ix.Search(query, topN, threshold)
	}
	return nil
}

// EnableWordGraph 按配置装上词关联图。
//
// 关闭时整个字段保持 nil，调用方（recall）据此跳过联想层——
// 不是「返回空列表」，是根本不进那条路径。
func (s *Server) EnableWordGraph(cfg config.WordGraphConfig) error {
	if !cfg.Enabled {
		return nil
	}
	opts := wordgraph.Options{
		MinDF: cfg.MinDF, MaxDF: cfg.MaxDF, MinIDF: cfg.MinIDF, SemanticMinDF: cfg.SemanticMinDF,
		TopK: cfg.TopK, CooccurTopK: cfg.CooccurTopK, SemanticTopK: cfg.SemanticTopK,
		SemanticDocs: cfg.SemanticDocs, CacheSize: cfg.CacheSize,
	}
	g, err := wordgraph.New(opts, graphCorpus{s}, graphVectors{s})
	if err != nil {
		return err
	}
	old := s.wordGraphNow()
	// 邻居表落盘：算过一次的词重启后直接读，不再重算。
	// 关不掉是刻意的——它是 warm=false 下唯一避免「每次查询几秒」的路。
	if s.cfg.DataDir != "" {
		st, err := wordgraph.OpenNBStore(filepath.Join(s.cfg.DataDir, "wordgraph.nb"))
		if err != nil {
			s.logf("wordgraph: neighbor table on disk unavailable (%v); every query recomputes", err)
		} else {
			g.UseStore(st)
			s.logf("wordgraph: neighbor table on disk: %s", st.String())
		}
	}
	s.wordGraph.Store(g)
	// 旧图（若已有一份）的邻居表要关掉。
	//
	// EnableWordGraph 会被叫两次：一次是 Initialize 按配置装配，
	// 一次是运行期 tune/配置变更。不关旧 store 的话，那个句柄
	// 再无人引用、也不会被 GC 关掉（*os.File 要显式 Close），
	// 于是文件一直被占着——实测（2026-12-10）Server.Close 之后
	// wordgraph.nb 仍被占用，TempDir 清理失败。
	//
	// 先 Store 再关旧的：反过来会有一瞬间 wordGraphNow() 为空。
	if old != nil && old != g {
		if oerr := old.CloseStore(); oerr != nil {
			s.logf("wordgraph: previous neighbor table close failed: %v", oerr)
		}
	}
	s.logf("wordgraph: enabled (min_df=%d max_df=%d min_idf=%.2f semantic_min_df=%d top_k=%d warm=%v)",
		cfg.MinDF, cfg.MaxDF, cfg.MinIDF, cfg.SemanticMinDF, cfg.TopK, cfg.Warm)
	if cfg.Warm {
		go s.warmWordGraph(g, cfg.WarmWorkers)
	}
	return nil
}

// warmWordGraph 在后台把全部共现邻居算好。
//
// 为什么要等索引建完：Warm 要枚举全库的词，索引没建好时
// 枚举出来的是一个不完整的词表——那些词会被永久漏掉预热
// （除非重启），因为它们不在表里，Neighbors 会走惰性路径，
// 每次 40-300ms。
//
// 所以这里先等索引就绪，再等一小段静默期（Reload 会连续触发
// 好几次，每次重建索引），然后再预热。
func (s *Server) warmWordGraph(g *wordgraph.Graph, workers int) {
	if s.indexBuildDone != nil {
		select {
		case <-s.indexBuildDone:
		case <-time.After(30 * time.Minute):
			s.logf("wordgraph: index build did not finish in 30m; skipping warm")
			return
		}
	} else {
		// 同步建索引的实例：Reload 已经返回，直接进静默期。
	}
	// 静默期：Reload 完还会跟着几轮增量 apply（快照恢复、补差集）。
	// 期间 Docs() 还在变，枚举词表会漏。
	stable := time.Now()
	for i := 0; i < 24; i++ {
		time.Sleep(5 * time.Second)
		if g.Docs() == s.lastDocsSeen() {
			break
		}
		_ = stable
	}

	if workers <= 0 {
		workers = runtime.NumCPU()
	}
	g.MarkWarming(true)
	defer g.MarkWarming(false)
	s.logf("wordgraph: warming started (workers=%d, docs=%d)", workers, g.Docs())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	stats, err := g.Warm(ctx, workers)
	if err != nil {
		s.logf("wordgraph: warm stopped: %v (after %s)", err, stats.Took)
		return
	}
	s.logf("wordgraph: warm done: %d words, %d neighbor entries in %s",
		stats.Words, stats.Edges, stats.Took)
	g.Invalidate()
}

// lastDocsSeen 是给静默期判稳用的。
func (s *Server) lastDocsSeen() int {
	if ix := s.idxNow(); ix != nil {
		return ix.Docs()
	}
	return 0
}

// wordGraphNow 返回当前可用的词关联图，没有则 nil。
func (s *Server) wordGraphNow() *wordgraph.Graph {
	return s.wordGraph.Load()
}

// realWordFunc 把 wordgraph 的词类判据包成 index.RealWordFunc。
//
// 只用于覆盖率的分母：虚词与跨词边界的碎片没有任何文档能「命中」，
// 把它们算进「这条查询应该命中几个词」会让长中文问句的覆盖率
// 永远达不到门槛，于是正文被整段收走、只给地址。
//
// 图还没建好（启动早期）时返回 nil，索引退回旧口径——
// 宁可短暂按旧行为走，也不要在这段时间里把所有查询都判成弱命中。
func (s *Server) realWordFunc() index.RealWordFunc {
	return s.realWordFuncFor(wordgraph.Thresholds{})
}

// realWordFuncFor 用调用方给的门槛判定真词。
//
// 门槛是参数而不是服务端字段：同一次调用里 recall 与联想层必须用
// **同一套**门槛，否则覆盖率的分母按一套算、联想行按另一套滤，
// 两边对「这是不是真词」给出不同答案。
func (s *Server) realWordFuncFor(th wordgraph.Thresholds) index.RealWordFunc {
	g := s.wordGraphNow()
	if g == nil {
		return nil
	}
	// 用 IsRealWord 而不是 TopicReject：后者对长尾词返回 OK（「不查联想」
	// 不等于「不是词」），而这里要回答的是「能不能当答没答上的判据」。
	return func(t index.Token) bool { return g.IsRealWord(t, th) }
}

// RelatedWords 返回若干词的联想词，供 recall / read 的读侧使用。
//
// limit 是「每个词取几个」，不是总数——调用方按命中词数乘。
// 返回的 map 只含真正查到邻居的词，空结果不进 map（省得调用方
// 还要判空切片）。
func (s *Server) RelatedWords(tokens []string, limit int) map[string][]wordgraph.Neighbor {
	return s.RelatedWordsFor(tokens, limit, wordgraph.Thresholds{})
}

// RelatedWordsFor 用调用方给的门槛取联想词。
func (s *Server) RelatedWordsFor(tokens []string, limit int, th wordgraph.Thresholds) map[string][]wordgraph.Neighbor {
	g := s.wordGraphNow()
	if g == nil || limit <= 0 || len(tokens) == 0 {
		return nil
	}
	out := make(map[string][]wordgraph.Neighbor, len(tokens))
	// 邻居列表完全相同的查询词只留一个。
	//
	// 实测（2026-12-07，weft 库，query = 海马体和我的记忆体比咋样）：
	// 海马体 被滑窗切成 海马/马体，两行联想逐字相同——
	//
	//	[related to 海马] 咋样(100%) score(99%) query(93%) …
	//	[related to 马体] 咋样(100%) score(99%) query(93%) …
	//
	// 第二行一个字的新信息都没有，却占了整屏的一半。两片来自同一个
	// 真实的词，邻居自然一样；判据就取这个「一样」本身，而不是
	// 「它们是不是兄弟」——兄弟但联想不同（搜索/范围）时两行都有用。
	//
	// 留的是先出现的那个（调用方按查询词顺序传，第一个是更靠前的切分）。
	sigs := make(map[string]bool, len(tokens))
	for _, tk := range tokens {
		// 只读缓存：联想词是参考信息，一条正文结果都不依赖它，
		// 因此绝不为了它现算（冷词 5-16s）。没有就少一行。
		nb := g.NeighborsCached(index.Token(tk), th)
		if len(nb) == 0 {
			continue
		}
		if len(nb) > limit {
			nb = nb[:limit]
		}
		sig := neighborSig(nb)
		if sig != "" && sigs[sig] {
			continue
		}
		sigs[sig] = true
		out[tk] = nb
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// wordGraphPtr 让 Server 结构体里只需要一行声明。
type wordGraphPtr = atomic.Pointer[wordgraph.Graph]

// neighborSig 把邻居列表归一成一行指纹，用于判两行联想是否逐字相同。
//
// 只取词名不取权重：两片来自同一个词时权重也相同，但把权重算进指纹
// 会让「权重差一点点」的重复行漏网，而那种行同样是零信息。
func neighborSig(nb []wordgraph.Neighbor) string {
	var b strings.Builder
	for _, n := range nb {
		b.WriteString(string(n.Word))
		b.WriteByte('')
	}
	return b.String()
}
