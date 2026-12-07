package wordgraph

import (
	"strconv"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/index"
)

// 门槛必须是「查的时候读」，不是「建图时定死」——否则按 role 调档
// 就成了「重启才生效」，而重启一个 8 万篇的库要几分钟。
func TestNeighborsWithHonorsThresholds(t *testing.T) {
	// q 取拉丁词、候选取中文二元组：这一支正好由 MinIndependentLife 判。
	// 候选只在 q 的篇里出现（df - cooc = 0），门槛调到 0 就留下、调到 99 就丢掉。
	docs := map[string][]index.Token{}
	for i := 0; i < 40; i++ {
		docs[strconv.Itoa(i)] = []index.Token{
			"alpha", "两门", "别的", index.Token("t" + strconv.Itoa(i)),
		}
	}
	g, err := New(Options{
		MinDF: 2, MinIDF: 0, SemanticMinDF: 2,
		TopK: 10, CooccurTopK: 10, SemanticDocs: 1,
	}, newFakeCorpus(docs), nil)
	if err != nil {
		t.Fatal(err)
	}

	loose := DefaultThresholds()
	loose.MinIndependentLife = 0
	strict := DefaultThresholds()
	strict.MinIndependentLife = 99

	got := g.NeighborsWith("alpha", loose)
	want := g.NeighborsWith("alpha", strict)
	if len(want) >= len(got) {
		t.Fatalf("门槛收紧后邻居数应当变少：松 %d，紧 %d\n松: %v\n紧: %v", len(got), len(want), got, want)
	}

	// SetThresholds 只改默认：Neighbors（不带门槛）跟着变，
	// 而显式传门槛的调用不受影响。
	g.SetThresholds(strict)
	if n := len(g.Neighbors("alpha")); n != len(want) {
		t.Fatalf("SetThresholds 之后的默认邻居数 = %d，要 %d", n, len(want))
	}
	if n := len(g.NeighborsWith("alpha", loose)); n != len(got) {
		t.Fatalf("显式传门槛的调用被默认值影响了：%d，要 %d", n, len(got))
	}
}

// 零值阈值补默认值：调用方只写它关心的那一档，其余不漂。
func TestThresholdsZeroValueFallsBack(t *testing.T) {
	d := DefaultThresholds()
	got := Thresholds{FragmentRatio: 0.9}.normalized()
	if got.FragmentRatio != 0.9 {
		t.Fatalf("写到的字段被默认值覆盖了：%v", got.FragmentRatio)
	}
	if got.FragmentSample != d.FragmentSample || got.MinIdenticalDocFreq != d.MinIdenticalDocFreq {
		t.Fatalf("没写到的字段没有回落到默认值：%+v", got)
	}
	// 越界值也回落到默认值，而不是带着 1.5 去算出负数 allowMiss。
	if bad := (Thresholds{FragmentRatio: 1.5}).normalized(); bad.FragmentRatio != d.FragmentRatio {
		t.Fatalf("越界的 frag_ratio 没被挡住：%v", bad.FragmentRatio)
	}
}

// 零值 Thresholds 不能把进程带走。
//
// 实测（本仓库）：server 侧一处调用传了 `wordgraph.Thresholds{}`，
// FragmentSample=0 让 stride 除零，一次 recall 直接 panic
// （integer divide by zero，栈在 isFragmentQueryWith）。
// 门槛是「可选覆盖」的语义，零值必须是「用默认」而不是「用 0」。
func TestZeroThresholdsDoNotPanic(t *testing.T) {
	docs := map[string][]index.Token{}
	for i := 0; i < 40; i++ {
		docs[strconv.Itoa(i)] = []index.Token{"记忆", "忆体", "体和", index.Token("t" + strconv.Itoa(i))}
	}
	g, err := New(Options{MinDF: 2, MinIDF: 0, SemanticMinDF: 2, TopK: 5, CooccurTopK: 5}, newFakeCorpus(docs), nil)
	if err != nil {
		t.Fatal(err)
	}
	// 三个入口都得活着，且结果与默认门槛一致。
	if got, want := g.TopicRejectWith("体和", Thresholds{}), g.TopicReject("体和"); got != want {
		t.Fatalf("零值门槛的判定与默认不同：%q vs %q", got, want)
	}
	if got, want := len(g.NeighborsWith("记忆", Thresholds{})), len(g.Neighbors("记忆")); got != want {
		t.Fatalf("零值门槛的邻居数与默认不同：%d vs %d", got, want)
	}
	_ = g.isFragmentQueryWith("体和", 12, Thresholds{})
}
