//go:build !windows

package index

import (
	"os"
	"syscall"
)

// mmapFile 把一个文件映射进地址空间。见 mmap_windows.go 的说明。
func mmapFile(path string) ([]byte, func(), error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	size := int(st.Size())
	if size == 0 {
		return nil, nil, os.ErrInvalid
	}
	buf, err := syscall.Mmap(int(f.Fd()), 0, size, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return nil, nil, err
	}
	return buf, func() { _ = syscall.Munmap(buf) }, nil
}
