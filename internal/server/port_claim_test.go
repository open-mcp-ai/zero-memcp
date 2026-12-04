package server

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// listenFree 借一个空闲端口再还回去。
//
// 借还之间有一小段窗口可能被别人抢走——这个测试要的正是「抢占」本身，
// 所以窗口无害：抢走了就由第二个 New 报错，那也是它该报的。
func listenFree(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func writeMinimalConfig(t *testing.T, dir, dataDir string) string {
	t.Helper()
	path := filepath.Join(dir, "zero-memcp.toml")
	// 路径要按 TOML 基本字符串转义：Windows 的 C:\Users\... 里那对反斜杠
	// 在 TOML 里是转义符，不处理会得到
	//   unsupported escape sequence \U
	// （实测 CI windows）。ToSlash 一次解决：TOML 和 Windows API 都收 /。
	body := "[server]\ndata = \"" + filepath.ToSlash(dataDir) + "\"\nenforce_auth = false\n\n[[user]]\nname = \"zero\"\nroot = true\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// 实例互斥由端口承担：同一个端口上的第二个实例起不来，而且——
// 这是重点——它在**没有碰数据目录**之前就失败了。
//
// 早先这件事由 <data>/system/instance.lock 上的内核文件锁负责，拆掉的理由
// 见 New 里那段注释（Windows bind mount 不跨 VM 边界、Solaris/AIX/plan9
// 没有 syscall.Flock、以及那个总被人想去删的产物）。端口不属于文件系统，
// 也就没有这些分歧。
func TestPortClaimIsTheInstanceMutex(t *testing.T) {
	addr := listenFree(t)

	dirA := t.TempDir()
	dataA := filepath.Join(dirA, "data")
	cfgPathA := writeMinimalConfig(t, dirA, dataA)

	first, err := New(Config{DataDir: dataA, ConfigFile: cfgPathA, Listen: addr, ClaimListeners: true})
	if err != nil {
		t.Fatalf("第一个实例应当占住 %s: %v", addr, err)
	}
	defer func() { _ = first.Close() }()

	// 第二个实例：换一个全新的数据目录，同一个端口。
	dirB := t.TempDir()
	dataB := filepath.Join(dirB, "data")
	cfgPathB := writeMinimalConfig(t, dirB, dataB)

	second, err := New(Config{DataDir: dataB, ConfigFile: cfgPathB, Listen: addr, ClaimListeners: true})
	if err == nil {
		_ = second.Close()
		t.Fatalf("%s 已被占用，第二个实例不该起来", addr)
	}

	// 报错要说清两件事：大概率是另一个 zero-memcp，以及它自己在用哪份数据目录。
	// 只说 "address already in use" 的话，人会去查是不是别的程序抢了端口。
	for _, want := range []string{addr, "another zero-memcp", dataB} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("报错里应当出现 %q，实际: %v", want, err)
		}
	}

	// 端口是**在碰数据目录之前**占的：第二个实例连目录都不该建出来。
	// 否则「起不来」之前已经动过了 system/（首次启动会生成密钥与口令），
	// 而这正是当初要防的那件事。
	if _, statErr := os.Stat(dataB); !os.IsNotExist(statErr) {
		t.Fatalf("第二个实例在拿到端口之前就动了数据目录 %s: %v", dataB, statErr)
	}
}

// 释放之后端口必须能重新占住——否则一次崩溃就会让这个数据目录再也起不来。
func TestPortClaimIsReleasedOnClose(t *testing.T) {
	addr := listenFree(t)

	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	cfgPath := writeMinimalConfig(t, dir, data)

	first, err := New(Config{DataDir: data, ConfigFile: cfgPath, Listen: addr, ClaimListeners: true})
	if err != nil {
		t.Fatalf("第一次占端口失败: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("关闭第一个实例: %v", err)
	}

	second, err := New(Config{DataDir: data, ConfigFile: cfgPath, Listen: addr, ClaimListeners: true})
	if err != nil {
		t.Fatalf("关掉之后应当能重新占住 %s: %v", addr, err)
	}
	_ = second.Close()
}
