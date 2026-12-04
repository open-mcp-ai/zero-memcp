package embed

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// 本文件实现「零配置自动发现嵌入服务」。
//
// # 它解决什么问题
//
// 拿到这个软件的人第一件事是配嵌入模型，而这一步的门槛最高：
// 他得知道要用 Ollama 或 OpenAI 兼容接口、知道端点在哪、知道模型名、
// 知道维度。任何一项填错，症状都是「语义搜索不出结果」——
// 而日志里只有一行 open embedder: ...
//
// 实测第一次跑起来的人会卡在这里几十分钟，甚至直接放弃。
//
// # 探测什么
//
// 只探**本机常见端口**，不发任何外部请求：
//
//	11434  Ollama 默认端口（最常见）
//	 8080  llama.cpp server / LocalAI / text-embeddings-inference
//	 8000  vLLM / FastAPI 常见端口
//	 3000  LM Studio 的 OpenAI 兼容口（有人改成 1234，那是它自己的默认）
//	 1234  LM Studio 默认
//
// 每个端点先试 OpenAI 兼容的 /v1/embeddings（覆盖面最广），
// 失败再试 Ollama 的 /api/embed。拿到向量才算发现成功——
// 「端口开着」不等于「这是个嵌入服务」。
//
// # 为什么不猜模型名
//
// 探测时必须发一个具体模型名。这里的做法是**先问后端它有什么**：
// Ollama 有 /api/tags，OpenAI 兼容有 /v1/models。拿到列表后按
// 已知的嵌入模型优先级挑一个。
//
// 两个都问不到才退回一组常见的名字挨个试。这条兜底是必要的：
// 有些部署（llama.cpp server 单模型模式）不实现 /v1/models。
//
// # 为什么按这个顺序挑模型
//
// bge-m3 排第一不是偏好，是实测：它在中文上表现最好，而且
// 1024 维对记忆体这种中等规模库是合适的。nomic / mxbai 次之。
// 排在前面的被选中后，用户不必知道这些名字。

// probeTarget 是一个待探测的本机端点。
type probeTarget struct {
	label    string // 诊断用名字，出现在日志与 status
	endpoint string // 基地址，不带路径
}

// defaultProbeTargets 是探测顺序。
//
// 只含本机地址：探测不该触发任何网络请求。
// 想让远端服务被发现，用配置或 ZERO_MEMCP_EMBED_ENDPOINT——
// 那是显式行为，不该靠猜。
func defaultProbeTargets() []probeTarget {
	return []probeTarget{
		{"ollama", "http://127.0.0.1:11434"},
		{"lm-studio", "http://127.0.0.1:1234"},
		{"localai", "http://127.0.0.1:8080"},
		{"vllm", "http://127.0.0.1:8000"},
		{"generic", "http://127.0.0.1:3000"},
	}
}

// knownEmbedModels 是挑模型时的优先级。
//
// 用前缀匹配而不是精确匹配：同一个模型有太多写法
// （bge-m3、bge-m3:latest、BAAI/bge-m3、bge-m3-fp16）。
var knownEmbedModels = []string{
	"bge-m3",
	"bge-large",
	"bge-base",
	"bge-small",
	"nomic-embed-text",
	"mxbai-embed-large",
	"snowflake-arctic-embed",
	"text-embedding-3-small",
	"text-embedding-3-large",
	"text-embedding-ada-002",
	"all-minilm",
	"e5-large",
	"gte-large",
}

// Discovered 是一次成功发现的结果。
type Discovered struct {
	Label    string // 后端名字（ollama / lm-studio / …）
	Endpoint string // 基地址
	Model    string // 实际用的模型名
	Dim      int    // 向量维度
	// Protocol 是 "openai" 或 "ollama"，记录这个后端是怎么通的。
	// 诊断时它决定「为什么换了模型就失效」。
	Protocol string
}

// String 给日志与 status 用。
func (d Discovered) String() string {
	return fmt.Sprintf("%s %s model=%s dim=%d (%s)", d.Label, d.Endpoint, d.Model, d.Dim, d.Protocol)
}

// ProviderConfig 把发现结果转成链配置。
func (d Discovered) ProviderConfig() ProviderConfig {
	return ProviderConfig{
		Label:    d.Label,
		Kind:     "http",
		Model:    d.Model,
		Dim:      d.Dim,
		Endpoint: d.Endpoint,
		Timeout:  10 * time.Second,
	}
}

// Discover 探测本机常见的嵌入服务，返回第一个可用的。
//
// 全部失败返回 nil, nil —— 「没找到」不是错误。调用方据此降级为
// 纯 BM25 检索，并在状态里说清「语义搜索未启用，因为没有找到嵌入服务」。
// 这是有意的：新用户第一次启动时机器上很可能什么都没装，
// 那时报错只会让人以为软件坏了。
//
// timeout 是**每个端点**的验模型预算，不是总预算。
//
// 0 表示 8 秒。为什么这么长：Ollama 第一次被问到某个模型时要把
// 权重读进内存，实测冷启动 1~3 秒，大模型更久。给短了会得到
// 「本机没有嵌入服务」这个**错误结论**——而调用方据此永久降级成
// 纯关键词检索，用户完全看不出为什么语义搜索不工作。
//
// 探活（列模型）另外用短超时 fastFail，见 probeOne：端口没开时要
// 立刻跳到下一个，那一步本来就不该等。
func Discover(timeout time.Duration) (*Discovered, error) {
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	var lastErr error
	for _, t := range defaultProbeTargets() {
		d, err := probeOne(t, timeout)
		if err != nil {
			lastErr = err
			continue
		}
		if d != nil {
			return d, nil
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, nil
}

// fastFail 是「这个端口上有没有服务」的预算。
//
// 与验模型的超时分开：端口没开时 TCP 立刻拒绝，根本用不到超时；
// 而端口开着却没响应（防火墙、进程卡死）时，等 8 秒是浪费——
// 后面还有四个端口要试。
const fastFail = 700 * time.Millisecond

// probeOne 试一个端点。返回 (nil, nil) 表示「这个端点不是嵌入服务」。
func probeOne(t probeTarget, timeout time.Duration) (*Discovered, error) {
	// 探活用短超时，验模型用长超时。两个 client 共用同一个
	// Transport 配置，区别只在 Timeout。
	newClient := func(d time.Duration) *http.Client {
		return &http.Client{
			Timeout: d,
			Transport: &http.Transport{
				// 本机回环不该走代理：环境里一旦有 HTTP_PROXY，
				// 对 127.0.0.1 的请求也会被塞进代理，每次多几秒。
				Proxy: nil,
			},
		}
	}
	client := newClient(fastFail)
	probeClient := newClient(timeout)

	// 先问「你有哪些模型」，再挑一个嵌入模型去试。
	// 顺序很重要：直接拿猜的名字去试，Ollama 会返回 404 并让人
	// 误以为服务不可用。
	var candidates []string
	if models, err := listOllamaModels(client, t.endpoint); err == nil {
		candidates = append(candidates, pickEmbedModels(models)...)
	}
	if models, err := listOpenAIModels(client, t.endpoint); err == nil {
		candidates = append(candidates, pickEmbedModels(models)...)
	}
	// 兜底：后端不实现 models 接口时（llama.cpp 单模型模式），
	// 拿常见名字直接试。只有前两条都失败才走到这里。
	if len(candidates) == 0 {
		candidates = []string{"bge-m3", "nomic-embed-text", "text-embedding-3-small"}
	}
	// 去重并保持优先级顺序。
	seen := make(map[string]bool, len(candidates))
	uniq := candidates[:0]
	for _, c := range candidates {
		if seen[c] {
			continue
		}
		seen[c] = true
		uniq = append(uniq, c)
	}

	probeText := "memory association probe"
	for _, model := range uniq {
		// OpenAI 兼容口优先：它的覆盖面最广，Ollama 自己也实现了它。
		if dim, err := probeOpenAI(probeClient, t.endpoint, model, probeText); err == nil && dim > 0 {
			return &Discovered{
				Label: t.label, Endpoint: t.endpoint,
				Model: model, Dim: dim, Protocol: "openai",
			}, nil
		}
		if dim, err := probeOllama(probeClient, t.endpoint, model, probeText); err == nil && dim > 0 {
			return &Discovered{
				Label: t.label, Endpoint: t.endpoint,
				Model: model, Dim: dim, Protocol: "ollama",
			}, nil
		}
	}
	return nil, nil
}

// pickEmbedModels 从模型列表里挑出嵌入模型，按已知优先级排序。
//
// 返回空表示「这个后端里没有任何看起来是嵌入模型的」——
// 那通常意味着它是个纯生成服务（比如只 pull 了 llama3），
// 此时不该把它当成嵌入后端。
func pickEmbedModels(models []string) []string {
	var out []string
	for _, want := range knownEmbedModels {
		for _, m := range models {
			if strings.HasPrefix(strings.ToLower(m), strings.ToLower(want)) {
				out = append(out, m)
			}
		}
	}
	// 已知列表里没有但名字带 embed 的也算——新模型层出不穷，
	// 不能让一份静态列表决定「能不能用」。
	for _, m := range models {
		lm := strings.ToLower(m)
		if strings.Contains(lm, "embed") {
			dup := false
			for _, o := range out {
				if o == m {
					dup = true
					break
				}
			}
			if !dup {
				out = append(out, m)
			}
		}
	}
	return out
}

// listOllamaModels 读 /api/tags。
func listOllamaModels(c *http.Client, endpoint string) ([]string, error) {
	resp, err := c.Get(strings.TrimRight(endpoint, "/") + "/api/tags")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	var body struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(body.Models))
	for _, m := range body.Models {
		if m.Name != "" {
			out = append(out, m.Name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// listOpenAIModels 读 /v1/models。
func listOpenAIModels(c *http.Client, endpoint string) ([]string, error) {
	resp, err := c.Get(strings.TrimRight(endpoint, "/") + "/v1/models")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(body.Data))
	for _, m := range body.Data {
		if m.ID != "" {
			out = append(out, m.ID)
		}
	}
	sort.Strings(out)
	return out, nil
}

// probeOpenAI 打一次 /v1/embeddings，返回维度。
func probeOpenAI(c *http.Client, endpoint, model, text string) (int, error) {
	payload, _ := json.Marshal(map[string]any{
		"model": model,
		"input": []string{text},
	})
	resp, err := c.Post(strings.TrimRight(endpoint, "/")+"/v1/embeddings", "application/json", bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return 0, fmt.Errorf("status %d", resp.StatusCode)
	}
	var body struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&body); err != nil {
		return 0, err
	}
	if len(body.Data) == 0 || len(body.Data[0].Embedding) == 0 {
		return 0, fmt.Errorf("empty embedding")
	}
	return len(body.Data[0].Embedding), nil
}

// probeOllama 打一次 /api/embed，返回维度。
func probeOllama(c *http.Client, endpoint, model, text string) (int, error) {
	payload, _ := json.Marshal(map[string]any{
		"model": model,
		"input": []string{text},
	})
	resp, err := c.Post(strings.TrimRight(endpoint, "/")+"/api/embed", "application/json", bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return 0, fmt.Errorf("status %d", resp.StatusCode)
	}
	var body struct {
		Embeddings [][]float32 `json:"embeddings"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&body); err != nil {
		return 0, err
	}
	if len(body.Embeddings) == 0 || len(body.Embeddings[0]) == 0 {
		return 0, fmt.Errorf("empty embedding")
	}
	return len(body.Embeddings[0]), nil
}
