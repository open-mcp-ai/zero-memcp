package wordgraph

import (
	"sort"
)

// Neighbors 返回一个词的邻居词，按权重降序。
//
// 结果是两种边的合并：先各算各的，再按词归并——同一个词可能既是
// 共现邻居又是语义邻居，那时两条边都保留（读侧要知道「它俩既是
// 一起出现过，也意思相近」，这比只报一条信息量大）。
//
// 但合并后的排序不能直接比数值：共现权重是无上界的 idf 加权和，
// 语义权重是 0..1 的余弦。拿它们比大小等于拿米和公斤比。
// 所以先各自**按内部排名**归一化再合并，见 mergeRanked。
func (g *Graph) Neighbors(tok Token) []Neighbor {
	return g.NeighborsWith(tok, g.Thresholds())
}

// NeighborsWith 用调用方给的门槛算邻居。
//
// 门槛是参数而不是图上的状态：同一个图会被不同 role 的调用并发查，
// 「谁最后设的谁生效」那种共享状态会让结果取决于时序。
func (g *Graph) NeighborsWith(tok Token, th Thresholds) []Neighbor {
	// 预热表优先：它是冷启动时算好的，命中即 O(1)。
	if nb, ok := g.warmed(tok); ok {
		return nb
	}
	gen := g.gen.Load()
	if g.cache != nil {
		if v, ok := g.cache.get(tok, gen); ok {
			return v
		}
	}
	// 磁盘表次之：上次运行算过的词直接读，不重算。
	//
	// 这是 warm=false（默认）下唯一能避免「每次查询几秒」的路：
	// 实测同一个查询首次 5.16s、第二次 0.22s，差的 5 秒就是算邻居。
	// 关掉进程那 5 秒就白费，下次重来——而邻居是语料的静态属性。
	if nb, ok := g.disk.Get(tok); ok {
		if g.cache != nil {
			g.cache.put(tok, gen, nb)
		}
		return nb
	}
	out := g.computeNeighbors(tok, th)
	if g.cache != nil {
		g.cache.put(tok, gen, out)
	}
	if len(out) > 0 {
		g.disk.Put(tok, out)
	}
	return out
}

// NeighborsCached 只读缓存，绝不现算。
//
// # 为什么查询路径必须用它
//
// 现算一个词的邻居要遍历倒排再回查每篇词表：实测首次查询 4.56s、
// 命中缓存 0.16s，冷词 5-16s。而联想词是**参考信息**——recall 的
// 正文结果一条都不依赖它。让一个参考行把查询卡十几秒，是本末倒置。
//
// 所以查询路径只读缓存：有就带上，没有就跳过（少一行联想词，
// 用户几乎不会发现），同时排一次后台计算——下一个问同一个词的
// 人就能看到。
func (g *Graph) NeighborsCached(tok Token, th Thresholds) []Neighbor {
	if nb, ok := g.warmed(tok); ok {
		return nb
	}
	gen := g.gen.Load()
	if g.cache != nil {
		if v, ok := g.cache.get(tok, gen); ok {
			return v
		}
	}
	if nb, ok := g.disk.Get(tok); ok {
		if g.cache != nil {
			g.cache.put(tok, gen, nb)
		}
		return nb
	}
	g.fillAsync(tok, th)
	return nil
}

// fillAsync 后台算一个词的邻居并落盘。同一个词同时只算一次。
func (g *Graph) fillAsync(tok Token, th Thresholds) {
	if g.disk == nil {
		return // 没有落盘层就没有「下次还能用」，后台算纯浪费
	}
	if _, busy := g.filling.LoadOrStore(tok, struct{}{}); busy {
		return
	}
	// Add 在 go 之前：CloseStore 的 Wait 要靠它看见这个协程。
	// 被 busy 挡下的分支已经 return 了，不会多算一个永不 Done 的计数。
	g.fillWG.Add(1)
	go func() {
		defer g.fillWG.Done()
		defer g.filling.Delete(tok)
		nb := g.computeNeighbors(tok, th)
		if len(nb) > 0 {
			g.disk.Put(tok, nb)
		}
	}()
}

func (g *Graph) computeNeighbors(tok Token, th Thresholds) []Neighbor {
	co := g.cooccurNeighbors(tok, th)
	se := g.semanticNeighbors(tok, th)
	if len(co) == 0 && len(se) == 0 {
		return nil
	}
	return mergeRanked(co, se, g.opts.TopK)
}

// mergeRanked 把两组量纲不同的邻居合成一个排序。
//
// # 为什么要按排名而不是按权重
//
// 共现权重是 idf 加权和，可以到几百；语义权重是余弦，恒在 0..1。
// 直接比数值，共现边永远赢——不是因为它们更相关，只是因为量纲不同。
//
// 用「组内排名」把两者都映射到同一个尺度：每组的第 i 名得
// 1/(60+i) 分（Reciprocal Rank Fusion，从信息检索借来的）。
// RRF 的好处是不需要知道各组分值的分布，也不怕某组有离群值。
//
// 常数 60 是 RRF 的常用默认值：它让前几名的差距不至于过分悬殊，
// 又保证「两组都排第一」明显强于「只有一组排第一」。
func mergeRanked(a, b []Neighbor, limit int) []Neighbor {
	const k = 60.0
	score := make(map[Token]float64, len(a)+len(b))
	kinds := make(map[Token][]Kind, len(a)+len(b))
	weight := make(map[Token]float32, len(a)+len(b))
	add := func(list []Neighbor) {
		for i, nb := range list {
			score[nb.Word] += 1.0 / (k + float64(i+1))
			kinds[nb.Word] = append(kinds[nb.Word], nb.Kind)
			// 同词多条边时保留更大的权重——它是该词最强的证据。
			if nb.Weight > weight[nb.Word] {
				weight[nb.Word] = nb.Weight
			}
		}
	}
	add(a)
	add(b)

	type entry struct {
		tok Token
		s   float64
		w   float32
		ks  []Kind
	}
	all := make([]entry, 0, len(score))
	for tk, s := range score {
		all = append(all, entry{tok: tk, s: s, w: weight[tk], ks: kinds[tk]})
	}
	// 分数相同时按词面排序，保证同一份语料两次调用结果一致——
	// map 遍历顺序随机，不排这一层会让「同一个查询两次结果不同」。
	sort.Slice(all, func(i, j int) bool {
		if all[i].s != all[j].s {
			return all[i].s > all[j].s
		}
		return all[i].tok < all[j].tok
	})
	if limit > 0 && len(all) > limit {
		all = all[:limit]
	}
	out := make([]Neighbor, 0, len(all))
	for _, e := range all {
		// 一个词同时有两条边时只回一条，Kind 取共现优先——
		// 共现是「我们这里确实见过它俩在一起」，比语义推断更硬。
		kind := KindSemantic
		for _, k := range e.ks {
			if k == KindCooccur {
				kind = KindCooccur
				break
			}
		}
		out = append(out, Neighbor{Word: e.tok, Weight: e.w, Kind: kind})
	}
	return out
}

// cooccurNeighbors 从倒排表现算共现邻居。
//
// # 算法
//
// 取该词的倒排列表（含它的文档），对每篇统计「同篇出现的其他词」，
// 每次共现按两个词的 idf 乘积加权。
//
// # 成本
//
// df(w) × 每篇去重词数（实测 294）。线上实测量到的曲线：
//
//	df=4      0.1ms
//	df=75     2.4ms
//	df=2074   83ms
//	df=39011  1.3s
//
// 所以 MaxDF 不只是质量问题也是性能闸门：超过它直接不算。
// 那些词的邻居本来也全是样板词，算了没用。
func (g *Graph) cooccurNeighbors(tok Token, th Thresholds) []Neighbor {
	if g.opts.CooccurTopK <= 0 {
		return nil
	}
	df := g.corp.DocFreq(tok)
	if !g.eligible(df) || !eligibleWord(tok) {
		return nil
	}
	posts := g.corp.PostingsOf(tok)
	if len(posts) == 0 {
		return nil
	}
	// 上界：如果倒排列比 MaxDF 还长，说明它的邻居不会有区分度。
	if g.opts.MaxDF > 0 && len(posts) > g.opts.MaxDF {
		return nil
	}

	type acc struct {
		weight float64
		count  int
		// df 是这个候选词自己的文档频次，只在判断「碎片」时用得上：
		// 共现次数接近它自己的 df，说明它几乎只与查询词同篇出现。
		df int
		// last 记录这条记录最后一次被哪一篇更新过，用来代替
		// 「每篇一个 seen 表」：同一篇里重复出现的词只需比一次整数。
		// 三个 map（seen + idf + tally）压成一个，是这条热路径上
		// 最值钱的一次优化——实测占掉整个查询的一大半。
		last int32
	}
	// 候选词备忘：同一个词会在不同篇里反复出现，而每次 DocFreq 是一次
	// sync.Map 查询 + 一次 math.Log1p。实测 df=2000 的词要问 59 万次，
	// 不备忘就全花在这上面了。
	//
	// 用局部 map 而不是全局缓存：这张备忘的生命周期就是一次查询，
	// 全局化会引入失效问题（写入后 df 变了），而局部表天然正确。
	type cand struct {
		idf float64
		df  int
	}
	memo := make(map[Token]cand, 1024)
	lookup := func(tk Token) (cand, bool) {
		if v, ok := memo[tk]; ok {
			return v, v.idf > 0
		}
		dfw := g.corp.DocFreq(tk)
		if !g.neighborEligibleBasic(tk, dfw) {
			memo[tk] = cand{}
			return cand{}, false
		}
		v := cand{idf: g.idf(dfw), df: dfw}
		memo[tk] = v
		return v, v.idf > 0
	}
	selfIDF := g.idf(df)

	// 采样上限：最多扫 cooccurSample 篇。
	//
	// # 为什么必须有（实测 2026-12-09：整个 recall 卡死）
	//
	// 下面的循环对**每一篇**调 DocTokensOf(p.Addr)，把整篇词序列物化
	// 出来。一篇约 500 个 token，所以 df=18268 的词一次共现统计就是
	// 18268 × 500 ≈ 900 万次 token 物化——单次几秒到几十秒。
	//
	// 而 RelatedWordsFor 是 recall 的必经之路（每条命中都要联想词），
	// 于是「查一下记忆」变成几十秒。用户看到的现象是服务卡死。
	//
	// # 为什么采样是安全的
	//
	// 共现是个**比例**：词 A 和 B 一起出现的频率。前 2000 篇（倒排按
	// 时间/地址排序，不是按相关性挑的）对 14 万篇语料是有代表性的一批。
	// 采样后 count 按 total/sample 放大回去，保持它与候选词 df 的比值，
	// 碎片判定（isDependentMorphemeWith 拿 count 比 df）才不失效。
	//
	// # 已知代价
	//
	// 长尾词的共现次数会被估得比真实值粗（±5% 量级），排序在临界处
	// 可能差一两位。联想词本来就是「参考」而非精确结果。
	sample := th.CooccurSample
	if sample <= 0 {
		sample = defaultCooccurSample
	}
	scan := posts
	countScale := 1.0
	if len(scan) > sample {
		scan = scan[:sample]
		countScale = float64(len(posts)) / float64(sample)
	}

	tally := make(map[Token]*acc, 256)
	for gi, p := range scan {
		gen := int32(gi + 1)
		// 每篇去重：同一篇里出现多次不加倍，「共现」的语义是
		// 「一起出现过」，不是「一起出现了几次」。
		for _, tk := range g.corp.DocTokensOf(p.Addr) {
			if tk == tok {
				continue
			}
			a := tally[tk]
			if a != nil && a.last == gen {
				continue
			}
			c, ok := lookup(tk)
			if !ok {
				continue
			}
			w := selfIDF * c.idf
			if w <= 0 {
				continue
			}
			if a == nil {
				a = &acc{df: c.df}
				tally[tk] = a
			}
			a.last = gen
			a.weight += w
			a.count++
		}
	}

	type scored struct {
		tok Token
		w   float64
		c   int
		df  int
	}
	all := make([]scored, 0, len(tally))
	for tk, a := range tally {
		// 闸 3：切分碎片。记忆体 → 记忆 + 忆体，而 忆体 的 df 只有 3、
		// 这三篇全都含 记忆，于是它的 idf 高得离谱、共现占比还是 1.0——
		// 前两道闸看着它完全合法，只有形态+统计联合起来才认得出它是碎片。
		if isDependentMorphemeWith(tok, tk, int(float64(a.count)*countScale), a.df, th.MinIndependentLife, th.DependentRatio) {
			continue
		}
		all = append(all, scored{tok: tk, w: a.weight, c: a.count, df: a.df})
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
	// 碎片判定放在排序**之后**，只对够得着输出位的候选做。
	//
	// 这里是整条联想路径上最贵的一步（见 neighborEligibleBasic 的
	// 注释：单次约 64 篇 × 500 词）。放在前面意味着对 5 万个候选
	// 各做一次；放在这里只有前几十个。实测（2026-12-09）
	// 一次查询从 3 分 11 秒降到毫秒级。
	//
	// 多取一些候选再过滤：碎片被剔掉后要有替补，否则输出会缺位。
	n := g.opts.CooccurTopK
	if n <= 0 {
		n = len(all)
	}
	keep := make([]scored, 0, n)
	for _, c := range all {
		if g.isFragmentCandidate(c.tok, c.df, th) {
			continue
		}
		keep = append(keep, c)
		if len(keep) >= n {
			break
		}
	}
	all = keep
	out := make([]Neighbor, len(all))
	for i, s := range all {
		out[i] = Neighbor{Word: s.tok, Weight: float32(s.w), Kind: KindCooccur}
	}
	return out
}
