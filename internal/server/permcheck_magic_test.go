//go:build !windows

// 只在非 Windows 上编译：被测的 fsEnforcesPermsMagic 定义在
// permcheck_unix.go（!windows）里。没有这个 tag，windows job 直接
// 编译失败（undefined: fsEnforcesPermsMagic）——实测 rc.3 起就红着。

package server

import "testing"

// 9p 是 Docker Desktop 把 Windows 盘挂进 Linux 容器的类型（实测 /proc/mounts: type 9p）。
// 这个魔数写错过一次（0x9fa0 → 0x01021997），这里钉住它。
func TestFSEntrudesPermsKnownMagic(t *testing.T) {
	cases := map[uint32]bool{
		0x01021997: false, // V9FS_MAGIC   9p
		0x65735546: false, // VIRTIOFS_MAGIC
		0xff534d42: false, // CIFS
		0x6969:     false, // NFS
		0xef53:     true,  // EXT4
		0x58465342: true,  // XFS
		0x794c7630: true,  // overlayfs
		0x01021994: true,  // tmpfs
	}
	for magic, want := range cases {
		got := fsEnforcesPermsMagic(magic) // 见下方 helper
		if got != want {
			t.Errorf("magic %#x: got %v, want %v", magic, got, want)
		}
	}
}
