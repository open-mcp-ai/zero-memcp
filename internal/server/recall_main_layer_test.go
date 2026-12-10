package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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

// main 分支单独占一路 RRF。
//
// 为什么需要这条测试：索引是全部分支的合集，而知识层（main 上的
// 04-names.md / SKILL.md / law/）只有几十篇，会话记录有十几万篇。
// 合成一条 list 排名次时，知识层永远排在几千名之后，被 limit 截断——
// 症状是「搜自己叫什么，返回的全是聊天记录」，而不是报错。
//
// 实测（2026-12-10，140762 篇）：查「我的名字是什么」，前 8 条全是
// sessions/ 与 thought/，main 上的 04-names.md 一条都没有。
func TestRecallMainBranchGetsOwnPath(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{Sub: "zero", Name: "boss", Cap: "rwx"})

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
			Addr string `json:"addr"`
		} `json:"hits"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body2); err != nil {
		t.Fatal(err)
	}

	var addrs []string
	for _, h := range body2.Hits {
		addrs = append(addrs, h.Addr)
	}
	found := false
	for _, a := range addrs {
		if strings.Contains(a, "names.md") {
			found = true
		}
	}
	if !found {
		t.Fatalf("main 上的 names.md 没进前 3：它被二十篇同词记录淹掉了。实际命中: %v", addrs)
	}
}
