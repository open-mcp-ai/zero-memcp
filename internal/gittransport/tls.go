package gittransport

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// TLSConfig 描述与对端通信时的证书与信任约束。
//
// 为什么不用系统 CA 兜底：
// 两个 memory 节点之间同步，通常是跨机器、跨内网甚至是跨云的。
// 依赖公网 CA 既需要配域名，又容易被伪造证书劫持。
// 我们采用与 SSH host_key 一样的显式 Pin：直接比对对端证书的 SHA-256，
// 或者挂私有自签 CA，绝不做 InsecureSkipVerify。
type TLSConfig struct {
	// CAPath 指向受信任的私有 CA 或对端自签证书。
	CAPath string
	// Pin 是对端叶子证书 DER 的 SHA-256 指纹（hex，可含冒号），优先级高于 CA。
	Pin string
}

// syncTransportPool 保存**可复用**的连接池，按 TLS 配置分桶。
//
// 为什么要有它（2026-11-29 实测，笔记本对 3060）：
//
// 连接池是 http.Transport 的属性，不是 http.Client 的。早先
// NewSyncClient 每次调用都 `&http.Transport{...}` 造一个新的，于是：
//
//	syncWorkWithRemote  每轮同步一个新池  → 每轮必开新 TCP
//	streamPeerEvents    每次重连一个新池  → 每 2 秒必开新 TCP
//
// 池一扔，复用就不可能。对端**静默丢包**（不是 RST）时每条连接要等满
// 15 秒拨号超时，而订阅重连最小间隔是 2 秒、两个项目 —— 15÷2×2 ≈ 15 条
// socket 同时卡在 SYN_SENT，实测正好 12 条，把 macOS 的网络缓冲堆满，
// 连 ping 都报 "No buffer space available"。
//
// 这里缓存的是 **Transport**（池的载体），不是 Client。Client 只是包装，
// 每次照样新建并单独设 Timeout —— 否则 syncWorkWithRemote 给共享 Client
// 改 Timeout 就是数据竞争。用 sync.Map：本仓全局禁用 Mutex/RWMutex。
var syncTransportPool sync.Map // key: string(tlsConfigKey) -> *http.Transport

// tlsConfigKey 把 TLS 配置压成一个可比较的键。
// 只在配置真正不同时才会分到不同的池。
func tlsConfigKey(cfg TLSConfig) string {
	return cfg.CAPath + "\x00" + strings.ToLower(strings.ReplaceAll(cfg.Pin, ":", ""))
}

// NewTLSClient 构建一个带私有证书或指纹校验的 HTTP 客户端。
func NewTLSClient(cfg TLSConfig, timeout time.Duration) (*http.Client, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	tlsConf := &tls.Config{
		MinVersion: tls.VersionTLS12,
	}

	if cfg.Pin != "" {
		expectedPin := normalizePin(cfg.Pin)
		if len(expectedPin) != 64 {
			return nil, fmt.Errorf("tls_pin must be a 64-char hex SHA-256 fingerprint, got %q", cfg.Pin)
		}
		// 指纹校验接管证书链验证：
		tlsConf.InsecureSkipVerify = true
		tlsConf.VerifyPeerCertificate = func(rawCerts [][]byte, verifiedChains [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errors.New("peer did not present any TLS certificate")
			}
			sum := sha256.Sum256(rawCerts[0])
			gotPin := hex.EncodeToString(sum[:])
			if gotPin != expectedPin {
				return fmt.Errorf("TLS certificate pin mismatch: expected %s, got %s", expectedPin, gotPin)
			}
			return nil
		}
	} else if cfg.CAPath != "" {
		caData, err := os.ReadFile(cfg.CAPath)
		if err != nil {
			return nil, fmt.Errorf("read tls_ca %s: %w", cfg.CAPath, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caData) {
			return nil, fmt.Errorf("no valid certificates found in tls_ca %s", cfg.CAPath)
		}
		tlsConf.RootCAs = pool
	}

	key := tlsConfigKey(cfg)
	tr, _ := syncTransportPool.LoadOrStore(key, &http.Transport{
		TLSClientConfig:       tlsConf,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	})
	return &http.Client{
		Timeout:   timeout,
		Transport: tr.(*http.Transport),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

// NewSyncClient 给「命令流同步」用的 HTTP 客户端。
//
// 与 NewTLSClient 的区别在超时语义，而这个区别是实测撞出来的
// （2026-11-23 写后即时推送上线当天）：
//
//	批量推送一个请求要等对端把整批命令应用完才返回响应头。
//	111 条命令在 ARM 备份节点上超过 20 秒，于是每一轮都
//	"context deadline exceeded"，而重试只等下一轮轮询——
//	远端永远追不上，且失败原因只有一行超时。
//
// 所以这里既不用 Client.Timeout（整请求预算），也不用
// ResponseHeaderTimeout（它会在对端安静的整个算包期把连接掐掉，
// 而那段安静完全正常）：统一改成「连续多久没有字节流动」判死，
// 见 idle.go。连不上仍然要快速失败，所以拨号超时保留得很短。
func NewSyncClient(cfg TLSConfig) (*http.Client, error) {
	base, err := NewTLSClient(cfg, time.Minute)
	if err != nil {
		return nil, err
	}
	base.Timeout = 0
	// 这一行在过去会**扔掉刚建好的池**：stallTransport 每次返回新的
	// *http.Transport，而池是 Transport 的属性。同步与订阅都走这条路，
	// 于是「每轮同步一条新连接、每 2 秒重连一条新连接」。
	// 按 TLS 配置分桶缓存，池才真的存在。
	key := "stall\x00" + tlsConfigKey(cfg)
	tr, _ := syncTransportPool.LoadOrStore(key, stallTransport(DefaultStallTimeout))
	base.Transport = tr.(*http.Transport)
	return base, nil
}

func normalizePin(pin string) string {
	pin = strings.ToLower(strings.TrimSpace(pin))
	pin = strings.TrimPrefix(pin, "sha256:")
	pin = strings.ReplaceAll(pin, ":", "")
	return pin
}
