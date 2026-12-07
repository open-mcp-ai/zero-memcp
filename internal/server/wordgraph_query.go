package server

import (
	"fmt"
	"math"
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

// queryTokens 从查询串里挑出「值得查联想」的词，并报告被藏起来的词。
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
//
// 第三层是词类闸（wordgraph.TopicReject）：虚词与切分碎片。
// 实测它们会产出整屏看着像词的噪音——[related to 为什] 是/可能/关键，
// [related to 围过] 仅不/儿包/尸字。判掉的词不静默消失：skipped
// 带回「词 → 原因」，由调用方明说「这几条我藏了」。
//
// 闸门在 limit 之前：否则碎片会占掉 5 个名额里的 3 个，真词进不来。
func (s *Server) queryTokens(query string, limit int) (tokens []string, skipped map[string]string) {
	return s.queryTokensFor(query, limit, wordgraph.Thresholds{})
}

// queryTokensFor 用调用方给的门槛过滤查询词。
func (s *Server) queryTokensFor(query string, limit int, th wordgraph.Thresholds) (tokens []string, skipped map[string]string) {
	raw := index.Tokenize(query)
	g := s.wordGraphNow()
	out := make([]string, 0, len(raw))
	seen := make(map[index.Token]bool, len(raw))
	for _, t := range raw {
		s := string(t)
		if seen[t] || !worthQuerying(s) {
			continue
		}
		seen[t] = true
		if g != nil {
			if why := g.TopicRejectWith(t, th); why != wordgraph.TopicOK {
				if skipped == nil {
					skipped = make(map[string]string, 2)
				}
				skipped[s] = why
				continue
			}
		}
		out = append(out, s)
		if len(out) >= limit {
			break
		}
	}
	return out, skipped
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

// relatedSkippedLine 把「被藏起来的查询词」渲染成一行。
//
// 为什么必须说出来：联想层是导航，藏掉一个词等于藏掉一条路。而
// 「这个词没有联想」与「我们判定它不值得查」对调用方是两件不同的事——
// 前者只能换个说法，后者说明这个说法本身切错了（围过 ⊂ 搜索范围过宽）。
// 一行说清哪个词、为什么，比让读者对着一屏碎片邻居猜便宜得多。
func relatedSkippedLine(skipped map[string]string) string {
	if len(skipped) == 0 {
		return ""
	}
	keys := make([]string, 0, len(skipped))
	for k := range skipped {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"("+topicRejectReason(skipped[k])+")")
	}
	return "[related skipped: " + strings.Join(parts, " ") + "]"
}

// topicRejectReason 把 wordgraph 的原因码翻成人话。
func topicRejectReason(code string) string {
	switch code {
	case wordgraph.TopicFuncWord:
		return "stop word"
	case wordgraph.TopicCrossBoundary:
		return "cross-boundary"
	case wordgraph.TopicFragment:
		return "fragment"
	}
	return code
}

// relatedLine 把一行的联想词渲染成「词(强度%)」。
//
// # 为什么显示百分比而不是原始权重
//
// 共现权重是 idf 加权和，无上界：同一个词内部能比大小，跨词读不出强弱——
// 实测「规则」的邻居在 1 万量级，「记忆」的邻居在 2.8 万量级，而
// 「装鱼」的只有几十。读者看到 28405 与 11377 会以为前者更重要，
// 实际上它们属于不同的查询词，量纲只在自己那一行里有意义。
//
// 归一成「相对该行最强的那个」之后，一行内的强弱一眼可读，跨行也不再
// 有假的比较——每行都是 100% 起步。
//
// # 为什么按 Kind 分别归一、并且分组显示
//
// 共现权重（idf 加权和）与语义权重（余弦 0..1）不能直接比大小，
// 包的文档里写死了这一条。一行里两种边混排时若用同一个分母，
// 语义边会整体被压成 0%。
//
// 所以两点一起做：各 Kind 各归一，并把同 Kind 的排在一起（共现在前）。
// 分组是必须的——百分比只在自己那一组里有意义，混排之后
// 「注入(100%) ~turn(100%)」会让人以为两者强度相同，而它们其实
// 连量纲都不一样。组内仍保持 RRF 的原始顺序。
func relatedLine(nbs []wordgraph.Neighbor) string {
	if len(nbs) == 0 {
		return ""
	}
	// 稳定排序：共现边在前，语义边在后，组内保持原顺序（RRF 排名）。
	ordered := make([]wordgraph.Neighbor, 0, len(nbs))
	for _, kind := range []wordgraph.Kind{wordgraph.KindCooccur, wordgraph.KindSemantic} {
		for _, nb := range nbs {
			if nb.Kind == kind {
				ordered = append(ordered, nb)
			}
		}
	}
	if len(ordered) != len(nbs) {
		// 出现了未知 Kind（将来加的边类型）：不排序，按原样显示。
		ordered = nbs
	}
	top := map[wordgraph.Kind]float32{}
	for _, nb := range nbs {
		if nb.Weight > top[nb.Kind] {
			top[nb.Kind] = nb.Weight
		}
	}
	parts := make([]string, 0, len(ordered))
	for _, nb := range ordered {
		mark := ""
		if nb.Kind == wordgraph.KindSemantic {
			mark = "~"
		}
		parts = append(parts, fmt.Sprintf("%s%s(%d%%)", mark, nb.Word, relatedPercent(nb.Weight, top[nb.Kind])))
	}
	return strings.Join(parts, " ")
}

// relatedPercent 把权重映射成 1..100 的整数百分比。
//
// 下限取 1 而不是 0：一条非零的边被显示成 0% 等于说「它不存在」，
// 而它明明在列表里——那是自相矛盾的输出。
func relatedPercent(w, top float32) int {
	if top <= 0 {
		return 100
	}
	p := int(math.Round(float64(w) / float64(top) * 100))
	if p < 1 {
		return 1
	}
	if p > 100 {
		return 100
	}
	return p
}
