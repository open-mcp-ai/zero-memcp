package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
)

// 写入必须落成新布局：<桶>/<日期>/<槽>/<id>.md + node/blob + node/chain。
//
// 这条测试钉住的是「洗出来的数据」与「以后写进去的数据」同构。
// 不同构的代价是读取侧要为每种摆法各写一遍，而漏掉的那一种不会报错，
// 只会「查不到」——2026-12-11 实测：服务在读新布局，写入还在产出
// sessions/<sid>/<日期>/<槽>/<轮次>/{q,a,src}，于是新写的记忆在时间轴、
// 召回、出处里全都不存在。
func TestRoundWritesNewLayout(t *testing.T) {
	srv, c := newScopeTestServer(t)

	q := "落盘验证这一条会不会进新布局"
	a := "会由 round 写进注入点"
	thought := "先想一下这段推理会被切成独立的一片"
	// 落点不带子树：桶就是布局，挂到子目录等于把桶挤到子目录下面。
	_, err := srv.execTermVars("round BlackEggAI/zero@main --session probe-1 $ROUND",
		map[string]string{"ROUND": roundJSON(t, map[string]any{"q": q, "a": a, "t": []string{thought}})},
		nil, Viewer{}, c)
	if err != nil {
		t.Fatalf("round 失败: %v", err)
	}

	repo, err := srv.projects.Get("BlackEggAI/zero")
	if err != nil {
		t.Fatal(err)
	}

	// 1. 问答是一份原文，前缀判桶进 qa。
	qaBody := "**问**：" + q + "\n\n**答**：" + a
	qaID := wantID(qaBody)
	qaPath := ""
	files := listPaths(t, repo)
	for _, f := range files {
		if strings.HasSuffix(f, "/"+qaID+".md") {
			qaPath = f
		}
	}
	if qaPath == "" {
		t.Fatalf("没找到 qa 块 %s.md，树里的文件: %v", qaID, files)
	}
	if !strings.HasPrefix(qaPath, "qa/") {
		t.Fatalf("问答应落在 qa/ 桶下，实际 %s", qaPath)
	}
	// 路径形状：qa/<YYYY-MM-DD>/<三位槽>/<id>.md
	parts := strings.Split(qaPath, "/")
	if len(parts) != 4 || len(parts[1]) != 10 || len(parts[2]) != 3 {
		t.Fatalf("路径形状该是 qa/<日期>/<槽>/<id>.md，实际 %s", qaPath)
	}
	if body, _ := repo.Read("main", qaPath); string(body) != qaBody {
		t.Fatalf("原文必须与写入一致（不加任何信封）\n得到: %q\n想要: %q", body, qaBody)
	}

	// 2. 思维链片进 thought 桶，且与问答同一个日期槽。
	tID := wantID("# Reasoning\n\n" + thought)
	tPath := ""
	for _, f := range files {
		if strings.HasSuffix(f, "/"+tID+".md") {
			tPath = f
		}
	}
	if !strings.HasPrefix(tPath, "thought/") {
		t.Fatalf("思维链片该落在 thought/ 下，实际 %q", tPath)
	}
	qp := strings.SplitN(qaPath, "/", 4)
	tp := strings.SplitN(tPath, "/", 4)
	if qp[1] != tp[1] || qp[2] != tp[2] {
		t.Fatalf("同一轮该共享日期槽: qa=%s t=%s", qaPath, tPath)
	}

	// 3. 出处：node/blob 里有 occurrence，不再是 .meta。
	raw, err := repo.Read("main", "node/blob/"+qaID+".json")
	if err != nil {
		t.Fatalf("没有 node/blob/%s.json: %v", qaID, err)
	}
	var nb nodeBlob
	if err := json.Unmarshal(raw, &nb); err != nil {
		t.Fatalf("blob 不是合法 JSON: %v", err)
	}
	if len(nb.Occurrences) != 1 {
		t.Fatalf("该有 1 条出现，实际 %d", len(nb.Occurrences))
	}
	if nb.Occurrences[0].Session != "probe-1" {
		t.Fatalf("出处里的 session 丢了: %+v", nb.Occurrences[0])
	}
	if !strings.HasPrefix(nb.Occurrences[0].Origin, "BlackEggAI/zero@main:") {
		t.Fatalf("出处 origin 该带完整地址，实际 %q", nb.Occurrences[0].Origin)
	}

	// 4. 链：link=write_declared（写入时声明，不是事后猜）。
	if len(nb.Chains) != 1 {
		t.Fatalf("该挂在 1 条链上，实际 %v", nb.Chains)
	}
	craw, err := repo.Read("main", "node/chain/"+nb.Chains[0]+".json")
	if err != nil {
		t.Fatalf("没有 node/chain/%s.json: %v", nb.Chains[0], err)
	}
	var ch nodeChain
	if err := json.Unmarshal(craw, &ch); err != nil {
		t.Fatalf("chain 不是合法 JSON: %v", err)
	}
	if ch.Link != "write_declared" || ch.Confidence != 1 {
		t.Fatalf("写入时知道的链必须是 write_declared/1.0，实际 %s/%v", ch.Link, ch.Confidence)
	}
	if ch.QA != blockHash(qaBody) || len(ch.Thoughts) != 1 || ch.Thoughts[0] != blockHash("# Reasoning\n\n"+thought) {
		t.Fatalf("链没把这一轮的部件连起来: %+v", ch)
	}

	// 5. 老布局的残留一个都不许有。
	for _, f := range files {
		if strings.HasPrefix(f, "sessions/") {
			t.Fatalf("还在写老布局: %s", f)
		}
		if strings.HasSuffix(f, ".meta") || strings.HasSuffix(f, "/src.md") {
			t.Fatalf("新布局不该再有 .meta / src.md: %s", f)
		}
	}
}

// 同一份内容写两次：正文只存一份，出处多一条。
//
// 这不是省存储（git 自己会认），是为了让重试与重复投递不产生第二个路径——
// 路径是索引与时间轴的坐标，长出第二个就等于同一件事被记了两遍。
func TestSameContentDedupesToSameID(t *testing.T) {
	srv, c := newScopeTestServer(t)
	body := "同一段正文"
	payload := roundJSON(t, map[string]any{"a": body})
	for _, sid := range []string{"s1", "s2"} {
		if _, err := srv.execTermVars("round BlackEggAI/zero@main --session "+sid+" $ROUND",
			map[string]string{"ROUND": payload}, nil, Viewer{}, c); err != nil {
			t.Fatal(err)
		}
	}

	repo, _ := srv.projects.Get("BlackEggAI/zero")
	id := wantID("**答**：" + body)
	files := listPaths(t, repo)
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "/"+id+".md") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("同一份内容该只有 1 个路径，实际 %d", n)
	}
	raw, err := repo.Read("main", "node/blob/"+id+".json")
	if err != nil {
		t.Fatalf("没有 node/blob/%s.json: %v；树里的文件: %v", id, err, files)
	}
	var nb nodeBlob
	_ = json.Unmarshal(raw, &nb)
	if len(nb.Occurrences) != 2 {
		t.Fatalf("两次写入该留下 2 条出现记录，实际 %d", len(nb.Occurrences))
	}
}

// 内容 id = sha256(正文去掉尾部换行) 的前 16 位。
//
// 这个算法是从洗出来的 65,438 份数据反推的（抽查 200 条全中），
// 不是自己定的。改它就等于让新老数据的同一份内容算出两个 id。
func TestBlockIDMatchesWashedData(t *testing.T) {
	// 库里真实的一条：thought/2026-12-01/023/00009d71c21ff2a6.md
	// 原样 sha256 是 668977b6…，去掉尾部换行后才是 00009d71c21ff2a6。
	body := "# Reasoning\n\n想要的东西\n\n---\n\n收尾。\n"
	sum := sha256.Sum256([]byte(body))
	raw := hex.EncodeToString(sum[:])
	if blockHash(body) == raw {
		t.Fatal("blockHash 必须去掉尾部换行，否则与洗出来的数据对不上")
	}
	if blockHash(body+"\n\n") != blockHash(body) {
		t.Fatal("尾部换行不影响 id：库里存的都带一个 \\n，算哈希时不算它")
	}
	if len(contentID(body)) != 16 {
		t.Fatalf("id 该是 16 位，实际 %d", len(contentID(body)))
	}
	if bucketOf(body) != bucketThought {
		t.Fatalf("# Reasoning 开头该进 thought，实际 %s", bucketOf(body))
	}
}

// 分桶只看正文首个特征行。
func TestBucketOf(t *testing.T) {
	cases := map[string]string{
		"# Reasoning\n…":                 bucketThought,
		"**问**：在吗":                       bucketQA,
		"**答**：在":                        bucketQA,
		"inbox/qq evt=private:1/2":       bucketMsg,
		"ref: BlackEggAI/weft@main/2026": bucketRef,
		"# 记忆入口与唤醒":                      bucketDoc,
		"随便一段话":                          bucketDoc,
	}
	for body, want := range cases {
		if got := bucketOf(body); got != want {
			t.Fatalf("%q 该进 %s，实际 %s", body, want, got)
		}
	}
}

// nodeBlobAddrOf 从一条记忆的地址推出它的出处节点地址。
//
// 新布局里出处不再与正文同名（`.meta` 侧挂），而是按内容哈希收在
// node/blob/<id>.json。id 就是正文文件名去掉 .md。
func nodeBlobAddrOf(addr string) string {
	seg := addr
	if i := strings.LastIndex(seg, "/"); i >= 0 {
		seg = seg[i+1:]
	}
	return "node/blob/" + strings.TrimSuffix(seg, ".md") + ".json"
}

// listPaths 取分支上全部路径。
func listPaths(t *testing.T, repo *gitstore.Repo) []string {
	t.Helper()
	entries, err := repo.List("main")
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Path)
	}
	return out
}

// wantID 是测试自己的独立实现：故意不复用 contentID，
// 免得两边一起写错还互相印证。
func wantID(body string) string {
	sum := sha256.Sum256([]byte(strings.TrimRight(body, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}

func roundJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var _ = time.Now
