package server

import (
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/wordgraph"
)

// 同一真实词被滑窗切成的两片，联想行逐字相同时只留一行。
//
// 实测（2026-12-07，weft 库）：海马体 → 海马/马体，两行联想完全一样，
// 第二行零信息却占半屏。判据取「列表一样」而不是「是兄弟」：
// 搜索/范围 也是兄弟，但联想不同，两行都有用。
func TestRelatedDropsIdenticalRows(t *testing.T) {
	if neighborSig(nil) != "" {
		t.Fatal("空邻居列表的指纹应为空串")
	}
	same := func() []wordgraph.Neighbor {
		return []wordgraph.Neighbor{
			{Word: "咋样", Weight: 1}, {Word: "score", Weight: 0.99},
		}
	}
	if neighborSig(same()) != neighborSig(same()) {
		t.Fatal("同样的邻居列表应给出同样的指纹")
	}
	// 权重不同但词名相同也算同一行：权重差一点点的重复行同样是零信息。
	diffWeight := []wordgraph.Neighbor{
		{Word: "咋样", Weight: 0.5}, {Word: "score", Weight: 0.4},
	}
	if neighborSig(same()) != neighborSig(diffWeight) {
		t.Error("指纹不应包含权重")
	}
	// 词不同则指纹必须不同，否则会误折真有用的行。
	other := []wordgraph.Neighbor{{Word: "容器", Weight: 1}}
	if neighborSig(same()) == neighborSig(other) {
		t.Error("不同邻居列表给出了相同指纹")
	}
}
