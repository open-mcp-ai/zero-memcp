//go:build !windows

package gitstore

// 非 Windows 平台的 rename/read 没有共享冲突这回事。
func isTransientReadErr(error) bool { return false }
