// Package vecindex 维护纯内存的向量表与紧凑落盘。
//
// 为什么用暴力全扫不用 HNSW：实测 10,000 条向量 512 维，
// 纯循环点积 7.8 毫秒。HNSW 能快到 1 毫秒，但代价是几百行图索引
// 代码、调参、重建复杂度、以及最坏的——近似丢召回。对记忆检索来说，
// 漏掉 1729 就是整场失败。为省 7 毫秒不值得。
package vecindex

import (
	"container/heap"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// warnf 是内部告警出口。默认打到 stderr；测试里可以替换成收集器。
//
// 为什么不是直接 fmt.Fprintf(os.Stderr, ...)：这个包会被命令行与测试
// 同时使用，直接写死 stderr 会让「跳过了一个分片」这种信息在库的使用者
// 那里无处可去。
var warnf = func(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}

const (
	magic   = uint32(0x5a4d5643) // "ZMVC" (Zero-Mem Vector Cache)
	version = 1
)

// Dim 是 LaBSE 的输出维度。
// 为什么不是常量 512：bge-small-zh 是 512，LaBSE 是 768。
// 维度属于模型，不属于索引——所以它是 Index 的字段，由 Open 时
// 从模型实测得出，manifest 里记录，载入时校验一致才接受。
const Dim = 768

// vecBytes 依赖运行时维度，用函数表达。
func vecBytes(dim int) int64 { return int64(dim) * 4 }

// Hit 是一条检索命中。
type Hit struct {
	ID    string  // 块的完整 ID，形如 project@branch/path
	Score float32 // 内积（向量已 L2 归一化，即为余弦相似度）
}

// Index 是纯内存的向量表。
//
// 一把锁贯穿全部读写：vecs 是扁平连续数组，读侧一次 RLock 扫到底，
// 写侧一次 Lock 改完 ids/vecs/idMap 三样。任何「先取快照再释放锁」
// 的写法都会在并发 Add 时把下标和 ID 对错——那不是优化，是 bug。
// vecBlock 是一块向量存储。
//
// 一块之内 ids/vecs 连续存放，保留扁平数组的缓存局部性——
// Search 是逐条点积，跨块跳转只在块边界发生（21827 条 / 512 = 43 次）。
type vecBlock struct {
	ids  []string
	vecs []float32 // 长 n*dim
	// n 用原子发布。
	//
	// 它是「这一块里已经写了几个槽位」的边界，而 Search / entriesForShard
	// 会读它。裸 int 与写者的 ++ 构成 data race（-race 必红），而且读者
	// 可能读到「新长度 + 旧容量」的组合，让越界守卫失去意义。
	n atomic.Int64
}

// vecBlockCap 是每块容纳的向量数。取 512 是因为它同时满足两件事：
// 复制一块的代价小（512 × 1024 × 4B = 2MB），块数也少（43 块）。
const vecBlockCap = 512

// Index 是纯内存的向量表。
//
// # 为什么没有锁
//
// 三条发布纪律，合起来保证读者永远看到一致状态：
//
//  1. blocks 用 atomic.Pointer 发布**不可变**的块列表。列表本身很短，
//     复制它是微秒级。
//
//  2. count 用 atomic.Int64 发布「有效条数」。追加时，写手先往
//     下标 >= count 的槽位写数据，**再** count.Store(n+1)。
//     读者只读 [0, count)，永远碰不到正在被写的那一槽；
//     原子写的 happens-before 保证读者能看到数据。
//
//  3. 更新**已存在**的向量（同 id 重算）不能就地改——那块可能正被
//     Search 扫描。此时复制整块、改副本、换进块列表。
//     这只发生在「文档内容变了要重算」，是低频动作。
//
// 早先这里是一把 RWMutex 包住 ids/vecs/idMap 三样：Search 与 Add
// 互相挡路，而 Add 的调用方（语义索引重建）还可能在做网络推理。
type Index struct {
	dim int // 本索引的向量维度，Add/Search 时强校验
	// blocks 是不可变的块列表快照。
	blocks atomic.Pointer[[]*vecBlock]
	// count 是已发布的槽位数（含墓碑）。
	count atomic.Int64
	// live 是其中仍然有效的条数（读侧看这个）。
	//
	// 删除不搬动数组（块是扁平 ids/vecs，搬动等于和并发 Search 抢内存），
	// 只把槽位打成墓碑：ids[si] = ""、向量清零。count 与 live 的差额
	// 就是墓碑数。
	live atomic.Int64
	// idMap 是 id -> 全局下标。每 key 独立，用 sync.Map。
	idMap sync.Map

	// 分片成员表与待写集合都按 key 独立，用 sync.Map——这是项目门禁
	// 允许的形状（internal/guard：Mutex 一律禁用，因为它一旦与
	// 磁盘/网络等待混在一起就是死锁来源）。
	//
	// 为什么还要成员表：光有「哪些分片待写」不够。写一个分片需要它的
	// 全部成员，而旧写法为了找成员要遍历整个索引（本机 39,672 条），
	// 于是「只写一个几 KB 的文件」仍然要付出一次全表扫描——那正是
	// 增量写要消掉的成本。
	//
	// shardIDs: 分片键 → *shardMember（存的是不可变副本，见 addShardID）。
	//
	// 存指针而不是裸 slice：sync.Map 的 CompareAndSwap 用 == 比较旧值，
	// 而 slice 不可比较，直接存 slice 会在 CAS 那一刻 panic。
	shardIDs sync.Map
	// dirty: 分片键 → 占位，Save 只重写这些。
	dirty sync.Map
	// shardCountN / dirtyN 是上面两张表的条目数。
	//
	// sync.Map 自己没有 Len()，而「有没有待写分片」是一个热路径判断
	// （每次 flush 都问）。逐个 Range 去数等于把判断变成全表扫描，
	// 所以维护一个原子计数。
	shardCountN atomic.Int64
	dirtyN      atomic.Int64
	// fullWrite 表示下一次 Save 要写全部分片：首次落盘或旧格式迁移时成立。
	fullWrite atomic.Bool
}

func New(dim int) *Index {
	ix := &Index{
		dim:      dim,
		shardIDs: sync.Map{},
		dirty:    sync.Map{},
	}
	// 新建的索引第一次落盘必须写全量。
	//
	// 这一行是原子的，容易被漏（重构字段时漏过一次）：漏掉之后
	// fullWrite 为 false、dirty 为空，第一次 Save 什么都不写，
	// 于是「建好索引、保存、重启」之后向量全没了，而日志一切正常。
	ix.fullWrite.Store(true)
	empty := []*vecBlock{}
	ix.blocks.Store(&empty)
	return ix
}

// registerShard 登记一个新 id 属于哪个分片，并把它标记为待写。
//
// 只在「首次见到这个 id」时调用：更新已有向量不改变分片成员。
func (ix *Index) registerShard(id string) {
	key, ok := shardKeyFor(id)
	if !ok {
		return
	}
	ix.addShardID(key, id)
	ix.markDirtyKey(key)
}

// addShardID 往某个分片的成员表里追加一条。
//
// 存的是**不可变副本**：append 之后整体 Store 回去，而不是原地改
// 那个被读者拿走的 slice。否则读者一边 range 成员、写者一边 append，
// 就是经典的「边遍历边扩容」——读到的可能是半新半旧的 slice header。
//
// 追加是单写者操作（Add/Delete 由同一个调用方串行），所以这里不需要
// CAS 循环；即便真有两个写者，最坏结果是丢掉一次追加，而 markDirty
// 仍会让那个分片被重写，成员会在下一次 Add 时补回。
func (ix *Index) addShardID(key, id string) {
	for {
		cur, loaded := ix.shardIDs.Load(key)
		if !loaded {
			next := &shardMember{ids: []string{id}}
			if _, dup := ix.shardIDs.LoadOrStore(key, next); !dup {
				ix.shardCountN.Add(1)
				return
			}
			continue
		}
		old := cur.(*shardMember).ids
		next := &shardMember{ids: make([]string, len(old)+1)}
		copy(next.ids, old)
		next.ids[len(old)] = id
		if ix.shardIDs.CompareAndSwap(key, cur, next) {
			return
		}
	}
}

// shardMember 是某个分片的成员 id 列表。
//
// 包一层指针类型只为一件事：sync.Map 的 CAS 要求旧值可比较。
// ids 一旦发布就不再改动——增删都是「造新副本再换上去」。
type shardMember struct {
	ids []string
}

// unregisterShard 把一条 id 从它的分片成员表里摘掉，并把该分片标记为待写——
// 下一次 Save 重写这个分片时，那条就不再出现，删除由此传播到磁盘。
func (ix *Index) unregisterShard(id string) {
	key, ok := shardKeyFor(id)
	if !ok {
		return
	}
	for {
		cur, loaded := ix.shardIDs.Load(key)
		if !loaded {
			break
		}
		old := cur.(*shardMember).ids
		next := make([]string, 0, len(old))
		for _, v := range old {
			if v != id {
				next = append(next, v)
			}
		}
		if len(next) == len(old) {
			break // 本来就不在里面
		}
		if len(next) == 0 {
			if ix.shardIDs.CompareAndDelete(key, cur) {
				ix.shardCountN.Add(-1)
			}
			break
		}
		if ix.shardIDs.CompareAndSwap(key, cur, &shardMember{ids: next}) {
			break
		}
	}
	ix.markDirtyKey(key)
}

// markDirty 只标记待写（更新已有向量时用）。
func (ix *Index) markDirty(id string) {
	key, ok := shardKeyFor(id)
	if !ok {
		return
	}
	ix.markDirtyKey(key)
}

// markDirtyKey 标记一个分片键为待写。
func (ix *Index) markDirtyKey(key string) {
	if _, loaded := ix.dirty.LoadOrStore(key, struct{}{}); !loaded {
		ix.dirtyN.Add(1)
	}
}

// dirtyShards 返回要写的分片键。fullWrite 时为全部分片。
//
// **不清空待写集合**：清空必须发生在写盘成功之后，否则一次写失败
// （磁盘满、权限、断电）就让这些改动永久失去「待落盘」的身份，
// 直到下一次全量重建。这是旧版本的真实缺陷。
func (ix *Index) dirtyShards() (keys []string, all bool) {
	if ix.fullWrite.Load() {
		keys = make([]string, 0, ix.shardCountN.Load())
		ix.shardIDs.Range(func(k, _ any) bool {
			keys = append(keys, k.(string))
			return true
		})
		sort.Strings(keys)
		return keys, true
	}
	keys = make([]string, 0, ix.dirtyN.Load())
	ix.dirty.Range(func(k, _ any) bool {
		keys = append(keys, k.(string))
		return true
	})
	sort.Strings(keys)
	return keys, false
}

// clearDirty 在写盘成功之后调用。
func (ix *Index) clearDirty(keys []string, all bool) {
	if all {
		ix.fullWrite.Store(false)
	}
	for _, k := range keys {
		if _, loaded := ix.dirty.LoadAndDelete(k); loaded {
			ix.dirtyN.Add(-1)
		}
	}
}

// HasDirty 报告是否有待落盘的改动。
//
// 调用方据此跳过整轮 Save——包括那次「复制整张指纹表」的开销。
func (ix *Index) HasDirty() bool {
	return ix.fullWrite.Load() || ix.dirtyN.Load() > 0
}

// shardMembers 返回某个分片的成员 id 副本。
func (ix *Index) shardMembers(key string) []string {
	v, ok := ix.shardIDs.Load(key)
	if !ok {
		return nil
	}
	ids := v.(*shardMember).ids
	out := make([]string, len(ids))
	copy(out, ids)
	return out
}

// seedShards 在载入完成后按现有条目重建成员表（Load 路径用）。
func (ix *Index) seedShards() {
	blocks := ix.loadBlocks()
	n := int(ix.count.Load())
	// 载入期是单线程的，但沿用同一个追加函数，免得两条路径的形状分叉。
	for i := 0; i < n; i++ {
		bi, si := locate(i)
		if bi >= len(blocks) || si >= int(blocks[bi].n.Load()) || si >= len(blocks[bi].ids) {
			break
		}
		id := blocks[bi].ids[si]
		if id == "" {
			continue // 墓碑
		}
		key, ok := shardKeyFor(id)
		if !ok {
			continue
		}
		ix.addShardID(key, id)
	}
}

// Dim 返回本索引的向量维度。
func (ix *Index) Dim() int { return ix.dim }

// Len 返回当前有效（未被删除）的向量数。
func (ix *Index) Len() int { return int(ix.live.Load()) }

func (ix *Index) loadBlocks() []*vecBlock {
	if p := ix.blocks.Load(); p != nil {
		return *p
	}
	return nil
}

func (ix *Index) storeBlocks(b []*vecBlock) { ix.blocks.Store(&b) }

// locate 把全局下标换算成 (块号, 块内偏移)。
func locate(idx int) (int, int) { return idx / vecBlockCap, idx % vecBlockCap }

// Add 追加或更新一条向量。vec 必须长 Dim 且已 L2 归一化。
func (ix *Index) Add(id string, vec []float32) error {
	dim := ix.dim
	if len(vec) != dim {
		return fmt.Errorf("vector dim mismatch: got %d, want %d", len(vec), dim)
	}

	// 已存在 → 更新。复制那一块、改副本、换进块列表。
	if v, ok := ix.idMap.Load(id); ok {
		idx, _ := v.(int)
		bi, si := locate(idx)
		blocks := ix.loadBlocks()
		if bi < len(blocks) {
			old := blocks[bi]
			clone := &vecBlock{
				ids:  make([]string, len(old.ids)),
				vecs: make([]float32, len(old.vecs)),
			}
			// n 必须用 Store 单独赋值：atomic.Int64 内含 noCopy，
			// 写进结构体字面量等于复制一个「正在被并发读的」原子量。
			clone.n.Store(old.n.Load())
			copy(clone.ids, old.ids)
			copy(clone.vecs, old.vecs)
			if si < int(clone.n.Load()) && (si+1)*dim <= len(clone.vecs) {
				copy(clone.vecs[si*dim:(si+1)*dim], vec)
				next := make([]*vecBlock, len(blocks))
				copy(next, blocks)
				next[bi] = clone
				ix.storeBlocks(next)
			} else {
				// 不静默成功：调用方会以为向量更新了，而 VectorOf 还
				// 返回旧值——「报告成功但没做」是最难查的一类。
				return fmt.Errorf("update %s: slot %d out of range (block n=%d)", id, si, clone.n.Load())
			}
		}
		ix.markDirty(id)
		return nil
	}

	// 新增：在 count 之外写数据，最后发布 count。
	n := int(ix.count.Load())
	bi, si := locate(n)
	blocks := ix.loadBlocks()

	block := &vecBlock{}
	if bi < len(blocks) && int(blocks[bi].n.Load()) < vecBlockCap && blocks[bi].ids != nil {
		block = blocks[bi]
	} else {
		// 新建块时**一次性预分配满容量**，此后写入只改槽位、永不 append。
		//
		// 原来这里 append 扩 ids/vecs ——那是在改一个已经被发布出去的
		// slice header，而 Search 正在同一块上读 vecs。读者可能拿到
		// 「旧指针 + 新长度」，越界守卫于是形同虚设。
		block = &vecBlock{
			ids:  make([]string, vecBlockCap),
			vecs: make([]float32, vecBlockCap*dim),
		}
		next := make([]*vecBlock, len(blocks), len(blocks)+1)
		copy(next, blocks)
		next = append(next, block)
		ix.storeBlocks(next)
	}

	block.ids[si] = id
	copy(block.vecs[si*dim:(si+1)*dim], vec)
	if int64(si+1) > block.n.Load() {
		block.n.Store(int64(si + 1))
	}
	ix.idMap.Store(id, n)
	ix.count.Store(int64(n + 1))
	ix.live.Add(1)
	ix.registerShard(id)
	return nil
}

// Delete 把一条向量移出索引。返回之前是否在。
//
// 为什么用墓碑而不是立刻搬数组：blocks 是扁平的 ids/vecs，搬动要复制
// 整块并让所有下标失效——而 Search 可能正在扫那一块。墓碑只改一个槽位：
// 复制该块、换进块列表，读者看到的仍是完整一致的旧块或新块。
//
// 墓碑会从三处消失：Search 跳过、SaveRev 不写出、Compact 时被挤掉。
func (ix *Index) Delete(id string) bool {
	v, ok := ix.idMap.Load(id)
	if !ok {
		return false
	}
	idx, _ := v.(int)
	bi, si := locate(idx)
	blocks := ix.loadBlocks()
	if bi >= len(blocks) {
		return false
	}
	old := blocks[bi]
	if si >= int(old.n.Load()) || si >= len(old.ids) || old.ids[si] != id {
		return false
	}
	clone := &vecBlock{
		ids:  make([]string, len(old.ids)),
		vecs: make([]float32, len(old.vecs)),
	}
	clone.n.Store(old.n.Load()) // 同上：原子量不能随结构体字面量复制
	copy(clone.ids, old.ids)
	copy(clone.vecs, old.vecs)
	clone.ids[si] = ""
	base := si * ix.dim
	for d := 0; d < ix.dim && base+d < len(clone.vecs); d++ {
		clone.vecs[base+d] = 0
	}
	next := make([]*vecBlock, len(blocks))
	copy(next, blocks)
	next[bi] = clone
	ix.storeBlocks(next)

	ix.idMap.Delete(id)
	ix.live.Add(-1)
	ix.unregisterShard(id)
	return true
}

// Compact 重排数组，挤掉所有墓碑，返回被挤掉的条数。
//
// **调用方必须保证此刻没有并发 Add/Delete/Search**：它重建 idMap，任何
// 并发写入都会落进旧下标或直接丢失。索引维护在构建完成的静止点调它，
// 那是唯一安全的时刻。
func (ix *Index) Compact() (removed int) {
	blocks := ix.loadBlocks()
	before := int(ix.count.Load())
	dim := ix.dim
	ids := make([]string, 0, int(ix.live.Load()))
	vecs := make([]float32, 0, int(ix.live.Load())*dim)
	for _, b := range blocks {
		for i := 0; i < int(b.n.Load()); i++ {
			if i >= len(b.ids) || b.ids[i] == "" {
				continue
			}
			ids = append(ids, b.ids[i])
			lo := i * dim
			hi := lo + dim
			if hi > len(b.vecs) {
				hi = len(b.vecs)
			}
			vecs = append(vecs, b.vecs[lo:hi]...)
			for len(vecs) < len(ids)*dim {
				vecs = append(vecs, 0)
			}
		}
	}
	ix.loadFrom(ids, vecs)
	return before - len(ids)
}

// RangeIDs 遍历所有现存 id。返回 false 可提前结束。
//
// 用于「索引里有、库里没有」的差集计算：调用方拿它跟当前切片集合比对。
func (ix *Index) RangeIDs(fn func(id string) bool) {
	blocks := ix.loadBlocks()
	n := int(ix.count.Load())
	for i := 0; i < n; i++ {
		bi, si := locate(i)
		if bi >= len(blocks) || si >= int(blocks[bi].n.Load()) || si >= len(blocks[bi].ids) {
			break
		}
		id := blocks[bi].ids[si]
		if id == "" {
			continue
		}
		if !fn(id) {
			return
		}
	}
}

// Tombstones 返回墓碑数（诊断用）。
func (ix *Index) Tombstones() int {
	return int(ix.count.Load() - ix.live.Load())
}

// Has 判断某条 ID 是否已在索引里（增量更新时据此跳过重算）。
func (ix *Index) Has(id string) bool {
	_, ok := ix.idMap.Load(id)
	return ok
}

// VectorOf 返回某条 ID 的向量副本；不存在返回 nil。
//
// 返回副本而不是内部切片：那块之后可能被复制替换。
func (ix *Index) VectorOf(id string) []float32 {
	v, ok := ix.idMap.Load(id)
	if !ok {
		return nil
	}
	idx, _ := v.(int)
	bi, si := locate(idx)
	blocks := ix.loadBlocks()
	if bi >= len(blocks) {
		return nil
	}
	blk := blocks[bi]
	if (si+1)*ix.dim > len(blk.vecs) {
		return nil
	}
	return append([]float32(nil), blk.vecs[si*ix.dim:(si+1)*ix.dim]...)
}

// Search 全库扫描，返回相似度 >= threshold 的 top-N。
//
// 用最小堆维护 top-N：候选可能上万条，全排序 O(n log n)，
// 堆是 O(n log k)。k 只有几个。
func (ix *Index) Search(query []float32, topN int, threshold float32) []Hit {
	if len(query) != ix.dim || topN <= 0 {
		return nil
	}
	n := int(ix.count.Load())
	if n == 0 {
		return nil
	}
	// 取一次块列表快照：扫描期间块列表可能被换掉，
	// 但快照里的块在被替换前不会被就地修改。
	blocks := ix.loadBlocks()
	dim := ix.dim

	h := &topHeap{}
	heap.Init(h)

	for i := 0; i < n; i++ {
		bi, si := locate(i)
		if bi >= len(blocks) {
			break
		}
		base := si * dim
		if base+dim > len(blocks[bi].vecs) {
			continue
		}
		if si >= len(blocks[bi].ids) || blocks[bi].ids[si] == "" {
			continue // 墓碑
		}
		vecs := blocks[bi].vecs
		var s float32
		d := 0
		for ; d+3 < dim; d += 4 {
			s += query[d]*vecs[base+d] +
				query[d+1]*vecs[base+d+1] +
				query[d+2]*vecs[base+d+2] +
				query[d+3]*vecs[base+d+3]
		}
		// 余数：四路展开隐含 dim%4==0，而 dim 是模型给的（静态模型文件
		// 只校验 0<dim<=8192，HTTP 后端直接取响应长度）。dim=100 的
		// 后端会让上面的循环读越界 panic。
		for ; d < dim; d++ {
			s += query[d] * vecs[base+d]
		}
		if s < threshold {
			continue
		}
		if h.Len() < topN {
			heap.Push(h, item{i: i, score: s})
		} else if s > h.items[0].score {
			h.items[0] = item{i: i, score: s}
			heap.Fix(h, 0)
		}
	}

	out := make([]Hit, 0, h.Len())
	for h.Len() > 0 {
		it := heap.Pop(h).(item)
		bi, si := locate(it.i)
		if bi < len(blocks) && si < len(blocks[bi].ids) && blocks[bi].ids[si] != "" {
			out = append(out, Hit{ID: blocks[bi].ids[si], Score: it.score})
		}
	}
	for l, r := 0, len(out)-1; l < r; l, r = l+1, r-1 {
		out[l], out[r] = out[r], out[l]
	}
	return out
}

type item struct {
	i     int
	score float32
}

// topHeap 是最小堆：堆顶是当前 top-N 里最不相关的一条，
// 新候选只要比堆顶好就换掉它。
type topHeap struct{ items []item }

func (h *topHeap) Len() int           { return len(h.items) }
func (h *topHeap) Less(i, j int) bool { return h.items[i].score < h.items[j].score }
func (h *topHeap) Swap(i, j int)      { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *topHeap) Push(x any)         { h.items = append(h.items, x.(item)) }
func (h *topHeap) Pop() any {
	old := h.items
	n := len(old)
	it := old[n-1]
	h.items = old[:n-1]
	return it
}

// ── 落盘与载入 ──────────────────────────────────────────────────
//
// 为什么不存进 Git：向量是「(文本, 模型) 的函数返回值」，是派生物，
// 不是内容。模型一换向量全作废，存进 Git 就等于在历史里永久留下
// 几十 MB 垃圾——Git 不能真的忘记。而且 float32 压缩率极差，
// 每次 repack 都要重算这些噪声。
//
// 落点放在 data/vectors/：随整个 zero-memcp 目录一起备份、一起搬走，
// 但不进版本历史。删了不心疼，重建一次即可。

// Manifest 是缓存的身份证：模型、维度、各分支 head。
// 任一项对不上，缓存就是过期的，必须重建而不是凑着用——
// 「凑合能用但结果错」比「直接报错」危险得多。
type Manifest struct {
	Magic   uint32 `json:"magic"`
	Version int    `json:"version"`
	Dim     int    `json:"dim"`
	Count   int    `json:"count"`
	Model   string `json:"model"`
	// ModelRev 是**同一模型名下的修订号**（权重文件哈希、后端版本等）。
	//
	// 为什么光有 Model 不够：换了一份重新量化、或者升级了推理后端之后，
	// 模型名字往往一个字都没变，但向量空间已经不同。此时若只比 Model，
	// 新旧向量会被当成同一个空间混在索引里——不报错、不重建，
	// 相似度从此静默失真。
	//
	// 空值表示「未声明修订号」，与任何非空值都不相等，因此从旧版本升级
	// 上来会触发一次重建。这是有意的：宁可多算一次，不混两个空间。
	ModelRev string `json:"model_rev,omitempty"`
	// ModelKey 是落盘子目录名。它在 Save 时由 Model+ModelRev 推导并记下，
	// 使得「磁盘上这个目录是谁的」不必依赖外部约定。
	ModelKey string            `json:"model_key,omitempty"`
	Heads    map[string]string `json:"heads"` // 分支 → commit head（仅诊断用）
	IDs      []string          `json:"ids"`

	// Prints 是「块 ID → 被向量化文本的内容指纹」。
	//
	// 它是增量索引的唯一真相。为什么用内容指纹而不是 commit head：
	// head 前进一步并不意味所有块都变了——日常写记忆通常只新增一两篇。
	// 旧版本拿 head 当判据，只要有一个分支推进就把整份缓存判废，
	// 全量重算 6800 片要 12 分钟。按内容指纹比对，同样场景只算 1-2 片。
	//
	// 指纹算的是「喂给 embedder 的最终文本」（剥掉 frontmatter 之后的），
	// 而不是原始 blob：语义索引的内容本来就是这段文本。
	// semanticText 的算法一改，所有指纹全变，自动全量重建——这是对的。
	Prints map[string]string `json:"prints"`
}

// ModelKeyFor 由模型名与修订号推导一个安全的目录名。
//
// 多个模型（含同名的不同修订）各自独占一个子目录，互不覆盖——
// 这正是「远端大模型挂了切本地小模型、恢复后切回来」不重算的前提。
//
// 规则只保留 [A-Za-z0-9._-]，其余替换成 '-'，并追加修订号的短哈希：
// 目录名必须可读（人要看），又必须唯一（不同修订不能撞）。
func ModelKeyFor(model, rev string) string {
	safe := make([]rune, 0, len(model))
	for _, r := range model {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
			safe = append(safe, r)
		default:
			safe = append(safe, '-')
		}
	}
	key := strings.Trim(string(safe), "-")
	if key == "" {
		key = "model"
	}
	if len(key) > 48 {
		key = key[:48]
	}
	if rev == "" {
		return key
	}
	sum := sha256.Sum256([]byte(rev))
	return key + "-" + hex.EncodeToString(sum[:4])
}

// ResolveDir 返回该模型应该使用的落盘目录。
//
// base 是 [semantic] vectors 声明的根目录。多模型共存靠这一层子目录：
//
//	<base>/bge-m3/              ← 远端大模型
//	<base>/bge-small-zh-int8/   ← 本地降级模型
//
// 旧版本把 vectors.bin 直接写在 base 下。若那里恰好是本模型且修订号
// 兼容，调用方会继续用它（见 LoadLegacy），因此升级不需要手工搬文件。
func ResolveDir(base, model, rev string) string {
	if base == "" {
		return ""
	}
	return filepath.Join(base, ModelKeyFor(model, rev))
}

// Save 写出缓存。
func (ix *Index) Save(dir, model string, heads map[string]string, prints map[string]string) error {
	return ix.SaveRev(dir, model, "", heads, prints)
}

// dirMu 让同一个向量目录在同一进程内只有一个 SaveRev 在执行。
//
// 这个索引有两个写者：构建（每 5 分钟中途落盘 + 收尾）和流式 worker
// （每 5 秒）。两者都调 SaveRev、目标是同一个 dir，而全量写会删掉
// 「不在自己成员表里」的分片文件——于是 A 刚写出的新目录分片可能被
// B 的清理删掉，或者双方对同一个 manifest.json 交错 rename。
// 结果要么是条目数莫名变少，要么 manifest 半写导致整份重建。
//
// 值是一槽 channel，不是 *sync.Mutex：这里整段都在落盘（写分片、删过期
// 分片、rename manifest），一旦持有者卡在磁盘上，Mutex 的后来者会无限期
// 挂住——那正是全局无锁门禁（internal/guard）禁止它的理由。令牌带超时，
// 拿不到就报错，让调用方把这次落盘当成「本轮没写成，下次重试」。
var dirMu sync.Map // dir -> chan struct{}

// dirLockTimeout 是等落盘令牌的上界。
// 一轮 SaveRev 实测几十到几百毫秒，几秒已经是「磁盘出事了」
const dirLockTimeout = 30 * time.Second

func dirLock(dir string) (func(), error) {
	v, _ := dirMu.LoadOrStore(dir, make(chan struct{}, 1))
	tok := v.(chan struct{})

	select {
	case tok <- struct{}{}:
		return func() { <-tok }, nil
	default:
	}
	t := time.NewTimer(dirLockTimeout)
	defer t.Stop()
	select {
	case tok <- struct{}{}:
		return func() { <-tok }, nil
	case <-t.C:
		return nil, fmt.Errorf("vector cache %s: 等落盘令牌超时（%v），有写者卡在落盘上", dir, dirLockTimeout)
	}
}

// SaveRev 是带修订号的 Save：按「项目/分支/目录」分片落盘。
//
// 写放大是这次改写的全部动机。旧实现每次 Save 都重写 vectors.bin
// （本机 148 MB）+ manifest（8.2 MB，含全部 ID），哪怕只多了一条向量。
//
// 现在只写**工作层分片**，而且只遍历这些分片的成员——不需要为了找一个目录
// 的几条记录去扫全表。落盘失败的改动保持待写状态，下一次会重试。
func (ix *Index) SaveRev(dir, model, rev string, heads map[string]string, prints map[string]string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	unlock, err := dirLock(dir)
	if err != nil {
		return err
	}
	defer unlock()
	blocks := ix.loadBlocks()
	dim := ix.dim
	fpOf := func(id string) string {
		if prints == nil {
			return ""
		}
		return prints[id]
	}

	keys, all := ix.dirtyShards()
	written := make([]string, 0, len(keys))
	for _, key := range keys {
		entries, err := ix.entriesForShard(key, blocks, dim, fpOf)
		if err != nil {
			// 分片成员表与块列表短暂不一致（并发 Add）：这一轮跳过，
			// 保持待写状态，下一轮再来。这里必须记下来——静默跳过会让
			// 「某个目录的向量一直写不进去」变成不可见的现象。
			warnf("vecindex: shard %s skipped this round: %v", key, err)
			continue
		}
		// 分片已经没有成员（最后一条被删了）：删文件，不要写一个空壳。
		// 空壳会被下次加载当成「一个有效的空分片」，白占一个 inode，
		// 也让「这个目录还有东西吗」变成一个要看文件大小才能回答的问题。
		if len(entries) == 0 {
			// 删失败必须报错并保持待写。
			//
			// 吞掉的后果不是「多一个空文件」：这个键已经进了 written，
			// 随后会被移出 dirty —— 旧分片仍含被删的 id，而索引再也不会
			// 重试，下次加载把那些 id 和指纹一起读回来，被删的记忆重新
			// 变成可检索（幽灵命中）。
			if rerr := os.Remove(shardFile(dir, key)); rerr != nil && !os.IsNotExist(rerr) {
				return fmt.Errorf("remove empty shard %s: %w", key, rerr)
			}
			written = append(written, key)
			continue
		}
		if err := writeShard(shardFile(dir, key), dim, entries); err != nil {
			// 失败的分片**不清待写标记**：下次 Save 会重试。
			return fmt.Errorf("write shard %s: %w", key, err)
		}
		written = append(written, key)
	}
	ix.clearDirty(written, all && len(written) == len(keys))

	if all {
		// 全量写时清理已经没有成员的分片文件（整个目录被删的情况）。
		keep := make(map[string]bool, len(keys))
		for _, k := range keys {
			keep[shardFile(dir, k)] = true
		}
		_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, shardExt) {
				return nil
			}
			if !keep[p] {
				_ = os.Remove(p)
			}
			return nil
		})
		// 旧单文件格式的两个大文件：迁到分片后删掉，
		// 否则「不再重写 148 MB」只是不再用它，磁盘上仍摆着。
		_ = os.Remove(filepath.Join(dir, "vectors.bin"))
	}

	return writeShardManifest(dir, shardManifest{
		Magic:    magic,
		Version:  version,
		Dim:      dim,
		Model:    model,
		ModelRev: rev,
		ModelKey: ModelKeyFor(model, rev),
		Count:    ix.Len(),
		Shards:   ix.shardCount(),
		Sharded:  true,
		Heads:    heads,
	})
}

// entriesForShard 取出一个分片的全部记录。
//
// 只遍历该分片的成员 id（通常几十个），不去扫整个索引——这是增量写
// 真正变快的关键，而不只是「少写几个文件」。
func (ix *Index) entriesForShard(key string, blocks []*vecBlock, dim int, fpOf func(string) string) ([]shardEntry, error) {
	ids := ix.shardMembers(key)
	out := make([]shardEntry, 0, len(ids))
	for _, id := range ids {
		v, ok := ix.idMap.Load(id)
		if !ok {
			continue
		}
		idx, _ := v.(int)
		bi, si := locate(idx)
		if bi >= len(blocks) {
			return nil, fmt.Errorf("shard %s references block %d beyond %d blocks", key, bi, len(blocks))
		}
		blk := blocks[bi]
		base := si * dim
		if si >= int(blk.n.Load()) || si >= len(blk.ids) || base+dim > len(blk.vecs) {
			return nil, fmt.Errorf("shard %s has an out-of-range slot %d", key, si)
		}
		vec := make([]float32, dim)
		copy(vec, blk.vecs[base:base+dim])
		out = append(out, shardEntry{id: id, vec: vec, fp: fpOf(id)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out, nil
}

// shardCount 返回当前分片数。
func (ix *Index) shardCount() int {
	return int(ix.shardCountN.Load())
}

// ErrStale 表示缓存缺失或身份不符，调用方应重建。
var ErrStale = errors.New("vector cache is stale or missing")

// Load 读回缓存。expectedModel 对不上返回 ErrStale。
//
// heads 不再参与过期判定（增量索引以 manifest 里的内容指纹为判据，
// 见 Prints 的注释）；它只是存下来供诊断。
func Load(dir, expectedModel string) (*Index, map[string]string, error) {
	return LoadRev(dir, expectedModel, "")
}

// LoadRev 在 Load 之上再校验修订号。
//
// 修订号不匹配 == 向量空间可能不同，必须 ErrStale 让调用方重建。
// 这是「同名模型换了权重」这个静默故障的唯一防线。
//
// 先用分片格式；没有则回落到旧的单文件格式（vectors.bin），并置 fullWrite：
// 下次 Save 会把内存里的内容一次性写成新的分片布局。
func LoadRev(dir, expectedModel, expectedRev string) (*Index, map[string]string, error) {
	m := readShardManifest(dir)
	if m == nil || m.Magic != magic || m.Version != version || m.Dim <= 0 {
		return nil, nil, ErrStale
	}
	if m.Model != expectedModel || m.ModelRev != expectedRev {
		return nil, nil, ErrStale
	}

	if m.Sharded {
		entries, _, err := loadShards(dir)
		if err != nil {
			return nil, nil, ErrStale
		}
		// 走批量构建而不是逐条 Add：Add 每次都要拿锁登记分片、做原子发布，
		// 46,712 条实测要 4.9 秒，而它们在这里根本不需要「一条一条可见」。
		ids := make([]string, 0, len(entries))
		vecs := make([]float32, 0, len(entries)*m.Dim)
		prints := make(map[string]string, len(entries))
		// 按 id 去重：分片布局曾经因为成员表重复登记而写出过重复条目，
		// 加载时按 id 收敛一次，下一次保存就把重复写成单条——缓存能自愈，
		// 不必为此重建整份向量（本机那次要重算一个多小时）。
		seen := make(map[string]bool, len(entries))
		for _, e := range entries {
			if len(e.vec) != m.Dim {
				continue
			}
			if seen[e.id] {
				continue
			}
			seen[e.id] = true
			ids = append(ids, e.id)
			vecs = append(vecs, e.vec...)
			if e.fp != "" {
				prints[e.id] = e.fp
			}
		}
		ix := New(m.Dim)
		ix.loadFrom(ids, vecs)
		// 分片已是最新布局，后续保存只写工作层分片。
		ix.seedShards()
		ix.fullWrite.Store(false)
		return ix, prints, nil
	}

	return loadLegacy(dir, m)
}

// loadLegacy 读旧的单文件格式（vectors.bin + 含 IDs/Prints 的 manifest）。
//
// 这条路只为迁移保留：读进来之后 fullWrite=true，下一次 SaveRev 会写成
// 分片布局并删掉 vectors.bin。
func loadLegacy(dir string, m *shardManifest) (*Index, map[string]string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, nil, ErrStale
	}
	var legacy Manifest
	if err := json.Unmarshal(raw, &legacy); err != nil {
		return nil, nil, ErrStale
	}
	if len(legacy.IDs) == 0 || legacy.Count <= 0 || legacy.Dim <= 0 {
		return nil, nil, ErrStale
	}

	f, err := os.Open(filepath.Join(dir, "vectors.bin"))
	if err != nil {
		return nil, nil, ErrStale
	}
	defer f.Close()
	expected := int64(legacy.Count) * int64(legacy.Dim) * 4
	st, err := f.Stat()
	if err != nil || st.Size() != expected {
		return nil, nil, ErrStale
	}
	buf := make([]byte, expected)
	if _, err := io.ReadFull(f, buf); err != nil {
		return nil, nil, ErrStale
	}

	ix := New(legacy.Dim)
	prints := legacy.Prints
	if prints == nil {
		prints = map[string]string{}
	}
	count := legacy.Count
	if count > len(legacy.IDs) {
		count = len(legacy.IDs)
	}
	for i := 0; i < count; i++ {
		vec := make([]float32, legacy.Dim)
		for d := 0; d < legacy.Dim; d++ {
			vec[d] = math.Float32frombits(binary.LittleEndian.Uint32(buf[(i*legacy.Dim+d)*4:]))
		}
		if err := ix.Add(legacy.IDs[i], vec); err != nil {
			continue
		}
	}
	// 迁移标记：下一次 Save 写成新布局（全量）。
	//
	// 这里**不再调 seedShards**：loadLegacy 是用 Add 逐条填的，Add 已经
	// 把每条登记进分片成员表。再补一次就是每条的两次登记——迁移写盘时
	// 会把 46,712 条变成 93,424 条（本机真实数据上踩到过）。
	ix.fullWrite.Store(true)
	return ix, prints, nil
}

// loadFrom 用已解出的扁平数组重建块结构（只在 Load 时调用一次）。
func (ix *Index) loadFrom(ids []string, vecs []float32) {
	dim := ix.dim
	var blocks []*vecBlock
	for start := 0; start < len(ids); start += vecBlockCap {
		end := start + vecBlockCap
		if end > len(ids) {
			end = len(ids)
		}
		// 预分配到满容量，让「批量构建」和「增量 Add」产出的块形状一致：
		// 两者都永不 append，读者就不会遇到 header 被改写。
		blk := &vecBlock{
			ids:  make([]string, vecBlockCap),
			vecs: make([]float32, vecBlockCap*dim),
		}
		copy(blk.ids, ids[start:end])
		lo, hi := start*dim, end*dim
		if hi > len(vecs) {
			hi = len(vecs)
		}
		copy(blk.vecs, vecs[lo:hi])
		blk.n.Store(int64(end - start))
		blocks = append(blocks, blk)
	}
	ix.storeBlocks(blocks)
	for i, id := range ids {
		ix.idMap.Store(id, i)
	}
	ix.count.Store(int64(len(ids)))
	ix.live.Store(int64(len(ids)))
}
