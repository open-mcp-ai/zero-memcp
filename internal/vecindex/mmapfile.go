package vecindex

// 向量基座：把全量向量拼成一个文件并 mmap，堆里不再放 float32。
//
// # 为什么（用户原话：「这个向量，放内存干啥」）
//
// 本机 140047 篇 × 1024 维 × 4B = 573 MB。这些向量本来就在磁盘上
// （29,222 个 .vec 分片，686 MB），但 loadShards 会把它们**全部读进
// 堆**再拼成扁平数组——同一份数据在磁盘和内存里各存一份，而内存
// 那份是 GC 每次都要扫的活跃对象。
//
// 实测（2026-12-09）：heap inuse 802 MB，其中 555 MB 是
// vecindex.loadFrom（占 73%）。不干掉它，200 MB 级达不到。
//
// # 布局
//
//	[header 64B][model][rev][ids][prints][padding][vectors: n*dim*4B][sigs: n*w*8B]
//
// 向量区按 8 字节对齐（float32 视图要求 4 字节对齐，留余量）。
// 签名区（见 bitsig.go）同理，紧跟向量区之后。
//
// # 版本 1 与 2 共存
//
// v1 没有签名区。碰到 v1 **不重建基座**——重建是 573 MB 顺序写，
// 而为一蹇 18 MB 的派生数据付这个代价不值。读侧碰到 v1 就现算一份
// 签名放堆（见 loadFromBase），下一轮 SaveRev 自然写成 v2。
// 所以版本号只升不拒：这就是「派生缓存可以降级使用」的意思。
//
// # 生命周期
//
// 基座是**读侧产物**：启动时若没有就直接复用，没有就从分片拼一份，
// 拼接是一次 573 MB 顺序写。分片仍是写侧真值（增量写只碰脏分片），
// 基座在每次 SaveRev 之后失效——下次启动重建。
//
// 不做「增量更新基座」：那需要在映射区上做并发写 + 失效判定，
// 而启动时一次顺序写 573 MB 在 SSD 上是 1-2 秒，不值得为它引入
// 一整套写时复制逻辑。

import (
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
)

const (
	vecBaseName  = "vecbase.bin"
	vecBaseMagic = uint32(0x5a4d5642) // "ZMVB"
	// vecBaseVer 是写出的版本；parse 接受 <= 它的全部版本。
	vecBaseVer    = 2
	vecBaseHeader = 64
)

// vecBase 是 mmap 出来的只读向量基座。
type vecBase struct {
	unmap func()
	ids   []string
	// prints 是 id -> 内容指纹。
	//
	// 它曾经被改成「偏移数组 + 按需查」想省 13 MB，但那没净收益：
	// 服务端把它当**工作集**用（本轮嵌入的新条目要写进去），
	// 迟早要拼出整张 map，省不掉。所以保持 map，把一个正确的
	// 简化留给真正值得动的地方。
	prints map[string]string
	vecs   []float32 // 映射区的视图，不占堆
	// sigs 是映射区里的二值签名（见 bitsig.go），同样零拷贝。
	//
	// v1 基座里没有这一段，此时为 nil——调用方（loadFromBase）
	// 会现算一份堆上的。nil 不等于错误。
	sigs []uint64
	buf  []byte
	dim  int
	// ver 是这份基座文件的格式版本。加载方用它判断要不要顺手升级成
	// 带签名区的新版本（v1 → v2）。
	ver int
}

func basePathOf(dir string) string { return filepath.Join(dir, vecBaseName) }

// tryLoadBase 复用已有的基座文件。nil 表示「没有或不可用」。
//
// 不返回 ErrStale：基座缺失是常态（首次运行、刚保存过、模型换了），
// 那不是错误，只是需要重建。
func tryLoadBase(dir string, dim int, model, rev string) *vecBase {
	path := basePathOf(dir)
	fi, err := os.Stat(path)
	if err != nil || fi.Size() < vecBaseHeader {
		return nil
	}
	buf, unmap, err := mmapFileRead(path)
	if err != nil {
		return nil
	}
	b := &vecBase{buf: buf, unmap: sync.OnceFunc(unmap)}
	if !b.parse(dim, model, rev) {
		// 解析失败：此时还没有任何字符串指向映射区，可以安全 unmap。
		unmap()
		return nil
	}
	return b
}

func (b *vecBase) parse(dim int, model, rev string) bool {
	buf := b.buf
	if len(buf) < vecBaseHeader {
		return false
	}
	if binary.LittleEndian.Uint32(buf[0:]) != vecBaseMagic {
		return false
	}
	ver := int(binary.LittleEndian.Uint32(buf[4:]))
	// 接受旧版本：派生的签名缺失可以现算，不值得为它重建 573 MB。
	// 但未来版本（ver > 本进程认识的）必须拒——那个布局我们不知道，
	// 拆出来的偏移全错。
	if ver < 1 || ver > vecBaseVer {
		return false
	}
	if int(binary.LittleEndian.Uint32(buf[8:])) != dim {
		return false
	}
	n := int(binary.LittleEndian.Uint64(buf[16:]))
	idsLen := int(binary.LittleEndian.Uint64(buf[24:]))
	printsLen := int(binary.LittleEndian.Uint64(buf[32:]))
	modelOff := int(binary.LittleEndian.Uint64(buf[40:]))
	modelLen := int(binary.LittleEndian.Uint32(buf[48:]))
	revOff := int(binary.LittleEndian.Uint64(buf[52:]))
	revLen := int(binary.LittleEndian.Uint32(buf[60:]))

	// 逐段验证，再相加或相乘，避免损坏的长度溢出后通过检查。
	if dim <= 0 || n <= 0 || modelOff != vecBaseHeader || modelLen != len(model) || revLen != len(rev) ||
		modelLen > len(buf)-modelOff || revOff != modelOff+modelLen || revLen > len(buf)-revOff {
		return false
	}
	idsOff := revOff + revLen
	if string(buf[modelOff:revOff]) != model || string(buf[revOff:idsOff]) != rev || idsLen < 0 || idsLen > len(buf)-idsOff {
		return false
	}
	printsOff := idsOff + idsLen
	if printsLen < 0 || printsLen > len(buf)-printsOff {
		return false
	}
	vecOff := (printsOff + printsLen + 7) &^ 7
	if vecOff < 0 || n > (len(buf)-vecOff)/4/dim {
		return false
	}
	sigOff := (vecOff + n*dim*4 + 7) &^ 7
	ids, ok := readLenStrings(buf, idsOff, idsLen, n)
	if !ok {
		return false
	}
	prints, ok := readLenStrings(buf, printsOff, printsLen, n)
	if !ok {
		return false
	}
	b.ids = ids
	b.prints = make(map[string]string, n)
	for i, p := range prints {
		if p != "" {
			b.prints[ids[i]] = p
		}
	}
	b.vecs = bytesAsFloat32(buf[vecOff:], n*dim)
	if len(b.vecs) != n*dim {
		return false
	}
	// 签名区：v2 且长度够才挂。不够就当没有（不报错）——
	// 一份短了的签名区只会让粗筛少秩，而让整个基座作废会
	// 把一个可恢复的小问题变成一次 573 MB 重建。
	if ver >= 2 {
		w := sigWords(dim)
		if sigOff >= 0 && n <= (len(buf)-sigOff)/8/w {
			b.sigs = bytesAsUint64(buf[sigOff:], n*w)
		}
	}
	b.ver = ver
	b.dim = dim
	return true
}

// readLenStrings 读 [u32 len][bytes]... 序列。want 是期望条数。
//
// ID 和指纹会随命中结果、指纹表逃逸，必须独立于映射区。
func readLenStrings(buf []byte, off, blobLen, want int) ([]string, bool) {
	if off < 0 || blobLen < 0 || blobLen > len(buf)-off || want < 0 || want > blobLen/4 {
		return nil, false
	}
	end := off + blobLen
	if end > len(buf) {
		return nil, false
	}
	out := make([]string, 0, want)
	p := off
	for p < end {
		if p+4 > end {
			return nil, false
		}
		l := int(binary.LittleEndian.Uint32(buf[p:]))
		p += 4
		if l < 0 || l > end-p {
			return nil, false
		}
		if l == 0 {
			out = append(out, "")
		} else {
			out = append(out, string(buf[p:p+l]))
		}
		p += l
	}
	return out, len(out) == want
}

// 显式关闭与 GC 清理共用一次 unmap。
func (b *vecBase) close() {
	if b.unmap != nil {
		b.unmap()
	}
}

// writeBase 把全量向量拼成基座文件（临时文件 + 原子替换）。
func writeBase(dir string, ids []string, vecs []float32, dim int, model, rev string, prints map[string]string) error {
	n := len(ids)
	if n == 0 || dim <= 0 || len(vecs)/dim != n || len(vecs)%dim != 0 {
		return fmt.Errorf("invalid base dimensions %d x %d for %d elements", n, dim, len(vecs))
	}
	idsLen, printsLen := 0, 0
	for _, id := range ids {
		idsLen += 4 + len(id)
		printsLen += 4 + len(prints[id])
	}
	// 布局：header | model | rev | ids | prints | padding | vectors
	//
	// model/rev 放在变长区之前，偏移量就与 idsLen/printsLen 无关，
	// 写端算一次、读端按同一顺序解一次，不会互相依赖。
	modelOff := vecBaseHeader
	revOff := modelOff + len(model)
	idsOff := revOff + len(rev)
	printsOff := idsOff + idsLen
	vecOff := (printsOff + printsLen + 7) &^ 7
	sigOff := (vecOff + n*dim*4 + 7) &^ 7
	sw := sigWords(dim)
	total := sigOff + n*sw*8
	buf := make([]byte, total)

	binary.LittleEndian.PutUint32(buf[0:], vecBaseMagic)
	binary.LittleEndian.PutUint32(buf[4:], vecBaseVer)
	binary.LittleEndian.PutUint32(buf[8:], uint32(dim))
	binary.LittleEndian.PutUint64(buf[16:], uint64(n))
	binary.LittleEndian.PutUint64(buf[24:], uint64(idsLen))
	binary.LittleEndian.PutUint64(buf[32:], uint64(printsLen))
	binary.LittleEndian.PutUint64(buf[40:], uint64(modelOff))
	binary.LittleEndian.PutUint32(buf[48:], uint32(len(model)))
	binary.LittleEndian.PutUint64(buf[52:], uint64(revOff))
	binary.LittleEndian.PutUint32(buf[60:], uint32(len(rev)))
	copy(buf[modelOff:], model)
	copy(buf[revOff:], rev)

	p := idsOff
	for _, id := range ids {
		binary.LittleEndian.PutUint32(buf[p:], uint32(len(id)))
		p += 4
		copy(buf[p:], id)
		p += len(id)
	}
	for _, id := range ids {
		fp := prints[id]
		binary.LittleEndian.PutUint32(buf[p:], uint32(len(fp)))
		p += 4
		copy(buf[p:], fp)
		p += len(fp)
	}
	for i, v := range vecs {
		binary.LittleEndian.PutUint32(buf[vecOff+i*4:], math.Float32bits(v))
	}
	// 签名区：一边写向量一边算，不再走一遍 573 MB。
	//
	// 用 unsafe 视图直接写 uint64 区：这里 buf 刚 make 出来、
	// 没有任何并发读者，对齐也由 sigOff 的 8 字节对齐保证。
	sigView := bytesAsUint64(buf[sigOff:], n*sw)
	if sigView == nil {
		return fmt.Errorf("writeBase: sig region too short: need %d words", n*sw)
	}
	for i := 0; i < n; i++ {
		sigOf(sigView[i*sw:(i+1)*sw], vecs[i*dim:(i+1)*dim])
	}

	tmp := basePathOf(dir) + ".tmp"
	if err := os.WriteFile(tmp, buf, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, basePathOf(dir))
}
