package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
	"github.com/open-mcp-ai/zero-memcp/internal/index"
)

func testTok(t *testing.T, dataDir string) string {
	t.Helper()
	return mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "test", Cap: "rwx"})
}

// 索引内容一个字没变时，快照不该被重写。
//
// 这是实测出来的：线上 24 小时写了 33 次快照（中位间隔 13.7 分钟），
// 每次 205 MB，合计 6.6 GB 写盘，而 87554 docs / 572065 terms 一个
// 字节都没变。快照是启动加速不是持久化，重写一份一模一样的只是磨损磁盘。
func TestIndexSnapshotSkippedWhenUnchanged(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := testTok(t, dataDir)

	if _, err := callMCP(t, srv, tok, "write blackegg/me@fact:snap.md -- zzz-idempotent-snapshot"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@fact -m seed"); err != nil {
		t.Fatalf("commit: %v", err)
	}

	binPath := filepath.Join(dataDir, "system", "indexsnap", "index-data.bin")

	if err := srv.saveIndexSnapshot(); err != nil {
		t.Fatalf("first save: %v", err)
	}
	st1, err := os.Stat(binPath)
	if err != nil {
		t.Fatalf("第一次该写出快照: %v", err)
	}

	// 隔开时间戳：靠 mtime 区分「重写了」和「没碰」。
	time.Sleep(20 * time.Millisecond)

	if err := srv.saveIndexSnapshot(); err != nil {
		t.Fatalf("second save: %v", err)
	}
	st2, err := os.Stat(binPath)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if !st2.ModTime().Equal(st1.ModTime()) {
		t.Fatalf("内容没变却重写了快照：mtime %v -> %v（线上代价是每 13.7 分钟 205 MB）",
			st1.ModTime(), st2.ModTime())
	}
}

// 内容变了就必须写——判据不能宽到把真改动也吞掉。
func TestIndexSnapshotWrittenWhenChanged(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := testTok(t, dataDir)

	if _, err := callMCP(t, srv, tok, "write blackegg/me@fact:a.md -- zzz-before-change"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@fact -m seed"); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := srv.saveIndexSnapshot(); err != nil {
		t.Fatalf("first save: %v", err)
	}
	binPath := filepath.Join(dataDir, "system", "indexsnap", "index-data.bin")
	st1, err := os.Stat(binPath)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}

	if _, err := callMCP(t, srv, tok, "write blackegg/me@fact:b.md -- zzz-after-change"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@fact -m more"); err != nil {
		t.Fatalf("commit: %v", err)
	}
	time.Sleep(20 * time.Millisecond)

	if err := srv.saveIndexSnapshot(); err != nil {
		t.Fatalf("second save: %v", err)
	}
	st2, err := os.Stat(binPath)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if st2.ModTime().Equal(st1.ModTime()) {
		t.Fatal("内容变了却没重写快照——下次启动会少一篇文档")
	}
}

// 退出路径必须强制写：维护环靠指纹跳过「没变」的快照，
// 而发版恰好是「停旧进程 → 启新进程」，那一次才是快照的主路径。
func TestIndexSnapshotForcedOnShutdown(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := testTok(t, dataDir)

	if _, err := callMCP(t, srv, tok, "write blackegg/me@fact:a.md -- zzz-shutdown"); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@fact -m seed"); err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := srv.saveIndexSnapshot(); err != nil {
		t.Fatalf("first save: %v", err)
	}
	binPath := filepath.Join(dataDir, "system", "indexsnap", "index-data.bin")
	st1, err := os.Stat(binPath)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	time.Sleep(20 * time.Millisecond)

	if err := srv.saveIndexSnapshotForced(true); err != nil {
		t.Fatalf("forced save: %v", err)
	}
	st2, err := os.Stat(binPath)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if st2.ModTime().Equal(st1.ModTime()) {
		t.Fatal("退出路径被指纹拦住了——发版后下次启动要全量冷建")
	}
}

// 指纹必须与树的顺序无关：treeList 的顺序不保证稳定，
// 按顺序哈希会让同一份内容算出两个指纹，等于没有指纹。
func TestSnapshotFingerprintOrderIndependent(t *testing.T) {
	tree := func(branch string, n int) index.TreeSnapshot {
		return index.TreeSnapshot{
			Project: "zero", Branch: branch,
			Blocks:  make([]index.BlockSnapshot, n),
		}
	}
	mk := func(a, b index.TreeSnapshot) snapshotFingerprint {
		return fingerprintOf(&index.SnapshotHeader{
			Heads: map[string]string{"zero@main": "aaa", "weft@main.record": "bbb"},
			Docs:  30, Terms: 100,
		}, []index.TreeSnapshot{a, b})
	}
	if x, y := mk(tree("main", 10), tree("rec", 20)), mk(tree("rec", 20), tree("main", 10)); x != y {
		t.Fatalf("顺序不同算出不同指纹：%+v vs %+v——treeList 顺序不稳就等于没有指纹", x, y)
	}
	// 块数变了必须变：head 没动但同一提交下增删了文件。
	if x, y := mk(tree("main", 3), tree("rec", 20)), mk(tree("main", 4), tree("rec", 20)); x == y {
		t.Fatal("块数不同却算出同一指纹——增删文件会被当成没变")
	}
	// docs/terms 变了必须变。
	base := fingerprintOf(&index.SnapshotHeader{Heads: map[string]string{"z@m": "a"}, Docs: 1, Terms: 1}, nil)
	if base == fingerprintOf(&index.SnapshotHeader{Heads: map[string]string{"z@m": "a"}, Docs: 2, Terms: 1}, nil) {
		t.Fatal("docs 变了指纹没变")
	}
	// head 动了必须变。
	if base == fingerprintOf(&index.SnapshotHeader{Heads: map[string]string{"z@m": "b"}, Docs: 1, Terms: 1}, nil) {
		t.Fatal("head 动了指纹没变")
	}
}
