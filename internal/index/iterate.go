package index

// 本文件补三只只读遍历接口，供「词关联图」使用。
//
// # 为什么不能复用 View()
//
// View() 会把整张倒排表（54 万词 × 平均 90 篇）和全部文档词表
// （4800 万词次）复制成 map[string]…。实测一次拷贝的临时内存
// 是索引本体的两倍以上，而词图只需要**顺序扫一遍**，不需要副本。
//
// 这三个方法都返回索引内部的不可变切片（写侧是「复制-改-发布」，
// 发布后的切片永不修改），调用方只能读，不得 append 或改元素。

// Posting 是倒排表里的一条：文档地址 + 词频。
type Posting struct {
	Addr string
	TF   int
}

// PostingsOf 返回某个词的倒排列表。
//
// 返回的切片不可变；词不存在时返回 nil。调用方遍历期间可以并发
// 写入（写侧发布新切片，旧切片仍然有效），这正是「不可变发布」的用处。
func (ix *Index) PostingsOf(tok Token) []Posting {
	if ix == nil {
		return nil
	}
	v, ok := ix.postings.Load(tok)
	if !ok {
		// mem 层没有这个词：它可能只存在于基座里（历史全量）。
		return ix.mergeBasePostings(tok, nil)
	}
	ps, _ := v.(*postingSlot)
	if ps == nil {
		return ix.mergeBasePostings(tok, nil)
	}
	pl := ps.list.Load()
	if pl == nil || len(pl.entries) == 0 {
		return ix.mergeBasePostings(tok, nil)
	}
	out := make([]Posting, len(pl.entries))
	for i, e := range pl.entries {
		out[i] = Posting{Addr: e.Addr, TF: e.TF}
	}
	// mem 层命中后仍要并上基座：这个词可能既有历史文档（在 base 上），
	// 又有新写入的文档（在 mem 里）。只返回 mem 会静默漏掉历史。
	return ix.mergeBasePostings(tok, out)
}

// mergeBasePostings 把基座里该词的倒排并进 mem 结果。
//
// mem 层里的地址优先（它可能是覆盖写：同一篇内容改了，新 tf 才对）。
func (ix *Index) mergeBasePostings(tok Token, mem []Posting) []Posting {
	d, done := ix.baseView()
	defer done()
	if d == nil {
		return mem
	}
	basePosts, ok := d.postsOf(tok)
	if !ok || len(basePosts) == 0 {
		return mem
	}
	if len(mem) == 0 {
		out := make([]Posting, 0, len(basePosts))
		for _, e := range basePosts {
			if _, dead := ix.tombstones.Load(e.Addr); dead {
				continue
			}
			out = append(out, Posting{Addr: e.Addr, TF: e.TF})
		}
		return out
	}
	seen := make(map[string]bool, len(mem))
	for _, p := range mem {
		seen[p.Addr] = true
	}
	out := mem
	for _, e := range basePosts {
		if seen[e.Addr] {
			continue
		}
		// 墓碑：这篇已从基座删除，不能因为 base 里还留着就复活。
		if _, dead := ix.tombstones.Load(e.Addr); dead {
			continue
		}
		out = append(out, Posting{Addr: e.Addr, TF: e.TF})
	}
	return out
}

// DocTokensOf 返回某篇文档的索引词序列（含重复，保持原顺序）。
//
// 想取「去重词表」的调用方自行去重——而需要 tf 的调用方拿重复序列更省。
func (ix *Index) DocTokensOf(addr string) []Token {
	if ix == nil {
		return nil
	}
	return ix.docTokensOf(addr)
}

// RangeDocs 遍历全部文档的 (addr, tokens)。
//
// fn 返回 false 提前结束。遍历顺序不保证稳定——它直接走 sync.Map 的
// Range，而 sync.Map 的顺序与插入历史有关。依赖顺序的调用方要自己排。
func (ix *Index) RangeDocs(fn func(addr string, tokens []Token) bool) {
	if ix == nil {
		return
	}
	seen := make(map[string]struct{}, 4096)
	ix.docTokens.Range(func(k, v any) bool {
		toks, _ := v.([]Token)
		seen[k.(string)] = struct{}{}
		return fn(k.(string), toks)
	})
	d, done := ix.baseView()
	defer done()
	if d == nil {
		return
	}
	// 基座里的文档：跳过 mem 已经覆盖的（同名地址以 mem 为准，
	// 因为它可能是内容改过的新版本）。
	for _, a := range d.allAddrs() {
		if _, dup := seen[a]; dup {
			continue
		}
		if _, dead := ix.tombstones.Load(a); dead {
			continue
		}
		if !fn(a, d.tokensOf(a)) {
			return
		}
	}
}

// DocFreq 返回某个词出现在多少篇里。词不存在返回 0。
//
// 词频（tf，出现总次数）与文档频次（df，出现在多少篇）是两回事：
// 一个词可以在同一篇里出现 500 次。共现图要的是 df——
// 它才是「这个词有多普遍」的度量。
func (ix *Index) DocFreq(tok Token) int {
	if ix == nil {
		return 0
	}
	mem := 0
	if v, ok := ix.postings.Load(tok); ok {
		if ps, _ := v.(*postingSlot); ps != nil {
			if pl := ps.list.Load(); pl != nil {
				mem = len(pl.entries)
			}
		}
	}
	d, done := ix.baseView()
	defer done()
	if d == nil {
		return mem
	}
	// 快速路径：mem 里没有这个词、也没立过墓碑时，df 就是文件里的计数。
	//
	// 这是 DocFreq 的绝大多数调用——IsRealWord / 碎片检测 / 共现图预热
	// 都在对每个候选词问「这个词有多常见」。早期版本无条件走 postsOf
	// 物化整张倒排（每条还复制一个约 79 字节的地址），df=18268 的词
	// 一次分配 1.9 MB。实测（2026-12-09）一个单词查询因此要 37 秒：
	//
	//	DIAG-T search done in 36.96s (hits=12)   ← 全耗在这里
	//	DIAG-T foldHits done in 86ms
	//
	// 磁盘上一次 df 只需要读一个 u32，见 diskIndex.postCount。
	if mem == 0 && ix.tombDocs.Load() == 0 {
		if n, ok := d.postCount(tok); ok {
			return n
		}
		return 0
	}
	basePosts, ok := d.postsOf(tok)
	if !ok || len(basePosts) == 0 {
		return mem
	}
	if mem == 0 {
		n := 0
		for _, e := range basePosts {
			if _, dead := ix.tombstones.Load(e.Addr); dead {
				continue
			}
			n++
		}
		return n
	}
	// 两边都有：要减去重复的地址（同一篇既在 base 又在 mem = 被覆盖写过）。
	seen := make(map[string]struct{}, mem)
	if v, ok := ix.postings.Load(tok); ok {
		if ps, _ := v.(*postingSlot); ps != nil {
			if pl := ps.list.Load(); pl != nil {
				for _, e := range pl.entries {
					seen[e.Addr] = struct{}{}
				}
			}
		}
	}
	n := mem
	for _, e := range basePosts {
		if _, dup := seen[e.Addr]; dup {
			continue
		}
		if _, dead := ix.tombstones.Load(e.Addr); dead {
			continue
		}
		n++
	}
	return n
}
