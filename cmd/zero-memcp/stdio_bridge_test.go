package main

// stdio 桥的自检：不连真实服务，用 httptest 起一个假的 MCP 端点。
//
// 验的是「会悄悄错」的那几处：
//   - 会话头有没有在 initialize 之后带上（漏了的话服务端每个请求都要重开会话）
//   - 通知（没有 id、服务端回 202）不能写空行给客户端
//   - 桥自己失败时要回一条 JSON-RPC error，不能让客户端等一个不来的响应
//   - 超长一行不能被 Scanner 截断（截断后的 JSON 报的是「解析失败」，
//     看不出是被截的）

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBridgeForwardsAndKeepsSession(t *testing.T) {
	// 用 channel 而不是 Mutex 收观测值：桥是串行转发（一个 goroutine 逐行处理），
	// 而 handler 跑在服务端的 goroutine 里——channel 同时解决了「拿到结果」和
	// 「两边看见同一份数据」两件事，不需要锁。
	sessions := make(chan string, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sessions <- r.Header.Get(mcpSessionHeader)
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Method == "initialize" {
			w.Header().Set(mcpSessionHeader, "sess-42")
			w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`))
			return
		}
		if req.ID == nil {
			// 通知：202 + 无正文
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Write([]byte(`{"jsonrpc":"2.0","id":2,"result":{"ok":true}}`))
	}))
	defer srv.Close()

	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize"}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	err := runStdioBridge(context.Background(), bridgeConfig{
		URL: srv.URL, In: strings.NewReader(in), Out: &out,
	})
	if err != nil {
		t.Fatalf("bridge: %v", err)
	}

	lines := nonEmptyLines(out.String())
	if len(lines) != 2 {
		t.Fatalf("通知不该产生输出行：期望 2 行（initialize + tools/list），实际 %d：%q", len(lines), out.String())
	}
	if !strings.Contains(lines[0], `"id":1`) || !strings.Contains(lines[1], `"id":2`) {
		t.Fatalf("响应顺序被打乱：%q", lines)
	}

	close(sessions)
	var gotSession []string
	for s := range sessions {
		gotSession = append(gotSession, s)
	}
	if len(gotSession) != 3 {
		t.Fatalf("服务端应收到 3 个请求，实际 %d", len(gotSession))
	}
	if gotSession[0] != "" {
		t.Errorf("initialize 之前不该带会话头，实际 %q", gotSession[0])
	}
	for i, s := range gotSession[1:] {
		if s != "sess-42" {
			t.Errorf("第 %d 个后续请求应带上会话头 sess-42，实际 %q", i+2, s)
		}
	}
}

func TestBridgeReportsUnreachableEndpoint(t *testing.T) {
	var out bytes.Buffer
	// 127.0.0.1:1 不会有服务在听。
	err := runStdioBridge(context.Background(), bridgeConfig{
		URL: "http://127.0.0.1:1/mcp",
		In:  strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/list"}` + "\n"),
		Out: &out,
	})
	if err != nil {
		t.Fatalf("桥本身不该返回错误（它要把错误写进 JSON-RPC）：%v", err)
	}
	line := nonEmptyLines(out.String())
	if len(line) != 1 {
		t.Fatalf("应回一条 JSON-RPC error，实际 %d 行：%q", len(line), out.String())
	}
	var resp struct {
		ID    any `json:"id"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(line[0]), &resp); err != nil {
		t.Fatalf("不是合法 JSON：%v (%q)", err, line[0])
	}
	if resp.Error == nil {
		t.Fatalf("应带 error 字段：%q", line[0])
	}
	if resp.ID != float64(7) {
		t.Errorf("id 要沿用请求里的 7，实际 %v", resp.ID)
	}
	if !strings.Contains(resp.Error.Message, "bridge") {
		t.Errorf("错误信息应指明是桥的问题，实际 %q", resp.Error.Message)
	}
}

// 超长一行必须原样穿过。默认的 Scanner 上限是 64KB，而一条 grep 结果
// 轻易超过它——截断后服务端报「解析失败」，看不出是被截的。
func TestBridgePassesLongLines(t *testing.T) {
	const size = 200 << 10
	received := make(chan int, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received <- len(readAll(t, r))
		w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	defer srv.Close()

	big := strings.Repeat("x", size)
	req := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"mem","arguments":{"cmd":"` + big + `"}}}`

	var out bytes.Buffer
	if err := runStdioBridge(context.Background(), bridgeConfig{
		URL: srv.URL, In: strings.NewReader(req + "\n"), Out: &out,
	}); err != nil {
		t.Fatalf("bridge: %v", err)
	}
	if got := <-received; got != len(req) {
		t.Fatalf("服务端应收到完整的 %d 字节，实际 %d（被截断了）", len(req), got)
	}
}

func nonEmptyLines(s string) []string {
	var out []string
	sc := bufio.NewScanner(strings.NewReader(s))
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for sc.Scan() {
		if t := strings.TrimSpace(sc.Text()); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func readAll(t *testing.T, r *http.Request) []byte {
	t.Helper()
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(r.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
	return buf.Bytes()
}
