package wordgraph

import (
	"context"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Warm 在冷启动时把所有合格词的共现邻居预先算好。
//
// # 为什么必须预热
//
// 惰性算一个词的共现邻居要遍历它的倒排列再回查每篇的词表：
// 实测 df=23 要 40ms，df=209 要 63ms，df=1999 要 306ms。
// 而一次 recall 可能命中五六个词——把它们都惰性算出来就是
// 一秒以上，比 recall 本身还贵。这不是「读取时把邻居带出」，
// 这是把 recall 变成两倍的慢查询。
//
// 预热之后查询是 O(1) 的表查找，实测 100 次 1 微秒。
//
// # 成本
//
// 所有合格词的倒排列长度之和 ≈ 全库「文档×不同词」对数
// （实测 84023 × 294 ≈ 2470 万），每条再乘每篇不同词数 294。
// 所以总工作量约 73 亿次比较，单线程约 6 分钟；按核数并行后
// 是这个数除以 worker 数。这正是「与建索引同量级」的来源。
//
// # 为什么这里只预热共现、不预热语义
//
// 语义邻居要拿词向量去搜全部文档向量（7.2 万条 × 1024 维），
// 每词约 40ms，与 df 无关。语义候选词哪怕只有 3.5 万个，
// 也是 1400 秒——预热它会把冷启动从分钟级推到半小时级。
// 所以语义边保持惰性 + 缓存：第一个查它的会话付 40ms，
// 之后命中缓存是 0。
func (g *Graph) Warm(ctx context.Context, workers int) (WarmStats, error) {
	start := time.Now()
	if workers <= 0 {
		workers = 1
	}
	if workers > 64 {
		workers = 64
	}
	// 预热用当前生效的门槛：热表一旦算出就固定下来，
	// 后来改门槛只影响惰性算的那些词（下次写入后整代失效）。
	th := g.Thresholds()

	// 收集合格词。一次遍历 54 万词表很快（约 0.1s），
	// 不值得为它加复杂的在线发现逻辑。
	type job struct {
		tok Token
		df  int
	}
	var jobs []job
	seen := make(map[Token]bool, 4096)
	// 用倒排表枚举词是唯一可行的办法：Corpus 没有「列出所有词」。
	// 这里借 RangeDocs 收集，再对每个词算 DocFreq。
	var words []Token
	seenTok := make(map[Token]bool, 600000)
	g.corp.(interface {
		RangeDocs(func(addr string, tokens []Token) bool)
	}).RangeDocs(func(_ string, toks []Token) bool {
		for _, tk := range toks {
			if seenTok[tk] {
				continue
			}
			seenTok[tk] = true
			words = append(words, tk)
		}
		return true
	})
	for _, tk := range words {
		df := g.corp.DocFreq(tk)
		if !g.eligible(df) {
			continue
		}
		jobs = append(jobs, job{tok: tk, df: df})
	}
	_ = seen

	stats := WarmStats{Words: len(jobs)}
	if len(jobs) == 0 {
		return stats, nil
	}

	// 按 df 降序：大任务先跑，尾部小任务自然填满收尾，
	// 比升序少一段「一个大词单独跑」的尾巴。
	sort.Slice(jobs, func(i, j int) bool {
		if jobs[i].df != jobs[j].df {
			return jobs[i].df > jobs[j].df
		}
		return jobs[i].tok < jobs[j].tok
	})

	type result struct {
		tok Token
		nb  []Neighbor
	}
	out := make([]result, len(jobs))

	work := make(chan int, workers*4)
	var wg sync.WaitGroup
	var done atomic.Int64
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range work {
				if ctx.Err() != nil {
					return
				}
				nb := g.cooccurNeighbors(jobs[idx].tok, th)
				// 顺手落盘：下次启动同一批词直接读，不必再花几分钟。
				if len(nb) > 0 {
					g.disk.Put(jobs[idx].tok, nb)
				}
				out[idx] = result{tok: jobs[idx].tok, nb: nb}
				done.Add(1)
			}
		}()
	}
feed:
	for i := range jobs {
		select {
		case <-ctx.Done():
			break feed
		case work <- i:
		}
	}
	close(work)
	wg.Wait()
	if ctx.Err() != nil {
		return stats, ctx.Err()
	}

	// 整表一次发布：读者拿到的永远是一份完整表，不会看到「预热到一半」。
	// 用 atomic.Pointer 而不是加锁替换，是为了让并发查询零阻塞。
	table := make(map[Token][]Neighbor, len(out))
	for _, r := range out {
		if len(r.nb) > 0 {
			table[r.tok] = r.nb
		}
	}
	g.warm.Store(&table)
	if g.cache != nil {
		g.cache.clear()
	}

	stats.Edges = 0
	for _, nb := range table {
		stats.Edges += len(nb)
	}
	stats.Took = time.Since(start)
	return stats, nil
}

// WarmStats 描述一次预热的结果。
type WarmStats struct {
	Words int           // 参与预热的词数
	Edges int           // 生成的邻居条目总数
	Took  time.Duration // 耗时
}

// warmed 返回预热表里一个词的邻居。
func (g *Graph) warmed(tok Token) ([]Neighbor, bool) {
	p := g.warm.Load()
	if p == nil {
		return nil, false
	}
	nb, ok := (*p)[tok]
	return nb, ok
}

// WarmedWords 返回预热表里的词数。0 表示还没预热或预热未完成。
func (g *Graph) WarmedWords() int {
	p := g.warm.Load()
	if p == nil {
		return 0
	}
	return len(*p)
}

// Warming 报告预热是否正在进行中。
func (g *Graph) Warming() bool { return g.warming.Load() }

// MarkWarming 由调用方在开始预热前调用，结束后清掉。
//
// 状态放在图上而不是服务端：预热是图自己的生命周期，
// 而状态区读的是同一个对象。
func (g *Graph) MarkWarming(v bool) { g.warming.Store(v) }
