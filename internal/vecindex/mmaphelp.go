package vecindex

// 两个小工具，避免 mmapfile.go 直接依赖 unsafe/math 的细节。

import (
	"math"
	"unsafe"
)

// bytesAsFloat32 把一段字节切成 []float32 视图（不复制）。
//
// 必须按 4 字节对齐；写入端保证向量区起点 64 字节对齐 + n*dim*4 布局。
func bytesAsFloat32(raw []byte, n int) []float32 {
	if n == 0 || len(raw) < n*4 {
		return nil
	}
	return unsafe.Slice((*float32)(unsafe.Pointer(&raw[0])), n)
}

func mathFloat32bits(v float32) uint32 { return math.Float32bits(v) }

// unsafeString 把一段映射区字节包成字符串，不复制。
//
// 前提：底层字节的生命周期长于返回的字符串。vecindex 里唯一的
// 使用者是 vecBase.parse，而基座映射永不 unmap（见 vecBase.close）。
func unsafeString(p *byte, n int) string {
	if n == 0 {
		return ""
	}
	return unsafe.String(p, n)
}
