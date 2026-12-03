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
		return nil
	}
	ps, _ := v.(*postingSlot)
	if ps == nil {
		return nil
	}
	pl := ps.list.Load()
	if pl == nil || len(pl.entries) == 0 {
		return nil
	}
	out := make([]Posting, len(pl.entries))
	for i, e := range pl.entries {
		out[i] = Posting{Addr: e.Addr, TF: e.TF}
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
	ix.docTokens.Range(func(k, v any) bool {
		toks, _ := v.([]Token)
		return fn(k.(string), toks)
	})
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
	v, ok := ix.postings.Load(tok)
	if !ok {
		return 0
	}
	ps, _ := v.(*postingSlot)
	if ps == nil {
		return 0
	}
	pl := ps.list.Load()
	if pl == nil {
		return 0
	}
	return len(pl.entries)
}
