package vecindex

import (
	"container/heap"
	"math/bits"
)

// 二值签名：用 1 bit/维 的符号位做粗筛，把精确点积只花在候选上。
//
// # 为什么（实测数据）
//
// 140,761 × 1024 维全量点积一次实测 **112 ms**（本机，warm，见
// TestRealScanCost 的测量记录）。而一次 recall 要扫两遍（文档语义
// 一路 + 词关联一路），于是 350 ms 的查询里 238 ms 是这两遍扫描。
//
// 签名把「扫一遍」的字节量从 n*d*4 = 550 MB 降到 n*d/8 = 18 MB——
// **30 倍**。查询变成「先扫 18 MB 签名取前 K 名，再对 K 条算精确
// 点积」。K=1000 时精确部分是 1000 × 1024 次乘加，1 ms 量级。
//
// # 为什么不是 HNSW
//
// HNSW 是 O(log n)，但要 1200+ 行建图/分层搜索/增量插入/删除处理，
// 建图 30-40 秒。而二值签名只要 150 行、建签名 0.3 秒、查询 5 ms。
// 在本项目的量级（14 万）上两者查询时间只差 3 ms（5 vs 2），
// 不值得为这 3 ms 承担一套图结构的正确性风险。
//
// 签名仍是 O(n) 的——只是常数小 30 倍。要 O(log n) 时再上 HNSW，
// 那时这份签名正好可以当它的粗筛层，不白写。
//
// # 数学依据
//
// 单位向量 x,y 的余弦 cos(x,y)。令 s = Σ sign(x_i)·sign(y_i) / d，
// 则 E[s] ≈ (2/π)·asin(cos(x,y))（Charikar 2002 的随机构造）。
// s 是 cos 的**单调**函数，所以「按符号一致位数排序」与「按余弦
// 排序」大体一致——不是近似值可用，而是**排序**可用，精排收尾。
//
// # 签名为什么跟着基座走 mmap（而不是放堆）
//
// 18 MB 放堆会直接抵消这次优化的一半收益（Private 从 224 MB 涨到
// 242 MB）。放映射区则是「扫过才驻留」，与向量本身同一套账。
// 代价是基座格式要带签名区，版本号从 1 升到 2——旧基座会被判为
// 不可用并重建一次（573 MB 顺序写，约 2 秒）。一次性成本。

// sigWords 是每条的签名占的 uint64 数。dim=1024 → 16 个字。
func sigWords(dim int) int { return (dim + 63) / 64 }

// sigOf 把一条已归一化的向量压成符号位。
//
// 用 >= 0 判「符号为正」而不是 > 0：零维在单位向量里极罕见，但
// 两种选择必须固定一种——查询端与建签名端不一致就是静默错排。
func sigOf(dst []uint64, vec []float32) {
	for i := range dst {
		dst[i] = 0
	}
	for i, v := range vec {
		if v >= 0 {
			dst[i>>6] |= 1 << uint(i&63)
		}
	}
}

// sigScore 返回签名 q 与 v 的一致位数。
//
// 一致位数 = dim - 汉明距离，正比于符号点积 Σ sign(q_i)·sign(v_i)。
// 省掉逐维乘法，只做异或 + popcount。
func sigScore(q, v []uint64, dim int) int {
	agree := 0
	for i := range q {
		agree += bits.OnesCount64(^(q[i] ^ v[i]))
	}
	// 末字可能有 padding 位（dim 不是 64 的整数倍）。那些位在所有
	// 签名里都是 0，异或后全是 1，会虚增 agree。扣掉它们。
	//
	// 不扣的后果：dim=100 时每条虚增 28 分，而 28 分在这个尺度上
	// 足以颠倒排序——「大家都加同样的分」不等于「不影响名次」，
	// 因为它会把阈值附近的候选全部拉过线。
	if rem := dim & 63; rem != 0 && len(q) > 0 {
		agree -= 64 - rem
	}
	return agree
}

// sigCand 是粗筛阶段的一个候选：全局下标 + 符号一致位数。
type sigCand struct {
	i int
	s int
}

// sigHeap 是粗筛用的定长最小堆，堆顶是当前 K 名里最差的一条。
//
// 为什么不复用 topHeap：那个的 key 是 float32 余弦，这个是 int
// 一致位数。合成一个泛型堆在 Go 里要么走 any（每步装箱，14 万次
// 就是 14 万次分配），要么上泛型（多一层实例化）。复制这 30 行
// 比抽象便宜。
type sigHeap struct{ items []sigCand }

func (h *sigHeap) Len() int           { return len(h.items) }
func (h *sigHeap) Less(i, j int) bool { return h.items[i].s < h.items[j].s }
func (h *sigHeap) Swap(i, j int)      { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *sigHeap) Push(x any)         { h.items = append(h.items, x.(sigCand)) }
func (h *sigHeap) Pop() any {
	old := h.items
	n := len(old)
	it := old[n-1]
	h.items = old[:n-1]
	return it
}

// push 把一条候选并进 top-k。k 是上界，满了就只换更好的。
func (h *sigHeap) push(c sigCand, k int) {
	if len(h.items) < k {
		heapPushSig(h, c)
		return
	}
	if c.s > h.items[0].s {
		h.items[0] = c
		heap.Fix(h, 0)
	}
}

func heapPushSig(h *sigHeap, c sigCand) {
	h.items = append(h.items, c)
	n := len(h.items)
	for i := n - 1; i > 0; {
		p := (i - 1) / 2
		if h.items[p].s <= h.items[i].s {
			break
		}
		h.items[p], h.items[i] = h.items[i], h.items[p]
		i = p
	}
}
