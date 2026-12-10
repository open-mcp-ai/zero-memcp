package main

// `zero-memcp daemon stdio` 的桥：把 stdin/stdout 上的 MCP JSON-RPC 转发到
// 本机 HTTP 端点。
//
// # 为什么要它
//
// dsh 的插件按 termcp 的形状配置：`mode: stdio` 时它 spawn 一个子进程，
// 用管道说话，不占端口、不需要 token、headless 也能用。zero-memcp 只有
// HTTP 传输，插件就只能写死 `http://127.0.0.1:1729` 并自己管凭证——
// 那是「另一个进程碰巧在同一台机器上」，不是集成。
//
// # 为什么不直接在服务端加 stdio 传输
//
// 那要重写传输层（服务端现在整条路径都假定有一个 http.ResponseWriter），
// 而收益只是「少一个监听端口」。桥是 200 行且不碰服务端一行代码：
// 同一份服务端同时服务 HTTP 客户端与 stdio 客户端。
//
// # 它不解释任何东西
//
// 每一行 stdin 原样 POST，每个响应原样写回 stdout，不解析 method、
// 不改 id、不看 result。客户端看到的与直连 HTTP 完全一致——
// 语义只存在于服务端一处。stdout 因此只有 MCP 消息，诊断一律走 stderr。
//
// 这个形状照 termcp 的 internal/mcpbridge（461 行，含 SSE 与重连）。
// 这里只保留 zero-memcp 实际需要的：streamable HTTP、无 SSE、单会话。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

const (
	// mcpSessionHeader 是 streamable HTTP 的会话头：initialize 的响应里给，
	// 之后每个请求都要带上。
	mcpSessionHeader = "Mcp-Session-Id"
	bridgeTimeout    = 120 * time.Second
)

// bridgeConfig 是一次桥接的参数。
type bridgeConfig struct {
	URL   string // 完整端点，例如 http://127.0.0.1:1729/mcp
	Token string // Bearer；空表示不带
	In    io.Reader
	Out   io.Writer
	Err   io.Writer
}

// runStdioBridge 一直转发到 stdin 关闭为止。
//
// 单 goroutine 串行：MCP 的 stdio 客户端本来就一次一条请求（收到响应才发
// 下一条），并发化只会让响应乱序，而乱序的 JSON-RPC 流没法对号。
func runStdioBridge(ctx context.Context, cfg bridgeConfig) error {
	if cfg.In == nil || cfg.Out == nil {
		return fmt.Errorf("bridge needs In and Out")
	}
	if cfg.Err == nil {
		cfg.Err = io.Discard
	}
	client := &http.Client{Timeout: bridgeTimeout}
	session := ""

	in := bufio.NewScanner(cfg.In)
	// 一条 grep 结果能有几百 KB，默认 64KB 的单行上限会直接截断，
	// 而截断后的 JSON 在服务端报的是「解析失败」——看不出是被截的。
	in.Buffer(make([]byte, 0, 64<<10), 8<<20)
	out := bufio.NewWriter(cfg.Out)
	defer out.Flush()

	for in.Scan() {
		line := bytes.TrimSpace(in.Bytes())
		if len(line) == 0 {
			continue
		}
		body, status, sid, err := postMCP(ctx, client, cfg, session, line)
		if sid != "" {
			session = sid
		}
		if err != nil {
			// 桥本身的错误（连不上、超时）必须回一条 JSON-RPC error，
			// 否则客户端在等一个永远不来的响应。
			body = jsonRPCError(line, err)
			status = 0
		}
		// 通知（没有 id）服务端回 202 且无正文：此时什么都不写，
		// 写一个空行会让客户端把它当成一条空消息。
		if status == http.StatusAccepted || len(bytes.TrimSpace(body)) == 0 {
			continue
		}
		if _, werr := out.Write(append(bytes.TrimSpace(body), '\n')); werr != nil {
			return werr
		}
		if ferr := out.Flush(); ferr != nil {
			return ferr
		}
	}
	return in.Err()
}

// postMCP 把一行 JSON-RPC 原样投给 HTTP 端点。
func postMCP(ctx context.Context, client *http.Client, cfg bridgeConfig, session string, line []byte) (body []byte, status int, newSession string, err error) {
	req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, bytes.NewReader(line))
	if rerr != nil {
		return nil, 0, "", rerr
	}
	req.Header.Set("Content-Type", "application/json")
	// 两个都声明：streamable HTTP 的规范名与旧写法，服务端认哪个都行。
	req.Header.Set("Accept", "application/json, text/event-stream")
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	if session != "" {
		req.Header.Set(mcpSessionHeader, session)
	}

	resp, derr := client.Do(req)
	if derr != nil {
		return nil, 0, "", derr
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return data, resp.StatusCode, "", fmt.Errorf("endpoint returned %d: %s",
			resp.StatusCode, strings.TrimSpace(string(data)))
	}
	return data, resp.StatusCode, resp.Header.Get(mcpSessionHeader), nil
}

// jsonRPCError 把桥的失败包成一条 JSON-RPC error，id 尽量沿用请求里的。
func jsonRPCError(line []byte, cause error) []byte {
	var probe struct {
		ID json.RawMessage `json:"id"`
	}
	id := json.RawMessage("null")
	if json.Unmarshal(line, &probe) == nil && len(probe.ID) > 0 {
		id = probe.ID
	}
	payload := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    -32000,
			"message": "zero-memcp bridge: " + cause.Error(),
		},
	}
	b, _ := json.Marshal(payload)
	return b
}

// bridgeToken 取本次桥接用的凭证。
//
// 顺序：显式 -token > 环境变量。没有凭证时不猜——服务端会回 401，
// 而 401 的消息里带着它自己认可的做法，比桥猜一个 token 有用。
func bridgeToken(explicit string) string {
	if explicit != "" {
		return explicit
	}
	return os.Getenv("ZERO_MEMCP_TOKEN")
}

// healthReachable 探一次 /health。
//
// 这是「实例在不在」的唯一可用判据：pidfile 只有 daemon start 会写，
// 而 serve 直接起的、systemd 起的、容器里的实例都没有它。
func healthReachable(healthURL string) bool {
	if healthURL == "" {
		return false
	}
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	res, err := client.Get(healthURL)
	if err != nil {
		return false
	}
	defer res.Body.Close()
	return res.StatusCode == http.StatusOK
}
