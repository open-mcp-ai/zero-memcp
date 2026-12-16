//go:build windows

package gitstore

import (
	"errors"
	"syscall"
)

// Windows 上读者与写者同时碰同一个文件时，Open 可能返回
// ERROR_SHARING_VIOLATION / ERROR_LOCK_VIOLATION。它们是瞬时错误
// （持有者几毫秒内就会关文件），不是数据坏了。
const (
	errSharingViolation = syscall.Errno(32)
	errLockViolation    = syscall.Errno(33)
)

// isTransientReadErr 判断读文件失败是不是「写者正好在改它」的瞬时冲突。
func isTransientReadErr(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	return errno == errSharingViolation || errno == errLockViolation
}
