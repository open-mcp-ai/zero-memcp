package index

// 盘上建索引：不造 Go 对象图，直接把分词结果写成 zmb2。
//
// # 为什么需要它
//
// 老路径（AddBatch + WriteV2Merged）要先在内存里过一遍：
//
//	docTokens   5944 万 token × 16B =  907 MB
//	postings    3578 万条 × 24B     =  819 MB
//	地址/词表                        ≈  290 MB
//	                           合计  ≈ 2058 MB
//
// 而磁盘上的成品只有 344 MB。差额全是 Go 运行时开销：每个 string 带
// 16B 头、每个 postingEntry 有对齐填充、每张 map 有桶数组。重建一次
// 就是 2 GB 峰值。
//
// 这些数据是「写出去就完事」的中间态，从没被查询读过——建索引期间
// 读的是已经 flush 进去的那部分，而那是**另一套**结构。既然如此，
// 它不必以 Go 对象的形式存在过。
//
// # 为什么不干脆边分词边回填
//
// 因为 zmb2 的倒排是**按词聚在一起**的（词 → 文档），而分词产出的是
// 按文档排的（文档 → 词）。这是转置，随机回填 3578 万个位置要么几百万
// 次系统调用，要么分配 344 MB 缓冲区。
//
// 所以走经典的「分桶 + 顺序合并」：
//
//	第一趟  分词 → 词表编号 + 文档表 + spill.tok（按文档顺序）
//	               + spill.post（按文档顺序的 (termID, docIdx, tf)）
//	第二趟  词表排序 → 旧编号到新编号的重映射表（O(T) 的小数组）
//	第三趟  spill.post 按新编号的区间分桶（N 个顺序写的小文件）
//	第四趟  按桶号从小到大读回，桶内按词归并，顺序写进 posts 段
//
// 峰值 = 词表（41 万条 ≈ 30 MB）+ 文档表（14 万篇 ≈ 25 MB）
//       + 一个桶的缓冲（约 2 MB）+ 一批正文。
//
// # 产出必须与内存路径一致
//
// 「重建后的索引」与「增量写入的索引」必须是同一份语义，否则同一个
// 查询在两台机器上给不同答案。等价性由
// TestDiskBuilderMatchesInMemory 逐字段钉住。

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

// postRecSize 是 spill.post 里一条三元组的字节数。
const postRecSize = 12

// nbuckets 是倒排分桶数。
//
// 桶多则单桶小、内存省，但文件句柄多（Windows 上尤其贵）。
// 64 桶在 140k 篇时单桶约 6.7 MB，句柄数也在安全范围内。
const nbuckets = 64

// DiskBuilder 边分词边落盘。
//
//	b, err := NewDiskBuilder(tmpDir)
//	for each doc { b.Add(addr, text, modTime) }
//	docs, terms, size, err := b.Finish(finalPath)
type DiskBuilder struct {
	tmpDir string

	tokFile *os.File
	tokBuf  *bufio.Writer
	postF   *os.File

	terms  map[Token]uint32 // 词 → 临时编号（首次出现的顺序）
	vocab  []Token          // 临时编号 → 词
	nposts uint64

	// buckets 是 partition 建的分桶文件名。
	//
	// 名字必须每次 builder 唯一：同一进程里两个 Reload 会并发冷建
	// （配置驱动实例的启动是后台建索引，期间一次 config put / 显式
	// reload 就是第二个 builder）。早先名字按 pid 固定
	// （zmb2-b<pid>-<i>.spill），于是第二个 builder 的 Abort 删掉了
	// 第一个正在写的桶——Windows CI 实测：
	//	open ...\system\indexsnap\zmb2-b1716-46.spill: The system cannot find the file specified.
	buckets []string

	// 文档表。只保留「有词的文档」——内存路径里空文档被 skipped，
	// 既没有 docLen 也不进倒排，这里保持一致。
	addrs   []string
	docLen  []uint32
	docSize []uint32
	docTime []int64

	ntoks uint64
	done  bool
}

// NewDiskBuilder 建两个溢出文件。
func NewDiskBuilder(tmpDir string) (*DiskBuilder, error) {
	if tmpDir == "" {
		tmpDir = os.TempDir()
	}
	// 目录可能还不存在：全新数据目录的第一次冷建就走这条路
	// （data/system/indexsnap/ 此前只在「保存快照」时才被顺带创建，
	// 而冷建发生在任何快照存在之前）。
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return nil, err
	}
	tf, err := os.CreateTemp(tmpDir, "zmb2-tok-*.spill")
	if err != nil {
		return nil, err
	}
	pf, err := os.CreateTemp(tmpDir, "zmb2-post-*.spill")
	if err != nil {
		tf.Close()
		os.Remove(tf.Name())
		return nil, err
	}
	return &DiskBuilder{
		tmpDir:  tmpDir,
		tokFile: tf,
		tokBuf:  bufio.NewWriterSize(tf, 1<<20),
		postF:   pf,
		terms:   make(map[Token]uint32, 1<<19),
	}, nil
}

// Add 分词一篇并落盘。text 用完即弃。
func (b *DiskBuilder) Add(addr, text string, modTime int64) error {
	if b.done {
		return fmt.Errorf("disk builder already finished")
	}
	toks := Tokenize(text)
	if len(toks) == 0 {
		// 与 AddBatch 一致：分词结果为空就整篇跳过。
		return nil
	}
	docIdx := uint32(len(b.addrs))
	b.addrs = append(b.addrs, addr)
	b.docLen = append(b.docLen, uint32(len(toks)))
	b.docSize = append(b.docSize, uint32(len(text)))
	b.docTime = append(b.docTime, modTime)

	ids := make([]uint32, len(toks))
	var rec [4]byte
	for i, tk := range toks {
		id, err := b.intern(tk)
		if err != nil {
			return err
		}
		ids[i] = id
		binary.LittleEndian.PutUint32(rec[:], id)
		if _, err := b.tokBuf.Write(rec[:]); err != nil {
			return err
		}
		b.ntoks++

		var pr [postRecSize]byte
		binary.LittleEndian.PutUint32(pr[0:], id)
		binary.LittleEndian.PutUint32(pr[4:], docIdx)
	}
	// 同一篇里同一个词只留一条，tf 是出现次数。
	freq := make(map[uint32]uint32, len(ids))
	for _, id := range ids {
		freq[id]++
	}
	var pr [postRecSize]byte
	for id, tf := range freq {
		binary.LittleEndian.PutUint32(pr[0:], id)
		binary.LittleEndian.PutUint32(pr[4:], docIdx)
		binary.LittleEndian.PutUint32(pr[8:], tf)
		if _, err := b.postF.Write(pr[:]); err != nil {
			return err
		}
		b.nposts++
	}
	return nil
}

func (b *DiskBuilder) intern(tk Token) (uint32, error) {
	if id, ok := b.terms[tk]; ok {
		return id, nil
	}
	if len(b.vocab) >= 1<<31-1 {
		return 0, fmt.Errorf("too many distinct terms")
	}
	id := uint32(len(b.vocab))
	b.terms[tk] = id
	b.vocab = append(b.vocab, tk)
	return id, nil
}

// Docs 报已加入的文档数。
func (b *DiskBuilder) Docs() int { return len(b.addrs) }

// Abort 丢掉全部临时文件。
func (b *DiskBuilder) Abort() {
	b.done = true
	b.tokFile.Close()
	b.postF.Close()
	os.Remove(b.tokFile.Name())
	os.Remove(b.postF.Name())
	for _, name := range b.buckets {
		os.Remove(name)
	}
	b.buckets = nil
}

// Finish 合成 zmb2 并写到 path。
func (b *DiskBuilder) Finish(path string) (docs, nterms int, size int64, err error) {
	defer b.Abort()
	if err := b.tokBuf.Flush(); err != nil {
		return 0, 0, 0, err
	}

	// ── 词表排序：读端靠二分定位词，terms 段必须字典序 ──
	order := make([]uint32, len(b.vocab))
	for i := range order {
		order[i] = uint32(i)
	}
	sort.Slice(order, func(i, j int) bool { return b.vocab[order[i]] < b.vocab[order[j]] })
	terms := make([]Token, len(order))
	remap := make([]uint32, len(order)) // 临时编号 → 最终编号
	for newID, oldID := range order {
		terms[newID] = b.vocab[oldID]
		remap[oldID] = uint32(newID)
	}
	// 词到编号的 map 到这里没用了。它是常驻内存最大的一块（41 万条），
	// 立刻放掉能把峰值往后半段拉低。
	b.terms = nil
	b.vocab = nil

	docs = len(b.addrs)
	nterms = len(terms)

	// ── 分桶：按最终编号把倒排拆成 N 个顺序文件 ──
	cnt, err := b.partition(remap, nterms)
	if err != nil {
		return 0, 0, 0, err
	}
	// cnt[i] = 第 i 个词最终有几条
	starts := make([]uint64, nterms+1)
	for i := 0; i < nterms; i++ {
		starts[i+1] = starts[i] + uint64(cnt[i])
	}
	postsCount := starts[nterms]

	// ── 布局（与 openV2 的定位顺序必须完全一致）──
	off := uint64(v2HeaderSize)
	addrOffBase := off
	off += uint64(docs) * 8
	termOffBase := off
	off += uint64(nterms) * 8
	docTableBase := off
	off += uint64(docs) * 24
	postOffBase := off
	off += uint64(nterms) * 8
	postCntBase := off
	off += uint64(nterms) * 4
	tokOffBase := off
	off += uint64(docs) * 8
	tokCntBase := off
	off += uint64(docs) * 4

	var addrBlobLen, termBlobLen uint64
	for _, a := range b.addrs {
		addrBlobLen += 4 + uint64(len(a))
	}
	for _, t := range terms {
		termBlobLen += 4 + uint64(len(t))
	}
	addrBlob := off
	termBlob := addrBlob + addrBlobLen
	postsBlob := termBlob + termBlobLen
	toksBlob := postsBlob + postsCount*8
	total := toksBlob + b.ntoks*4

	out, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return 0, 0, 0, err
	}
	tmpName := out.Name()
	cleanup := func() {
		out.Close()
		os.Remove(tmpName)
	}
	if err := out.Truncate(int64(total)); err != nil {
		cleanup()
		return 0, 0, 0, err
	}

	var hdr [v2HeaderSize]byte
	copy(hdr[:4], binV2Magic)
	binary.LittleEndian.PutUint32(hdr[4:], 2)
	binary.LittleEndian.PutUint32(hdr[8:], uint32(docs))
	binary.LittleEndian.PutUint32(hdr[12:], uint32(nterms))
	if _, err := out.WriteAt(hdr[:], 0); err != nil {
		cleanup()
		return 0, 0, 0, err
	}

	// ── 顺序区：地址串、词串、文档表、token 表、postOff/postCnt ──
	w := bufio.NewWriterSize(out, 1<<20)
	seg := func(off uint64, p []byte) error {
		n, err := out.WriteAt(p, int64(off))
		if err != nil {
			return err
		}
		if n != len(p) {
			return fmt.Errorf("short write at %d", off)
		}
		return nil
	}
	_ = w
	var scratch [24]byte

	p := addrBlob
	for i, a := range b.addrs {
		binary.LittleEndian.PutUint64(scratch[0:], p-addrBlob)
		if err := seg(addrOffBase+uint64(i)*8, scratch[0:8]); err != nil {
			cleanup()
			return 0, 0, 0, err
		}
		binary.LittleEndian.PutUint32(scratch[0:], uint32(len(a)))
		if err := seg(p, scratch[0:4]); err != nil {
			cleanup()
			return 0, 0, 0, err
		}
		if err := seg(p+4, []byte(a)); err != nil {
			cleanup()
			return 0, 0, 0, err
		}
		p += 4 + uint64(len(a))
	}

	p = termBlob
	for i, t := range terms {
		binary.LittleEndian.PutUint64(scratch[0:], p-termBlob)
		if err := seg(termOffBase+uint64(i)*8, scratch[0:8]); err != nil {
			cleanup()
			return 0, 0, 0, err
		}
		binary.LittleEndian.PutUint32(scratch[0:], uint32(len(t)))
		if err := seg(p, scratch[0:4]); err != nil {
			cleanup()
			return 0, 0, 0, err
		}
		if err := seg(p+4, []byte(t)); err != nil {
			cleanup()
			return 0, 0, 0, err
		}
		p += 4 + uint64(len(t))
	}

	for i := 0; i < docs; i++ {
		binary.LittleEndian.PutUint32(scratch[0:], b.docLen[i])
		binary.LittleEndian.PutUint32(scratch[4:], b.docSize[i])
		binary.LittleEndian.PutUint64(scratch[8:], uint64(b.docTime[i]))
		if err := seg(docTableBase+uint64(i)*24, scratch[0:24]); err != nil {
			cleanup()
			return 0, 0, 0, err
		}
	}

	// postOff/postCnt —— 与填倒排同时进行会更省一趟，但这里先写表，
	// 填倒排时按词顺序推进即可。
	for i := 0; i < nterms; i++ {
		binary.LittleEndian.PutUint64(scratch[0:], starts[i])
		if err := seg(postOffBase+uint64(i)*8, scratch[0:8]); err != nil {
			cleanup()
			return 0, 0, 0, err
		}
		binary.LittleEndian.PutUint32(scratch[0:], uint32(cnt[i]))
		if err := seg(postCntBase+uint64(i)*4, scratch[0:4]); err != nil {
			cleanup()
			return 0, 0, 0, err
		}
	}

	// tokOff/tokCnt —— 由 docLen 前缀和直接算，不用扫数据。
	var acc uint64
	for i := 0; i < docs; i++ {
		binary.LittleEndian.PutUint64(scratch[0:], acc)
		if err := seg(tokOffBase+uint64(i)*8, scratch[0:8]); err != nil {
			cleanup()
			return 0, 0, 0, err
		}
		binary.LittleEndian.PutUint32(scratch[0:], b.docLen[i])
		if err := seg(tokCntBase+uint64(i)*4, scratch[0:4]); err != nil {
			cleanup()
			return 0, 0, 0, err
		}
		acc += uint64(b.docLen[i])
	}

	// ── 倒排：逐桶读回，桶内按词归并后顺序写 posts 段 ──
	if err := b.writePosts(out, postsBlob, remap, nterms, starts); err != nil {
		cleanup()
		return 0, 0, 0, err
	}

	// ── token 序列：spill.tok 顺序读，编号换成最终编号 ──
	if err := b.writeToks(out, toksBlob, remap); err != nil {
		cleanup()
		return 0, 0, 0, err
	}

	if err := out.Sync(); err != nil {
		cleanup()
		return 0, 0, 0, err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmpName)
		return 0, 0, 0, err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return 0, 0, 0, err
	}
	return docs, nterms, int64(total), nil
}

// partition 把 spill.post 按最终词编号拆进 N 个桶，并返回每个词的条数。
//
// 桶的划分必须让「同一个桶里的词编号连续」——这样按桶号从小到大读，
// 词顺序天然就是字典序，不需要再排序。
func (b *DiskBuilder) partition(remap []uint32, nterms int) ([]uint32, error) {
	cnt := make([]uint32, nterms)
	files := make([]*os.File, nbuckets)
	bufs := make([]*bufio.Writer, nbuckets)
	for i := range files {
		f, err := os.CreateTemp(b.tmpDir, "zmb2-b-*.spill")
		if err != nil {
			for j := 0; j < i; j++ {
				files[j].Close()
			}
			return nil, err
		}
		files[i] = f
		b.buckets = append(b.buckets, f.Name())
		bufs[i] = bufio.NewWriterSize(f, 1<<20)
	}
	defer func() {
		for i := range files {
			files[i].Close()
		}
	}()

	if _, err := b.postF.Seek(0, 0); err != nil {
		return nil, err
	}
	rd := bufio.NewReaderSize(b.postF, 1<<20)
	var rec [postRecSize]byte
	for {
		if _, err := readFull(rd, rec[:]); err != nil {
			break
		}
		oldID := binary.LittleEndian.Uint32(rec[0:])
		if int(oldID) >= len(remap) {
			continue
		}
		newID := remap[oldID]
		cnt[newID]++
		bkt := 0
		if nterms > 0 {
			bkt = int(uint64(newID) * nbuckets / uint64(nterms))
		}
		if bkt >= nbuckets {
			bkt = nbuckets - 1
		}
		var e [postRecSize]byte
		binary.LittleEndian.PutUint32(e[0:], newID)
		copy(e[4:], rec[4:])
		if _, err := bufs[bkt].Write(e[:]); err != nil {
			return nil, err
		}
	}
	for i := range bufs {
		if err := bufs[i].Flush(); err != nil {
			return nil, err
		}
	}
	return cnt, nil
}

// writePosts 逐桶读回，桶内按词归并，顺序写进 posts 段。
func (b *DiskBuilder) writePosts(out *os.File, postsBlob uint64, remap []uint32, nterms int, starts []uint64) error {
	// 桶内的词编号连续，所以只要桶内按编号分组就够。一组的大小 = 该桶里
	// 属于这个词的条目数，全部由 starts 给出上界——不必再排队。
	w := bufio.NewWriterSize(out, 1<<20)
	_ = w
	cursor := make([]uint64, nterms)
	copy(cursor, starts)

	// 一组一条记录的缓冲：按词顺序，直接把条目写进它该在的位置。
	// 「该在的位置」由 starts 决定，而桶内记录是按文档顺序来的，
	// 同一个词的记录在桶文件里不连续，所以需要把它们先聚一聚。
	// 聚合用的是一张「词 → 待写切片」的表，其总量不超过一个桶的大小。
	pending := make(map[uint32][]byte)
	for i := 0; i < nbuckets; i++ {
		f, err := os.Open(b.buckets[i])
		if err != nil {
			return err
		}
		rd := bufio.NewReaderSize(f, 1<<20)
		var rec [postRecSize]byte
		for {
			if _, err := readFull(rd, rec[:]); err != nil {
				break
			}
			id := binary.LittleEndian.Uint32(rec[0:])
			docIdx := binary.LittleEndian.Uint32(rec[4:])
			tf := binary.LittleEndian.Uint32(rec[8:])
			var e [8]byte
			binary.LittleEndian.PutUint32(e[0:], docIdx)
			binary.LittleEndian.PutUint32(e[4:], tf)
			pending[id] = append(pending[id], e[:]...)
		}
		f.Close()

		// 桶内按编号顺序把每组的字节写到它的起点。
		ids := make([]uint32, 0, len(pending))
		for id := range pending {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(a, c int) bool { return ids[a] < ids[c] })
		for _, id := range ids {
			chunk := pending[id]
			if int(id) >= len(cursor) {
				continue
			}
			if _, err := out.WriteAt(chunk, int64(postsBlob+cursor[id]*8)); err != nil {
				return err
			}
			cursor[id] += uint64(len(chunk) / 8)
			delete(pending, id)
		}
		os.Remove(b.buckets[i])
	}
	return nil
}

// writeToks 把 spill.tok 的临时编号换成最终编号，顺序写 toks 段。
func (b *DiskBuilder) writeToks(out *os.File, toksBlob uint64, remap []uint32) error {
	if _, err := b.tokFile.Seek(0, 0); err != nil {
		return err
	}
	rd := bufio.NewReaderSize(b.tokFile, 1<<20)
	buf := make([]byte, 1<<20)
	var pos uint64
	var rec [4]byte
	var chunk []byte
	for {
		if _, err := readFull(rd, rec[:]); err != nil {
			break
		}
		oldID := binary.LittleEndian.Uint32(rec[:])
		newID := oldID
		if int(oldID) < len(remap) {
			newID = remap[oldID]
		}
		var e [4]byte
		binary.LittleEndian.PutUint32(e[:], newID)
		chunk = append(chunk, e[:]...)
		if len(chunk) >= len(buf) {
			if _, err := out.WriteAt(chunk, int64(toksBlob+pos)); err != nil {
				return err
			}
			pos += uint64(len(chunk))
			chunk = chunk[:0]
		}
	}
	if len(chunk) > 0 {
		if _, err := out.WriteAt(chunk, int64(toksBlob+pos)); err != nil {
			return err
		}
	}
	return nil
}

// readFull 读满一条记录；EOF 时返回错误。
func readFull(r *bufio.Reader, p []byte) (int, error) {
	n := 0
	for n < len(p) {
		m, err := r.Read(p[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}
