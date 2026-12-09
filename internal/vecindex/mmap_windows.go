//go:build windows

package vecindex

import (
	"os"
	"syscall"
)

// mmapFileRead 把文件映射进地址空间，只读。
//
// 与 internal/index 的同名函数同构，理由也一样：数据留在磁盘，
// 访问路径是内存式的。用 FILE_SHARE_DELETE 是为了让拼接写盘时
// 的 Rename 能在旧映射仍然有效时成功——改名之后旧映射继续指向
// 旧 inode，正在服务的检索不会被写盘影响。
func mmapFileRead(path string) ([]byte, func(), error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, nil, err
	}
	hFile, err := syscall.CreateFile(p,
		syscall.GENERIC_READ,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		nil, syscall.OPEN_EXISTING, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, nil, err
	}
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(hFile, &info); err != nil {
		syscall.CloseHandle(hFile)
		return nil, nil, err
	}
	size := int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow)
	if size == 0 {
		syscall.CloseHandle(hFile)
		return nil, nil, os.ErrInvalid
	}
	hMap, err := syscall.CreateFileMapping(hFile, nil, syscall.PAGE_READONLY, 0, 0, nil)
	syscall.CloseHandle(hFile)
	if err != nil {
		return nil, nil, err
	}
	addr, err := syscall.MapViewOfFile(hMap, syscall.FILE_MAP_READ, 0, 0, uintptr(size))
	if err != nil {
		syscall.CloseHandle(hMap)
		return nil, nil, err
	}
	buf := unsafeSliceFromAddr(addr, int(size))
	unmap := func() {
		syscall.UnmapViewOfFile(addr)
		syscall.CloseHandle(hMap)
	}
	return buf, unmap, nil
}
