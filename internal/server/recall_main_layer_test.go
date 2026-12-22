package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
)

// 空 cmd = 要指南。
//
// 工具声明里写着「an empty command shows the overview」，而 2026-12-10 的
// 会话实录里，模型第一步调 mem {"cmd":""} 拿到的是空文本——它只能改试
// status、再试 recall，两步白花。声明与行为不一致，这条测试钉住行为。
func TestEmptyCmdReturnsGuide(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "boss", Cap: "rwx"})

	out, err := callMCP(t, srv, tok, "")
	if err != nil {
		t.Fatalf("空 cmd 不该报错: %v", err)
	}
	// 指南里必然有动词表。钉一个动词名而不是整段文案：文案会改，
	// 「有没有给指南」不会。
	if !strings.Contains(out, "recall <text>") {
		t.Fatalf("空 cmd 应当返回动词表，实际 %d 字节: %q", len(out), out)
	}
}

// 分层是显式配置的：知识层单独占一路 RRF，不被会话记录淹掉。
//
// 索引是全部分支的合集，而知识层（main 上的 04-names.md / SKILL.md /
// law/）只有几十篇，会话记录有十几万篇。合成一条榜单排名次时，知识层
// 永远排在几千名之后被 limit 截断——症状不是报错，是「搜自己叫什么，
// 返回的全是聊天记录」。实测（2026-12-10，140762 篇）：前 8 条全是
// sessions/ 与 thought/，main 上的 04-names.md 一条都没有。
//
// 解法是拆榜：每张榜的名次各自从 1 起算，再按 RRF 融合。
//
// **分层必须写在配置里。** 早先这里靠一个内置默认（{knowledge,
// branch="main"} + {all}），那等于把一个写死的分支名从代码搬进了
// 默认值——分支叫 main.record 或 trunk 的库，那一层永远匹配不到，
// 不报错，只是静默失效。所以这条测试自己声明它要的那一层，
// 这也正是使用者要做的事。
func TestConfiguredScopeLiftsKnowledgeAboveRecords(t *testing.T) {
	dataDir := t.TempDir()
	cfg := `
[server]
data = "__DATA__"
default_branch = "zero"

[index]
enabled = true
async = false

# 知识层：main 分支的全部内容，单独一榜。
# 顺序即优先级——窄的写前面，宽的（all）写后面。
[[index.scope]]
name   = "knowledge"
branch = "main"

[[index.scope]]
name = "all"

[[user]]
name = "zero"
root = true

[[project]]
name  = "blackegg/me"
owner = "zero"
mode  = "rwxr-xr-x"
`
	cfg = strings.ReplaceAll(cfg, "__DATA__", filepath.ToSlash(dataDir))
	if err := osWrite(filepath.Join(dataDir, "zero-memcp.toml"), cfg); err != nil {
		t.Fatal(err)
	}
	srv, err := New(Config{
		DataDir:      dataDir,
		ConfigFile:   filepath.Join(dataDir, "zero-memcp.toml"),
		Listen:       "127.0.0.1:0",
		IndexEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	dataDir2 := dataDir
	tok := mintRestricted(t, dataDir2, auth.Claims{Sub: "zero", Name: "boss", Cap: "rwx"})

	// main 上的那一篇：知识层，查询词只出现一次。
	if _, err := callMCPWithVars(t, srv, tok, "write blackegg/me@main/names.md -- $BODY",
		map[string]string{"BODY": "名字是简。"}); err != nil {
		t.Fatal(err)
	}
	// 别的分支上二十篇：查询词反复出现，全局排名会把 main 那篇挤出前 12
	// （limit=3 时全局只取 limit*4=12 条）。
	body := strings.Repeat("名字", 40)
	for i := 0; i < 20; i++ {
		if _, err := callMCPWithVars(t, srv, tok, fmt.Sprintf("write blackegg/me@chat/%02d.md -- $BODY", i),
			map[string]string{"BODY": body}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@main"); err != nil {
		t.Fatal(err)
	}
	if _, err := callMCP(t, srv, tok, "commit blackegg/me@chat"); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/recall", srv.handleRecall)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/recall", strings.NewReader(`{"text":"名字","limit":3}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("/recall 失败: %v %v", err, resp)
	}
	defer resp.Body.Close()
	var body2 struct {
		Hits []struct {
			Addr  string  `json:"addr"`
			Score float64 `json:"score"`
		} `json:"hits"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body2); err != nil {
		t.Fatal(err)
	}

	if len(body2.Hits) < 2 {
		t.Fatalf("命中太少，无法判断分层是否生效: %v", body2.Hits)
	}
	var addrs []string
	for _, h := range body2.Hits {
		addrs = append(addrs, h.Addr)
	}

	// 正确行为：拆榜之后，知识层那一篇必须在榜上——它只有一篇、在自己
	// 那张榜里排第 1，按 RRF 与全局第 1 名同分。全局排名下它被二十篇
	// 同词记录淹到第 12 名之外，limit=3 根本取不到。
	kn := -1
	for i, a := range addrs {
		if strings.Contains(a, "names.md") {
			kn = i
			break
		}
	}
	if kn < 0 {
		t.Fatalf("知识层那一篇不在命中里——分层没生效，它被同词记录淹掉了。命中: %v", addrs)
	}
	// 而且它与第 1 名同分：这正是「拆榜按名次，不按分数」的定义。
	// 若不相等，说明实现拿全局名次在比，分层只是把结果重新排了一下。
	if body2.Hits[kn].Score != body2.Hits[0].Score {
		t.Fatalf("知识层第 1 名应与全局第 1 名同分（RRF 按名次），实际 %.6f vs %.6f",
			body2.Hits[kn].Score, body2.Hits[0].Score)
	}
	// 其余命中仍来自会话记录：拆榜提上来一层，不是把别的分支屏蔽掉。
	if !strings.Contains(addrs[0], "@chat:") && !strings.Contains(addrs[1], "@chat:") {
		t.Fatalf("除知识层外仍应有 chat 分支的命中，实际: %v", addrs)
	}
}
