package server

import (
	"context"
	"runtime"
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
	s.wordGraph.Store(g)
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

// RelatedWords 返回若干词的联想词，供 recall / read 的读侧使用。
//
// limit 是「每个词取几个」，不是总数——调用方按命中词数乘。
// 返回的 map 只含真正查到邻居的词，空结果不进 map（省得调用方
// 还要判空切片）。
func (s *Server) RelatedWords(tokens []string, limit int) map[string][]wordgraph.Neighbor {
	g := s.wordGraphNow()
	if g == nil || limit <= 0 || len(tokens) == 0 {
		return nil
	}
	out := make(map[string][]wordgraph.Neighbor, len(tokens))
	for _, tk := range tokens {
		nb := g.Neighbors(index.Token(tk))
		if len(nb) == 0 {
			continue
		}
		if len(nb) > limit {
			nb = nb[:limit]
		}
		out[tk] = nb
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// wordGraphPtr 让 Server 结构体里只需要一行声明。
type wordGraphPtr = atomic.Pointer[wordgraph.Graph]
