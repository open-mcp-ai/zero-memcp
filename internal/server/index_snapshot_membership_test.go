package server

import (
	"path/filepath"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
	"github.com/open-mcp-ai/zero-memcp/internal/index"
)

// 自愈的判据必须是「逐条集合」，不能是「计数」。
//
// 2026-12-07 线上实测（weft 库 11,473 篇）就是这个形态，两个方向同时出问题：
//
//	索引有、树没有   BlackEggAI/weft@zero:weft/2026-12-07/037/061442.836743-1-laptop.md
//	树有、索引没有   BlackEggAI/weft@main:weft/2026-12-07/038/062203.865780-2-laptop.md
//
// 一进一出把计数拉平（11,473 == 11,473），于是「计数不等才自愈」这条判据
// 一次都没触发，两边都留在原地：
//
//   - 幽灵那条被 recall 排在第一名（52.74，高于第二名），read 报 not found，
//     snippet 是空串，调用方以为自己记错了；
//   - 缺的那条真数据 read 读得到、recall 永远搜不到——真数据不可检索更贵。
//
// 本测试只锁一件事：**计数相等、集合不等时也必须对齐**。
// 旧判据（count-only）在这里必然变红。
func TestHealByMembershipNotByCount(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "test", Cap: "rwx"})

	const keepMarker = "zzz-keep-alive-doc"
	const lostMarker = "zzz-lost-but-real-doc"

	for _, w := range []string{
		"write blackegg/me@fact:keep.md -- " + keepMarker,
		"write blackegg/me@fact:lost.md -- " + lostMarker,
	} {
		if _, err := callMCP(t, srv, tok, w); err != nil {
			t.Fatalf("%s: %v", w, err)
		}
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@fact -m seed"); err != nil {
		t.Fatalf("commit: %v", err)
	}

	// 造出线上那个形态：从索引里摘掉一条真数据，塞进一条树里没有的幽灵。
	// 一出一进，计数不变。
	idx := srv.idxNow()
	if !idx.Remove("blackegg/me@fact:lost.md") {
		t.Fatal("前置条件不成立：索引里没有 lost.md")
	}
	const ghost = "blackegg/me@fact:ghost-from-deleted-branch.md"
	idx.Add(ghost, "phantom-body-of-a-branch-that-no-longer-exists")

	if err := srv.saveIndexSnapshot(); err != nil {
		t.Fatalf("save snapshot: %v", err)
	}
	if err := srv.Close(); err != nil {
		t.Fatalf("close first server: %v", err)
	}

	// 断言写入磁盘的快照确实是「计数相等、集合不等」——
	// 否则这个测试会退化成「计数不等」那条早就覆盖过的情况，锁不住任何东西。
	dir := filepath.Join(dataDir, "system", "indexsnap")
	snap, err := index.OpenSnapshotFile(currentDataPath(t, dataDir))
	if err != nil {
		t.Fatalf("read index snapshot: %v", err)
	}
	defer snap.Close()
	trees, err := index.LoadTrees(dir)
	if err != nil {
		t.Fatalf("load tree snapshot: %v", err)
	}
	live := 0
	for _, ts := range trees {
		for _, b := range ts.Blocks {
			if !b.Hidden {
				live++
			}
		}
	}
	if snap.Docs() != live {
		t.Fatalf("前置条件不成立：计数已经不等了（索引 %d vs 树 %d），锁不住「计数相等」的情形",
			snap.Docs(), live)
	}
	inFile := map[string]bool{}
	for _, a := range snap.AllDocs() {
		inFile[a] = true
	}
	if !inFile[ghost] {
		t.Fatal("前置条件不成立：幽灵没进快照文件")
	}
	if inFile["blackegg/me@fact:lost.md"] {
		t.Fatal("前置条件不成立：真数据还在快照文件里")
	}

	restarted, err := New(Config{
		DataDir:     dataDir,
		ConfigFile:  filepath.Join(dataDir, "zero-memcp.toml"),
		Listen:      "127.0.0.1:0",
		EnforceAuth: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	waitIndexReady(t, restarted)

	docs := restarted.idxNow().AllDocs()
	if _, ok := docs[ghost]; ok {
		t.Fatalf("树里没有的幽灵仍留在索引里：recall 会命中、read 会报 not found。地址 %s", ghost)
	}
	if _, ok := docs["blackegg/me@fact:lost.md"]; !ok {
		t.Fatal("树里有、索引里没有的真数据没有被补回来：read 读得到但 recall 永远搜不到")
	}

	out, err := callMCP(t, restarted, tok, "recall "+lostMarker+" --scope blackegg/me@fact")
	if err != nil {
		t.Fatalf("recall: %v", err)
	}
	if !contains(out, lostMarker) {
		t.Fatalf("补回索引后仍然搜不到那条真数据：%s", out)
	}
}
