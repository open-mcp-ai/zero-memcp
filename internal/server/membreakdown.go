package server

import (
	"fmt"
	"os"
	"runtime"
	"runtime/pprof"
	"strings"
)

// memBreakdown 报出堆的实际占用，按「谁持有」拆开。
//
// 为什么要有它：2026-12-08 实测正式实例常驻 14.18 GB，而按数据量估算只有
// 3.4 GB——140048 篇 × 平均 495 个 token 的 docTokens 切片、3578 万条倒排、
// 547 MB 向量、197 MB 正文缓存。差四倍，仓库里却一处内存诊断都没有
// （grep runtime.MemStats 全仓为空），于是只能靠猜，而猜不出一个结论。
//
// 全部用 HeapAlloc 算账，不用 HeapInuse：
//
//	HeapAlloc 是「活对象占了多少」，是「谁在持有」的答案；
//	HeapInuse 含尚未归还的空闲 span，它反映的是 GC 尚未回收，
//	拿它归因会把账算到最后一个分配者头上。
func (s *Server) memBreakdown() string {
	// 先 GC 再读：不 GC 的话 HeapAlloc 含垃圾，而「刚索引完 14 万篇」
	// 的垃圾可能有几个 GB——那会把结论带偏。
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)

	mb := func(b int64) string { return fmt.Sprintf("%.0fMB", float64(b)/(1<<20)) }
	// 全部分项，缺一项就会把账算错。
	//
	// 特别要区分 HeapAlloc 与 HeapInuse：
	//   HeapAlloc = 活对象的字节数（「谁在持有」）
	//   HeapInuse = 已分配 span 的字节数（含尚未归还的碎片）
	//   HeapIdle  = 还给 OS 之前的空闲 span
	// 只报 HeapAlloc 会把「GC 没归还」误读成「有人持有」。
	lines := []string{
		fmt.Sprintf("heap: alloc %s, inuse %s, idle %s, released %s, sys %s",
			mb(int64(m.HeapAlloc)), mb(int64(m.HeapInuse)), mb(int64(m.HeapIdle)),
			mb(int64(m.HeapReleased)), mb(int64(m.Sys))),
		fmt.Sprintf("  stacks %s, mspan %s, gc %s, other %s, objs %d, goroutines %d",
			mb(int64(m.StackInuse)), mb(int64(m.MSpanInuse)), mb(int64(m.GCSys)),
			mb(int64(m.OtherSys)), m.HeapObjects, runtime.NumGoroutine()),
	}

	if ix := s.idxNow(); ix != nil {
		r := ix.MemReport()
		lines = append(lines, fmt.Sprintf(
			"  index: %s (%d docs, %d terms, %d tokens, %d postings)",
			mb(r.Bytes), r.Docs, r.Terms, r.DocTokens, r.Postings))
	}

	lines = append(lines, "  "+s.baseLine())
	lines = append(lines, "  semantic: "+s.semanticMemLine())
	lines = append(lines, fmt.Sprintf("  trees: %d blocks", len(s.allIndexableBlocks())))

	// 顺手把堆剖析写盘。
	//
	// 上面那几行只能报「我算得到的东西」，而 2026-12-08 实测 heap 11910MB
	// 与算到的 2.6 GB 之间差了 9.3 GB——那部分不在任何一个我能口头归因的
	// 结构里，必须看调用栈才知道是谁分配的。
	//
	// 写文件而不是开 /debug/pprof HTTP 端点：本服务监听 0.0.0.0，
	// 堆里含全部记忆正文，端口开出去等于把库给别人。
	if s.heapProfilePath != "" {
		if err := s.writeHeapProfile(s.heapProfilePath); err != nil {
			lines = append(lines, "  heap profile: "+err.Error())
		} else {
			lines = append(lines, "  heap profile: "+s.heapProfilePath)
		}
	}
	return strings.Join(lines, "\n")
}

// writeHeapProfile 把当前堆写成 pprof 文件。
func (s *Server) writeHeapProfile(path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	// 0 是 debug 级别：要二进制格式，不是人读的文本。
	return pprof.Lookup("heap").WriteTo(f, 0)
}

// semanticMemLine 报向量表的字节占用。
//
// 每条 = dim × 4 字节（float32）+ id 字符串（平均 79B，实测自
// index-data.bin 的地址表）+ 每块 512 条的切片头摊薄。
// 不遍历全表：向量表是分块的，遍历一次要摸到几百万个槽位，
// 而它的结构规整到可以直接算——条数 × 维度 × 4 就是下界，
// id 字符串另算。
// baseLine 报告只读基座的挂载状态。
//
// 为什么要专门报这一行：两层索引里「mem 层是 0」有两种完全不同的
// 含义——「基座扛着全部 14 万篇」（正常）和「基座没挂上、mem 也被
// 清空了」（检索全空）。从外面看两者都是 mem=0，而症状一个是正常
// 一个是「recall 永远 no matches」。报出基座篇数才能当场分开。
func (s *Server) baseLine() string {
	ix := s.idxNow()
	if ix == nil {
		return "base: (no index)"
	}
	d, t := ix.BaseCounts()
	// 借用数必须报：它长期不为 0 就意味着「有人借了没还」，而下一次
	// 换基座会因此等满 30 秒然后泄漏映射（见 index.swapBase 的注释）。
	return fmt.Sprintf("base: %d docs, %d terms (mmap), %d reader(s) in flight", d, t, ix.BaseReaders())
}

func (s *Server) semanticMemLine() string {
	snap := s.semantic.getActive()
	if snap == nil || snap.idx == nil {
		return "none"
	}
	n := snap.idx.Len()
	dim := snap.idx.Dim()
	// 向量本体不再进堆（见 vecindex/mmapfile.go）：它们在
	// vecbase.bin 里被映射着，占用的是文件页缓存而不是 Go 堆。
	//
	// 这里只报**真正常驻堆**的那部分：id 字符串与 idMap 条目。
	// 早先按 n*dim*4 报 566 MB，那个数字在改成 mmap 之后就不再是
	// 「内存占用」，留着会让人以为优化没生效。
	heap := int64(n) * (79 + 16 + 48)
	mapped := int64(n) * int64(dim) * 4
	return fmt.Sprintf("%.0fMB heap + %.0fMB mmap (%d vectors, dim=%d)",
		float64(heap)/(1<<20), float64(mapped)/(1<<20), n, dim)
}
