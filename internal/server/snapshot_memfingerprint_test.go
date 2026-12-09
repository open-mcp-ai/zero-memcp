package server

import (
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/index"
)

// TestFingerprintChangesOnRewrite 钉住「改写文档必须改指纹」。
//
// # 这个坑的真实后果
//
// 指纹里只有 docs/terms + 各分支 head/块数。而**改写**一篇已存在的
// 文档在 docs 上是抵消的：基座侧墓碑 -1、mem 层 +1，总数不变。
// 于是「mem 层堆了几万篇改写」这件事在指纹上完全看不出来，维护环
// 每次都判定「内容没变」，直接跳过保存。
//
// 而 mem 层的唯一出口就是保存快照（写新基座 → 收缩 mem）。跳过保存
// 等于 mem 层只进不出。2026-12-08 线上实测：外部 head 变化刷新 19
// 条分支，mem 层涨到 1223 MB 不动，进程从 2.6 GB 涨到 5.1 GB 后被
// OOM 杀掉，日志里没有任何错误——只有一行 "index snapshot unchanged"。
//
// 修法是把 mem 篇数编进指纹：改写等于改指纹，快照自己会作废重写。
func TestFingerprintChangesOnRewrite(t *testing.T) {
	hdr := &index.SnapshotHeader{Docs: 140047, Terms: 413990}
	snaps := []index.TreeSnapshot{{
		Project: "p", Branch: "b",
		Blocks: []index.BlockSnapshot{{Path: "a"}, {Path: "b"}},
	}}

	// 同一份内容，mem 层篇数不同 → 指纹必须不同。
	before := fingerprintOf(hdr, snaps).withMem(0)
	after := fingerprintOf(hdr, snaps).withMem(71804)

	if before == after {
		t.Fatal("改写 71804 篇后指纹没变：mem 层将永远不收缩（线上实测涨到 5.1 GB 被 OOM）")
	}

	// 反过来：mem 篇数相同、内容相同 → 指纹必须相同，否则每 10 分钟白写 566 MB。
	again := fingerprintOf(hdr, snaps).withMem(71804)
	if after != again {
		t.Fatal("同样的内容算出了两个指纹：快照会被无谓地反复重写")
	}
}
