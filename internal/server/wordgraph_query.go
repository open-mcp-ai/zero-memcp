package server

import (
	"sort"
	"strings"
	"unicode"

	"github.com/open-mcp-ai/zero-memcp/internal/index"
	"github.com/open-mcp-ai/zero-memcp/internal/wordgraph"
)

// relatedPerWord 是每个查询词最多带出的联想词个数。
//
// 8 是个经验折中：实测「装鱼」的前 8 个邻居已经把整件事的
// 关键概念覆盖住（违规/骂人/吧务/鱼），再多就开始出现「是」、
// 「的」这类被 idf 加权压得不够的低信息词。
const relatedPerWord = 8

// stripNoGraphFlag 摘掉 --no-graph，返回剩余串与是否禁用联想。
//
// 为什么要一个开关：「关掉联想」是调用方的正当需求（它只要地址、
// 不要额外的 token 开销），而且排障时要能把「联想层」这一层
// 单独摘掉看召回本身。加一个 flag 比加一个配置项便宜——
// 配置项要重启，flag 不要。
func stripNoGraphFlag(s string) (rest string, noGraph bool) {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return s, false
	}
	out := fields[:0]
	for _, f := range fields {
		if f == "--no-graph" {
			noGraph = true
			continue
		}
		out = append(out, f)
	}
	if !noGraph {
		return s, false
	}
	return strings.Join(out, " "), true
}

// queryTokens 从查询串里挑出「值得查联想」的词。
//
// 规则与索引的 Tokenize 保持一致（中文二元组、字母数字整词小写），
// 但多滤两层：
//
//   - 单个汉字丢掉：单字在中文里太泛，「的」的邻居整库都是。
//   - 纯数字丢掉：`2026`、`11` 的邻居是日期，不是概念。
//
// 为什么不复用 Tokenize 后再筛：Tokenize 会把整句话切成几十个
// 二元组（「我被装鱼」→ 我被/被装/装鱼），其中真正是「概念」的
// 只有少数几个。联想层只要那几个，全查一遍会把输出撑爆。
func queryTokens(query string, limit int) []string {
	raw := index.Tokenize(query)
	out := make([]string, 0, len(raw))
	seen := make(map[index.Token]bool, len(raw))
	for _, t := range raw {
		s := string(t)
		if seen[t] || !worthQuerying(s) {
			continue
		}
		seen[t] = true
		out = append(out, s)
		if len(out) >= limit {
			break
		}
	}
	return out
}

// worthQuerying 判断一个索引词值不值得去查联想。
func worthQuerying(s string) bool {
	if s == "" {
		return false
	}
	var han, digit, other int
	for _, r := range s {
		switch {
		case unicode.Is(unicode.Han, r):
			han++
		case unicode.IsDigit(r):
			digit++
		default:
			other++
		}
	}
	// 单个汉字：太泛。
	if han == 1 && other == 0 && digit == 0 {
		return false
	}
	// 纯数字：那是日期或计数。
	if digit > 0 && han == 0 && other == 0 {
		return false
	}
	// 太短：单个字母没有语义。
	if han == 0 && other+digit < 2 {
		return false
	}
	return true
}

// relatedKeys 返回联想结果里查询词的稳定顺序。
//
// 为什么不直接 range map：map 遍历顺序随机，同一个查询两次执行
// 输出顺序不同。对「人看的输出」这不只是不美观——调用方/测试
// 想比对两段文本时会一直失败，而且看不出为什么。
//
// 名字不与 opsync.go 的 sortedKeys 冲突：那个处理 map[string]bool，
// 语义不同（一个是事件类型集合，一个是查询词），不该合并。
func relatedKeys(m map[string][]wordgraph.Neighbor) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
