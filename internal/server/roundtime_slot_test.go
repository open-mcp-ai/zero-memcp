package server

import (
	"testing"
	"time"
)

// 新布局的文件名是内容哈希，没有 HHMMSS。时间必须从槽目录取，
// 否则同一天的所有条目都塌到 00:00:00，log 的「按时间」变成「按路径」。
func TestRoundTimeFallsBackToSlotDir(t *testing.T) {
	// 槽 101 × 10 分钟 = 16:50
	got := roundTime("thought/2026-12-05/101/e6b5202901d4e45c.md")
	want := time.Date(2026, 12, 5, 16, 50, 0, 0, time.Local)
	if !got.Equal(want) {
		t.Fatalf("新布局取时刻：got %v，want %v", got, want)
	}
	// 槽 000 = 当天 00:00
	if g := roundTime("qa/2026-12-05/000/abc.md"); !g.Equal(time.Date(2026, 12, 5, 0, 0, 0, 0, time.Local)) {
		t.Fatalf("槽 000：got %v", g)
	}
	// 老布局的文件名自带 HHMMSS，必须仍然优先于槽号（精度更高）。
	if g := roundTime("thought/2026-10-24/076/141837.765000-2-laptop.md"); !g.Equal(time.Date(2026, 10, 24, 14, 18, 37, 0, time.Local)) {
		t.Fatalf("老布局被槽号覆盖了：got %v", g)
	}
	// 没有日期目录：取不到时刻，返回零值让调用方回落。
	if g := roundTime("README.md"); !g.IsZero() {
		t.Fatalf("无日期不该给出时刻：got %v", g)
	}
}
