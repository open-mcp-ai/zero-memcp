package gittransport

import (
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// 两次分别构建的同步客户端必须复用同一条 TCP 连接。
//
// 这是 2026-11-29 那次「macOS 网络缓冲被堆满」的根因回归测试。
//
// 连接池是 http.Transport 的属性，不是 http.Client 的。早先
// syncWorkWithRemote（每轮同步）和 streamPeerEvents（每次重连）都调用
// NewSyncClient，而它每次都造一个新 Transport —— 池随客户端一起被扔掉，
// 复用永远不可能。对端静默丢包时，订阅重连最小间隔 2 秒、拨号超时 15 秒、
// 两个项目，15÷2×2 ≈ 15 条 socket 同时卡在 SYN_SENT（实测 12 条），
// 把网络缓冲占满，连 ping 都报 "No buffer space available"。
//
// 所以这个测试数的不是耗时、不是状态码，是**服务端接受了几条连接**：
// 两次请求、两条连接 = 池没生效；两次请求、一条连接 = 池生效。
func TestSyncClientsShareTransportPool(t *testing.T) {
	var conns int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			w.Write([]byte("ok"))
		}),
	}
	go srv.Serve(&countConns{Listener: ln, n: &conns})
	defer srv.Close()

	cfg := TLSConfig{} // 明文：本测试只关心连接复用，不关心 TLS

	for i := range 2 {
		c, err := NewSyncClient(cfg)
		if err != nil {
			t.Fatalf("第 %d 次 NewSyncClient: %v", i+1, err)
		}
		resp, err := c.Get("http://" + ln.Addr().String() + "/")
		if err != nil {
			t.Fatalf("第 %d 次请求: %v", i+1, err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	// 连接归还到池是异步的，给一点时间让复用真正发生，但断言的是
	// 「连接数」而不是「多快」——慢不会让这个测试变绿或变红。
	time.Sleep(100 * time.Millisecond)

	if got := atomic.LoadInt32(&conns); got != 1 {
		t.Fatalf("两次同步客户端应复用同一条连接，服务端实际接受了 %d 条——"+
			"Transport 又变成每次新建了？", got)
	}
}

// countConns 数服务端接受过多少条 TCP 连接。
type countConns struct {
	net.Listener
	n *int32
}

func (c *countConns) Accept() (net.Conn, error) {
	conn, err := c.Listener.Accept()
	if err == nil {
		atomic.AddInt32(c.n, 1)
	}
	return conn, err
}
