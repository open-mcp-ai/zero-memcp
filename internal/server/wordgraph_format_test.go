package server

import (
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/wordgraph"
)

// 联想行显示「相对强度」而不是原始权重。
//
// 原始权重跨词不可比：实测「规则」的邻居在 1 万量级、「记忆」的邻居在
// 2.8 万量级、而「装鱼」的只有几十。读者看到 28405 与 11377 会以为
// 前者更重要，实际它们只在自己那一行里有意义。
func TestRelatedLineShowsRelativeStrength(t *testing.T) {
	line := relatedLine([]wordgraph.Neighbor{
		{Word: "注入", Weight: 11377.57, Kind: wordgraph.KindCooccur},
		{Word: "rules", Weight: 10869.18, Kind: wordgraph.KindCooccur},
		{Word: "判断", Weight: 1137.7, Kind: wordgraph.KindCooccur},
	})
	want := "注入(100%) rules(96%) 判断(10%)"
	if line != want {
		t.Fatalf("得到 %q，要 %q", line, want)
	}
	if strings.Contains(line, "11377") {
		t.Fatalf("不该再出现原始权重：%q", line)
	}
}

// 两种边量纲不同，必须各归一：否则余弦 0..1 会被共现的上万权重压成 0%。
func TestRelatedLineNormalizesPerKind(t *testing.T) {
	line := relatedLine([]wordgraph.Neighbor{
		{Word: "近似", Weight: 0.91, Kind: wordgraph.KindSemantic},
		{Word: "注入", Weight: 10000, Kind: wordgraph.KindCooccur},
		{Word: "稍微", Weight: 0.45, Kind: wordgraph.KindSemantic},
	})
	// 语义边带 ~ 标记、在自己的量纲里归一，并且排在共现边之后
	// （两组的百分比只有各自组内可比）。
	want := "注入(100%) ~近似(100%) ~稍微(49%)"
	if line != want {
		t.Fatalf("得到 %q，要 %q", line, want)
	}
}

// 非零的边不能显示成 0%：那等于说「它不存在」，而它明明在列表里。
func TestRelatedPercentFloorIsOne(t *testing.T) {
	if got := relatedPercent(1, 10000); got != 1 {
		t.Fatalf("万分之一的边应显示 1%%，得到 %d", got)
	}
	if got := relatedPercent(0, 100); got != 1 {
		t.Fatalf("权重为 0 的边也只能落到下限 1%%，得到 %d", got)
	}
	if got := relatedPercent(5, 0); got != 100 {
		t.Fatalf("分母为 0 时退回 100%%，得到 %d", got)
	}
}
