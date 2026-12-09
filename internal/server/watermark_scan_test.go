package server

import "testing"

// 水位只能推进到**本轮真正扫过的那个 head**。
//
// 踩过的坑：checkExternalUpdates 刷新完调用 rememberTreeHeads()，它重新
// 快照全部 head 再写水位。于是落在扫描窗口里的推进会被记成「已看过」，
// 而它的内容从没进过内存树，下一轮比对又看不出差异——那条分支一直隐形。
// 实测（2026-12-08，laptop）：main.chat 重扫要 55 秒，期间推的 main 和
// main.dev 就此消失，read 能读（走 git），ls 读不到（走内存树）。
//
// 症状不报错，只是搜不到，所以这里必须钉住。
func TestWatermarkOnlyAdvancesScannedHeads(t *testing.T) {
	srv := &Server{}
	proj := "BlackEggAI/zero"

	// 两条分支都在扫描窗口内推进了。
	current := map[string]branchHead{
		treeHeadKey(proj, "main"):     {Project: proj, Branch: "main", Commit: "aaaa"},
		treeHeadKey(proj, "main.dev"): {Project: proj, Branch: "main.dev", Commit: "bbbb"},
	}
	// 但本轮只来得及扫 main。
	srv.recordScannedHeads(current, map[string][]string{proj: {"main"}})

	if got, _ := srv.lastCommits.Load(treeHeadKey(proj, "main")); got != "aaaa" {
		t.Fatalf("扫过的分支水位应推进到 aaaa，实际 %v", got)
	}
	if got, ok := srv.lastCommits.Load(treeHeadKey(proj, "main.dev")); ok {
		t.Fatalf("没扫过的分支不该被记成已看过（否则它永久隐形），实际记成 %v", got)
	}

	// 下一轮比对必须仍然看得见 main.dev 变了。
	srv.lastCommits.Store(treeHeadKey(proj, "main"), "aaaa")
	if _, ok := srv.lastCommits.Load(treeHeadKey(proj, "main.dev")); ok {
		t.Fatal("main.dev 应仍被视为未处理")
	}
}
