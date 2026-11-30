//go:build !windows

package server

import (
	"os"
	"syscall"
)

// permsVerifiable 报告本平台能否用 Unix 权限位判断「私密文件是否过宽」。
//
// Unix 上可以：0600/0700 与实际访问控制一一对应。
func permsVerifiable() bool { return true }

// permTooOpen 判断权限位是否过宽（组或其他可写）。
//
// 密钥材料必须是 0600/0700：可写意味着任何同组进程都能替换密钥内容，
// 而密钥是信任链的根，被替换就等于整条链被替换。
func permTooOpen(m os.FileMode) bool { return m.Perm()&0o022 != 0 }

// permHint 给「权限过宽」的报错补一句可执行的动作。
func permHint() string { return "chmod 0600 (file) / 0700 (dir) to enable" }

// fsEnforcesPerms 报告 path 所在的文件系统是否真的按 Unix 权限位执行访问控制。
//
// 为什么需要这个：Linux 容器读一个 **Windows 宿主 bind mount** 时，
// 内核按挂载类型（9p / virtiofs / cifs）合成 mode，结果是恒定的 0777，
// 而且容器里 chmod 返回 EPERM——宿主 ACL 才是真正的执行者。
// 于是「0600 检查」在这种组合下永远过不去：不管用户怎么做都对不了，
// 报错还写着 chmod 0600 让人去改一个改不动的东西。
//
// 实测（3060，Docker Desktop + Windows bind mount，2026-11-30）：
//
//	read http_token "tok-backup-164": token permissions are not 0600: 0777
//	docker exec ... chmod 600 /data/system/secrets/tok-backup-164
//	  → chmod: Operation not permitted
//
// 判据是文件系统魔数：只信任本机能自己执行权限的本地文件系统；
// 网络/共享/虚拟文件系统一律视为「没有这项信息」，与 Windows 原生版
// permsVerifiable()==false 同一个道理——不是放宽标准，是承认这里没有信息。
func fsEnforcesPerms(path string) bool {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		// 连文件系统都问不到（路径不存在等）：交给调用方按原有逻辑处理，
		// 这里返回 true 让「无法确认」偏向更严格的那一边。
		return true
	}
	return fsEnforcesPermsMagic(uint32(st.Type))
}

// fsEnforcesPermsMagic 是 fsEnforcesPerms 的纯函数内核，便于按魔数单测。
func fsEnforcesPermsMagic(magic uint32) bool {
	switch magic {
	case
		0x01021997, // 9p（V9FS_MAGIC：Docker Desktop / WSL 把 Windows 盘挂进来）
		0x65735546, // virtiofs（Docker Desktop 4.6+ 的另一种挂载）
		0x517b,     // smb
		0xff534d42, // cifs
		0xfe534d42, // smb2
		0x6969,     // nfs
		0x73717368: // squashfs（只读镜像层）
		// 这几种的共同点：mode 由挂载方合成或只读，本地无法用 chmod 改变，
		// 权限位不承载「谁能替换这个文件」的信息。
		return false
	}
	return true
}
