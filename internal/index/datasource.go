package index

// 快照的两种字节来源。
//
// # 为什么要有这一层
//
// 快照是「定宽偏移表 + 变长串区」，所有读都是 at(off, n)——这件事跟
// 字节怎么来的无关。把「怎么来」抽出来之后，同一套偏移计算同时服务于：
//
//	mmapSource  文件页映射进地址空间，at 是切片，零拷贝零分配
//	fileSource  os.File + ReadAt，只读要的那几个字节，内存只占一个块
//
// 于是「这台机器能不能 mmap」不再影响快照格式、也不影响读语义。
//
// # 为什么不干脆读进堆
//
// 试过：那是把 538 MB 变成 Go 堆上的活跃对象，GC 每次都要扫，而且
// 内存紧张时**丢不掉**。mmap 的页 OS 可以随时丢弃、需要时再读回来，
// 这才是「把数据放在存储里」。两条路都不可用时，按需 ReadAt 是第三条：
// 它既不像 mmap 那样要求文件系统支持映射，也不像读进堆那样占住内存。

import (
	"os"
	"sync/atomic"
)

// dataSource 提供 [off, off+n) 的只读字节视图。
//
// 返回的切片只在本次调用内有效：fileSource 的块缓存会被下一次读换掉，
// 所以调用方不能保留它。当前的读路径都满足这一点——要么当场解码成
// 标量，要么当场复制成 string。
type dataSource interface {
	at(off, n int) []byte
	size() int
	// close 释放底层资源。可以多次调用。
	close() error
}

// mmapSource 是映射进来的整个文件。
type mmapSource struct {
	buf   []byte
	unmap func()
}

func (m *mmapSource) at(off, n int) []byte { return m.buf[off : off+n] }
func (m *mmapSource) size() int            { return len(m.buf) }
func (m *mmapSource) close() error {
	if m.unmap != nil {
		m.unmap()
		m.unmap = nil
	}
	return nil
}

// chunkSize 是 fileSource 一次预读的字节数。
//
// 256 KB 是实测选的：定宽表的顺序扫描（140k 篇 × 24B 的文档标量表
// 3.4 MB）需要 13 次预读；而单次查询只会用掉其中几 KB。再大就浪费，
// 再小则扫描退化成几千次系统调用。
const chunkSize = 256 << 10

// fileSource 用 ReadAt 读大块数据，并预先持有一小段「热区」。
//
// # 为什么要分热冷
//
// 实测（2026-12-10，140833 篇 / 414199 词的 538 MB 快照）：全走
// ReadAt + 256 KB 块缓存，3200 次随机查词跑 6.66 秒、累计分配 100 GB——
// 二分查找在词偏移表上大跳，每一跳都把整个块缓存换掉，于是每次
// 比对都是一次系统调用加一次分配。
//
// 而真正大的只有两段：词表字符串（~15 MB）与倒排/词序列（~480 MB）。
// 其余（头部、五个定宽表、地址串区）加起来约 24 MB，而且要**反复随机
// 访问**——二分查找、按 id 找地址、按文档查词数。把它们在打开时一次性
// 读进堆，热路径就回到和 mmap 同级的切片访问；冷段（postings/tokens）
// 只在真正命中时才读，那正是「不要放内存里」的那部分。
//
// 代价是多占约 24 MB 堆。换来的是 ReadAt 模式从「能用」变成
// 「可部署」——否则它在真实库上慢 4000 倍。
type fileSource struct {
	f   *os.File
	n   int
	hot []byte // [0, hotEnd) 已在堆里
	cur atomic.Pointer[chunk]
}

type chunk struct {
	off  int
	data []byte
}

func (s *fileSource) size() int { return s.n }

func (s *fileSource) at(off, n int) []byte {
	if n <= 0 {
		return nil
	}
	if off+n <= len(s.hot) {
		return s.hot[off : off+n]
	}
	if c := s.cur.Load(); c != nil && off >= c.off && off+n <= c.off+len(c.data) {
		return c.data[off-c.off : off-c.off+n]
	}
	// 大块请求（倒排表）不塞进缓存：它一次就可能几百 KB，塞进去会把
	// 顺序扫描要用的块挤掉，而它自己又几乎不会被重用。
	if n >= chunkSize {
		buf := make([]byte, n)
		if _, err := s.f.ReadAt(buf, int64(off)); err != nil {
			return nil
		}
		return buf
	}
	// 按块对齐地预读。不对齐到 chunkSize 的整数倍，而是以 off 为起点：
	// 定宽表的扫描是一次接一次的，以请求位置为起点能让下一次正好命中。
	want := chunkSize
	if off+want > s.n {
		want = s.n - off
	}
	if want < n {
		want = n
	}
	buf := make([]byte, want)
	if _, err := s.f.ReadAt(buf, int64(off)); err != nil {
		return nil
	}
	s.cur.Store(&chunk{off: off, data: buf})
	return buf[:n]
}

func (s *fileSource) close() error { return s.f.Close() }

// bytesSource 把一段已在内存里的字节包成 dataSource。
// 测试与「调用方已经有 buffer」的场景用。
type bytesSource struct{ buf []byte }

func (b *bytesSource) at(off, n int) []byte { return b.buf[off : off+n] }
func (b *bytesSource) size() int            { return len(b.buf) }
func (b *bytesSource) close() error         { return nil }
