package server

import (
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/index"
)

// 同轮折叠与内容折叠交织时，席位下标不能错位。
//
// 实测（2026-12-07，weftwork，狗粮）：早先 byTurn[turnKey] = len(seats)
// 写在 append **之前**。一条命中随后可能被内容折叠（continue，不 append），
// 于是 len(seats) 停在原地、byTurn 却指向一个尚不存在的席位。
// 同一轮的下一条再来时 seats[i] 就越界 panic——连查 18 个词时，
// 服务端在一次 recall 里崩掉整个请求（`index out of range [1] with length 1`）。
func TestFoldHitsSeatIndexSurvivesContentFold(t *testing.T) {
	const (
		turnA = "proj@main/record/2026-12-05/065/105153.744872-98-hostB"
		turnB = "proj@main/record/2026-12-05/067/111225.962806-397-hostB"
		turnC = "proj@main/record/2026-12-05/070/120000.000000-1-x"
	)
	// 触发顺序是关键：turnB 的**第一条**必须被内容折叠。
	// 旧代码在 append 之前写 byTurn[turnB] = len(seats)，
	// 而这条随后走了 continue（不 append），于是 byTurn[turnB]
	// 指向一个不存在的席位；turnB 的第二条再来就 seats[i] 越界。
	hits := []index.Hit{
		{Addr: turnA + "/t/000.md", Score: 100}, // 新席位 0，内容 "同一段"
		{Addr: turnB + "/t/000.md", Score: 99},  // 内容同为 "同一段" → 折叠，但轮次已登记
		{Addr: turnB + "/t/001.md", Score: 98},  // 同轮第二条 → 旧代码在此 panic
		{Addr: turnC + "/t/000.md", Score: 97},  // 新席位，内容不同
	}
	snip := func(h index.Hit) string {
		if h.Addr == turnC+"/t/000.md" {
			return "第三轮的正文"
		}
		return "同一段正文"
	}
	// 不能 panic 是这条测试的主要目的。
	kept, _, groups, turnGrps := foldHits(hits, 3, false, snip)
	if len(kept) != 2 {
		t.Fatalf("应有 2 席（A/B 内容相同合一，C 另占一席），实际 %d 席", len(kept))
	}
	if kept[0].Addr != turnA+"/t/000.md" || kept[1].Addr != turnC+"/t/000.md" {
		t.Fatalf("席位应是 A 与 C，实际 %s / %s", kept[0].Addr, kept[1].Addr)
	}
	// 被折掉的两条必须都出现在 dups 里，不能静默消失。
	folded := 0
	for _, g := range groups {
		folded += len(g)
	}
	for _, g := range turnGrps {
		folded += len(g)
	}
	if folded != len(hits)-len(kept) {
		t.Errorf("折叠数 %d，应为 %d（总数 %d - 席位数 %d）",
			folded, len(hits)-len(kept), len(hits), len(kept))
	}
	// 两种折叠必须分开记：turnB/t000 与 turnA/t000 内容相同（groups），
	// 而 turnB/t001 只是同一轮（turnGrps）。混在一起就等于
	// 对调用方说「t/108 和 t/059 内容相同」——而它们是两片不同的推理。
	turnFolded := 0
	for _, g := range turnGrps {
		turnFolded += len(g)
	}
	if turnFolded != 1 {
		t.Errorf("同轮折叠应为 1 条（turnB/t001），实际 %d", turnFolded)
	}
}
