package wordgraph

import (
	"sort"

	"github.com/open-mcp-ai/zero-memcp/internal/vecindex"
)

// semanticNeighbors 返回一个词的语义邻居。
//
// # 算法：上下文向量
//
// 一个词的向量 = 「含它的那些文档的向量」按其词频加权平均。
// 这是分布语义的标准做法（词义由它出现的上下文决定），
// 而我们**已经有全部文档向量了**（语义索引里 6.7 万条），
// 所以算词向量不需要任何新的嵌入调用——这是本设计能便宜的关键。
//
// 代价只有 df(w) × dim 次乘加。df=3000、dim=1024 时约 300 万次，
// 实测 1-2ms。
//
// # 为什么不去嵌词本身
//
// 实测（本机 ollama bge-m3）：单条 150ms，批量摊薄后也要 11ms/词。
// 5.4 万个词就是 6.6 分钟，而上下文向量是免费的。
//
// 质量上也更好：记忆库里的词大量是自造术语（装鱼、冒领、黑墙），
// 通用嵌入模型对它们没有语义先验，嵌出来的是两个字的字面组合；
// 而上下文向量反映的是「这个词在你的库里跟什么一起出现」——
// 那才是我们要的关联。
//
// # 找邻居：拿词向量去搜文档，再从命中文档里统计词
//
// 不建「词-词」全量矩阵（5.4 万词的 N² = 29 亿对，不可行）。
// 而是：词向量 → 最相似的文档 → 那些文档里的词（按 idf 与
// 相似度加权）。这样每查一个词只要扫一遍文档向量（6.7 万 × 1024，
// 实测约 30ms），且命中词天然是「讲同一件事的篇里用到的词」。
func (g *Graph) semanticNeighbors(tok Token, th Thresholds) []Neighbor {
	if !g.HasSemantic() || g.opts.SemanticTopK <= 0 {
		return nil
	}
	df := g.corp.DocFreq(tok)
	if !g.semanticEligible(df) || !eligibleWord(tok) {
		return nil
	}
	ctx, self := g.contextVector(tok)
	if ctx == nil {
		return nil
	}
	dim := len(ctx)

	// 扫全部文档向量，取最像的若干个。
	//
	// 排除「自己那几篇」：它们的向量就是自己的构成成分，
	// 排在最前面，而它们里面的词正是共现邻居——语义边不应该
	// 只是共现边的复述。
	pool := g.searchDocs(ctx, self, dim)
	if n := g.opts.SemanticDocs; len(pool) > n {
		pool = pool[:n]
	}

	// 从命中文档里统计词，按 相似度 × idf 加权。
	type acc struct {
		w     float64
		count int
	}
	tally := make(map[Token]*acc, 256)
	seen := make(map[Token]bool, 1024)
	for _, h := range pool {
		for k := range seen {
			delete(seen, k)
		}
		for _, tk := range g.corp.DocTokensOf(h.id) {
			if tk == tok || seen[tk] {
				continue
			}
			seen[tk] = true
			odf := g.corp.DocFreq(tk)
			// 候选也要过 SemanticMinDF，不只是查询词。
			//
			// 注释里写的是「参与语义连边的最小文档频次」，而早先它只作用
			// 在查询词上，候选只要 df >= MinDF 就行。后果实测（80487 篇）：
			//
			//	[related to 记忆] ~turn ~wake ~additions ~已有
			//	[related to 索引] ~dstdir ~unarchive ~existent ~色挡
			//
			// 这些低 df 的代码标识符 idf 极高，在「相似度 × idf」里
			// 压过了真正有代表性的词。几十篇算出来的词向量就是那几十篇
			// 的平均，本来也没有代表性。
			if odf < g.opts.SemanticMinDF {
				continue
			}
			if !g.neighborEligible(tk, odf, th) {
				continue
			}
			w := float64(h.cos) * g.idf(odf)
			if w <= 0 {
				continue
			}
			a := tally[tk]
			if a == nil {
				a = &acc{}
				tally[tk] = a
			}
			a.w += w
			a.count++
		}
	}

	type scored struct {
		tok Token
		w   float64
		c   int
	}
	all := make([]scored, 0, len(tally))
	for tk, a := range tally {
		all = append(all, scored{tok: tk, w: a.w, c: a.count})
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].w != all[j].w {
			return all[i].w > all[j].w
		}
		if all[i].c != all[j].c {
			return all[i].c > all[j].c
		}
		return all[i].tok < all[j].tok
	})
	if n := g.opts.SemanticTopK; len(all) > n {
		all = all[:n]
	}
	out := make([]Neighbor, len(all))
	for i, s := range all {
		// 归一到 0..1 便于读侧展示；排序已由上面定好。
		max := all[0].w
		if max <= 0 {
			max = 1
		}
		out[i] = Neighbor{Word: s.tok, Weight: float32(s.w / max), Kind: KindSemantic}
	}
	return out
}

type vecHit struct {
	id  string
	cos float32
}

// contextVector 算一个词的上下文向量，并返回「构成它的那几篇」。
func (g *Graph) contextVector(tok Token) ([]float32, map[string]bool) {
	posts := g.corp.PostingsOf(tok)
	if len(posts) == 0 {
		return nil, nil
	}
	dim := g.vs.Dim()
	sum := make([]float64, dim) // 用 float64 累加：float32 累加几万项会掉精度
	var total float64
	self := make(map[string]bool, len(posts))
	for _, p := range posts {
		v := g.vs.VectorOf(p.Addr)
		if v == nil || len(v) != dim {
			continue
		}
		self[p.Addr] = true
		w := float64(p.TF)
		total += w
		for i := 0; i < dim; i++ {
			sum[i] += float64(v[i]) * w
		}
	}
	if total == 0 {
		return nil, nil
	}
	out := make([]float32, dim)
	var norm float64
	for i := range sum {
		out[i] = float32(sum[i] / total)
		norm += float64(out[i]) * float64(out[i])
	}
	if norm <= 0 {
		return nil, nil
	}
	inv := float32(1 / sqrt(norm))
	for i := range out {
		out[i] *= inv
	}
	return out, self
}

// searchDocs 拿一个词向量去找最相似的文档。
//
// 用 VectorSearch 的 Search 而不是自己 RangeIDs + VectorOf 逐条点积：
// 后者每次都要查一次 map 拿向量，等于把「连续数组顺序扫」
// 退化成「随机跳着扫」。而 vecindex 的块结构（一块之内 ids/vecs
// 连续存放）本来就是为顺序扫设计的。
//
// 拿 self 里的篇排除掉：它们就是构成 ctx 的那几篇，余弦恒为 1，
// 会把名额全占满，而它们里面的词正是共现邻居——语义边不该只是
// 共现边的复述。
func (g *Graph) searchDocs(ctx []float32, self map[string]bool, dim int) []vecHit {
	s, ok := g.vs.(searcher)
	if !ok {
		return nil
	}
	// 多要一些：self 里的篇会被剔掉，而它们通常排在最前面。
	want := (g.opts.SemanticDocs + len(self)) * 2
	if want < g.opts.SemanticDocs*2 {
		want = g.opts.SemanticDocs * 2
	}
	hits := s.Search(ctx, want, 0)
	out := make([]vecHit, 0, len(hits))
	for _, h := range hits {
		if self[h.ID] || len(h.ID) == 0 {
			continue
		}
		out = append(out, vecHit{id: h.ID, cos: h.Score})
		if len(out) >= g.opts.SemanticDocs {
			break
		}
	}
	return out
}

// searcher 是 vecindex.Index 已经满足的形状。
type searcher interface {
	Search(query []float32, topN int, threshold float32) []vecindex.Hit
}
