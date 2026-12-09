package server

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/open-mcp-ai/termcp/term"
)

// 入口规整：把调用方的值与语法分开，剩下的都交给 termcp。
//
// # 这里只做一件事
//
// 补齐 termcp 不管、却会让调用方悄悄写错的那条：行内引用必须独成词、且
// 必须已声明。拼错的变量名静默当字面量处理，后果是那个字面量被当成正文
// 存进记忆库——而调用方以为写进去的是值。
//
// # 这里不再做什么
//
// 早先这里有四段「旧写法 → termcp 形状」的转换（`-- 内联正文`、`@<sess>`
// 位置参数、`diff a -> b`、`remote-key put <n> -- $KEY`）。适配 termcp 之后
// 对外的写法本身就是它认得的形态，这些转换全部删除：
//
//	put [<tree>] [--session S] $TEXT   正文只能是一个引用（PayloadVar 强制）
//	ref <tree> <addr>                  引用写入是独立动词，不再借 put --ref
//	diff/cp/mv a --to b                `->` 在 shell 语法里是重定向符
//	remote-key put --name <n> $KEY     位置参数与引用不能同 payload
//
// 曾经还有第五段：给 `put $TEXT` 补一个 ~NOMEMTREE~ 哨兵。
//
// 那是 #296 的绕行——TargetOptional 与 payload 组合时，单个引用被当成
// target 消费掉，payload 变空（`deploy $1` 报 Target="make release"、
// payload 空，成功，无报错，值放错了字段）。rc.2 已修：单独的整引用现在
// 落到 payload。2026-12-08 摘掉哨兵跑全量测试 363.9s 全绿，
// 于是整段删除——一个绕行留在原地，下一次读它的人会以为问题还在。

// payloadVerbs 是 payload 动词：它们的正文只能是一个引用。
var payloadVerbs = map[string]bool{
	"put": true, "write": true, "apply": true, "replace": true,
	"round":      true,
	"remote-key": true, "remote-secret": true,
}

// readArgsArg 把 MCP 层的 args 拆成位置值与命名值。
//
// 两种形状都收，因为调用方两种都写：
//
//	["first", "second"]        -> $1, $2
//	{"q": "…", "a": "…"}     -> $q, $a（并进 vars）
//
// 为什么对象要并进 vars 而不是自己再建一张表：$NAME 的插入规则由引用本身
// 决定，与值来自哪张表无关（termcp 的 Subst 就是这个语义）。两张表只是
// 两种拼写，下游只认一张。
//
// 纯数字 key 必须拒：$1 是位置引用，一个叫 "1" 的名字没有任何引用能到达。
// 静默接受它等于接受一个永远用不上的值，而调用方以为它生效了。
func readArgsArg(raw json.RawMessage, vars map[string]string) ([]string, map[string]string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, vars, nil
	}
	var list []any
	if err := json.Unmarshal(raw, &list); err == nil {
		out := make([]string, len(list))
		for i, v := range list {
			s, verr := argValueText(v)
			if verr != nil {
				return nil, nil, fmt.Errorf("args[%d]: %w", i, verr)
			}
			out[i] = s
		}
		return out, vars, nil
	}
	var table map[string]any
	if err := json.Unmarshal(raw, &table); err != nil {
		return nil, nil, fmt.Errorf("args must be a list (positional: $1, $2 …) or an object by name ($q, $a …), got %s", strings.TrimSpace(string(raw)))
	}
	if vars == nil {
		vars = make(map[string]string, len(table))
	}
	for k, v := range table {
		if isPositionalKey(k) {
			return nil, nil, fmt.Errorf("args key %q looks positional: $%s is the %sth value of a list, so this entry names nothing a reference can reach; write args: [\"first\", \"second\"] for positionals, or give it a non-numeric name", k, k, k)
		}
		if _, dup := vars[k]; dup {
			return nil, nil, fmt.Errorf("args[%q] is already defined in vars; a name may appear in one table only", k)
		}
		s, verr := argValueText(v)
		if verr != nil {
			return nil, nil, fmt.Errorf("args[%q]: %w", k, verr)
		}
		vars[k] = s
	}
	return nil, vars, nil
}

// argValueText 把一个 JSON 值写成引用展开后的文本。
//
// 字符串原样（调用方写的字节，不加引号不转义）；其它值取紧凑 JSON。
// 这个规则与 termcp 一致，两边不能有两套——同一份 payload 在两处
// 得到不同文本，调用方永远查不出哪个是对的。
func argValueText(v any) (string, error) {
	if s, ok := v.(string); ok {
		return s, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("value cannot be written as JSON: %w", err)
	}
	return string(b), nil
}

// isPositionalKey 判断一个 key 是否与位置引用撞名。
func isPositionalKey(k string) bool {
	if k == "" {
		return false
	}
	if _, err := strconv.Atoi(k); err != nil {
		return false
	}
	return true
}

// bagPayload 回答：这一调是不是「一个不带引用的动词 + 一整张表就是载荷」。
//
// 规则收得很紧，因为猜错的代价不对称：猜对了省一次拼串，猜错了
// 就把参数当正文写进库。三条同时成立才算：
//
//  1. cmd 里没有任何 $（一旦有引用，调用方已经在说「这个值放哪里」）；
//  2. cmd 是单句，首词是 round；
//  3. args 是一个非空对象。
//
// 第 2 条只要求**首词**，不要求整行只有一个词：round 的载荷本来
// 就是一张有字段的表，后面的 flag（--session、--at）不会让它变成
// 别的东西——表在 round 这个位置上只有一个读法。
//
// 数组不走这条路：位置值的个数与含义由动词自己定义，一个三元素
// 数组到底是 (q,a,t) 还是别的，只有动词知道，边界层不猜。
func bagPayload(cmd string, raw json.RawMessage) (string, bool) {
	trimmed := strings.TrimSpace(cmd)
	if strings.ContainsRune(trimmed, '$') || strings.ContainsAny(trimmed, ";\n") {
		return "", false
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 || fields[0] != "round" {
		return "", false
	}
	body := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(body, "{") {
		return "", false
	}
	var table map[string]any
	if err := json.Unmarshal(raw, &table); err != nil || len(table) == 0 {
		return "", false
	}
	return body, true
}

// normalizeTermInput 把一行的 vars/args 装配成 term.Subst，并做上面几件事。
func normalizeTermInput(cmd string, vars map[string]string, args []string) (string, term.Subst, error) {
	sub := term.Subst{
		Named: make(map[string]string, len(vars)),
		Pos:   append([]string(nil), args...),
	}
	for k, v := range vars {
		sub.Named[k] = encodeDataWord(v)
	}
	// 位置参数是**数据通道**：值从这里进来，就不该再被当成语法读。
	//
	// 为什么必须在这里动手：termcp 替换完引用之后，拍平层拿到的
	// 只剩一串裸词，`grep $1` + args=["--at"] 与 `grep --at`
	// 长得一模一样——而前者是数据、后者是开关写错了。
	// 这个区别只在**替换表**里还活着，出了这张表就永久丢了。
	//
	// 所以值一旦以 - 开头，就先编码成惰性原子；动词用
	// restorePayload 还原。`grep -z foo` 里的 -z 是调用方直接写在
	// cmd 里的，不经过这张表，仍然会被报成未知开关——那是对的。
	for i := range sub.Pos {
		sub.Pos[i] = encodeDataWord(sub.Pos[i])
	}

	// `--` 之后全是字面量（POSIX 约定）。
	//
	// 为什么由这里做而不是改 termcp 语法：`--` 是**调用方**的约定，
	// 语法层不需要知道它。放到语法层等于让每个动词重新学一遍
	// 「这句的 -- 是不是数据」，而它本来就该是「到此为止，后面全是数据」。
	//
	// 实测症状（2026-12-07）：库内容一大半是命令行开关，
	// `grep -- "--at"` 却报「a reference fills a VALUE」——调用方要搜的
	// 恰好是语法自己。库最常存的东西，工具最搜不了。
	cmd, sub.Pos = dashDashToArgs(cmd, sub.Pos)

	if err := validateReferences(cmd, vars, args); err != nil {
		return "", term.Subst{}, err
	}

	// 规整顺序有讲究：
	//	1. scope 折叠：先把 `--scope a||b` 收掉，否则 `||` 会被当成语句分隔符；
	//	2. 箭头归一：`mv a -> b` → `mv a --to b`；
	//	3. 多余 `--` 剥离：`write p $X` 前的 `--` 不是 flag。
	cmd = protectLayeredScope(cmd)
	cmd = normalizeArrowSeparator(cmd)
	cmd = stripStrayDashBeforeRef(cmd)
	return cmd, sub, nil
}

// arrowVerbs 是以 `--to` 声明目标的动词。
//
// 它们的语法在三种地方出现过三种写法：
//
//	grammar 声明   --to     （能被解析的那一个）
//	help 概览      --to
//	help <verb>    ->       （教的是一个解析层根本不认的形式）
//
// issue #7：按 `help mv` 写命令的调用方 100% 失败，而报错还把 `>` 解释成
// shell 重定向（一个与 mv 语义无关的概念），接着又在 usage 行里继续教 `->`。
// 文档正在教一个会被自己拒掉的写法。
//
// 修法：把 `->` 也认下来（它是内部动词、历史文档、人的肌肉记忆共用的形状），
// 归一成 `--to` 后再进解析器。两种写法从此都真能执行。
var arrowVerbs = map[string]bool{"cp": true, "mv": true, "diff": true, "archive": true}

// normalizeArrowSeparator 把目标动词里的独立词 `->` 换成 `--to`。
//
// 只在两种情况下动手，其余原样保留：
//   - 该分句的动词在 arrowVerbs 里；
//   - `->` 是一个**独立词**（两侧是空白或行首尾）。
//
// 内容里绝不会出现 `->`：正文只能走 vars/args，从不参与解析。
func normalizeArrowSeparator(cmd string) string {
	if !strings.Contains(cmd, "->") {
		return cmd
	}
	var out []string
	changed := false
	for _, raw := range splitStatements(cmd) {
		fields := strings.Fields(raw)
		if len(fields) == 0 || !arrowVerbs[fields[0]] {
			out = append(out, raw)
			continue
		}
		for i, f := range fields {
			if f == "->" {
				fields[i] = "--to"
				changed = true
			}
		}
		out = append(out, strings.Join(fields, " "))
	}
	if !changed {
		return cmd
	}
	return joinWithOperators(cmd, out)
}

// stripStrayDashBeforeRef 去掉 payload 动词里紧跟在引用前的那个 `--`。
//
// issue #8：`help write` 教的是 `write <path> -- $BODY`，而语法层把 `--`
// 当未知 flag 拒掉，报 `unknown flag for write: --`——文档教了一个自己
// 不认的写法（同一个页面的 Example 行却又是对的，一个页面两种答案）。
//
// 剥掉之后正文**依然只能是一个变量引用**：PayloadVar 这条铁律没有被
// 放松，正文仍然走 vars/args、从不进语法行。变的只是「前面多写了一个
// 分隔符」不再导致失败。
//
// 只剥紧贴在 `$REF` 前面的那一个：`write p@b/x.md -- hello`（内联正文）
// 不在此列，它会被协议层照常拒绝——那是该拒的。
func stripStrayDashBeforeRef(cmd string) string {
	if !strings.Contains(cmd, " -- ") {
		return cmd
	}
	var out []string
	changed := false
	for _, raw := range splitStatements(cmd) {
		fields := strings.Fields(raw)
		if len(fields) == 0 || !payloadVerbs[fields[0]] {
			out = append(out, raw)
			continue
		}
		var kept []string
		for i, f := range fields {
			// `--` 后面紧跟一个引用 → 这个 `--` 是文档遗留，剥掉。
			if f == "--" && i+1 < len(fields) && strings.HasPrefix(fields[i+1], "$") {
				changed = true
				continue
			}
			kept = append(kept, f)
		}
		out = append(out, strings.Join(kept, " "))
	}
	if !changed {
		return cmd
	}
	return joinWithOperators(cmd, out)
}

// protectLayeredScope 把 `--scope A||B||C` 折叠成 `--scope A,B,C`。
//
// 为什么必须在解析**之前**做：`||` 在 DSL 里是语句分隔符。
// `recall foo --scope main||main.record` 会被当成
// 「recall foo --scope main」+「main.record」两条语句，第二段是非法指令。
//
// 而扩展的分层召回一直发的就是这个形状——症状不是报错，是
// **分层召回 100% 失败且被静默吞掉**：调用方看到「没有命中」，
// 于是以为记忆里真的没有。这类「功能坏了但看不出坏」比慢和报错都贵。
//
// 折叠成逗号是为了让 scope 里不含任何 DSL 元字符；splitScopes
// 两样都认，所以调用方写 `||` 或 `,` 都行。
func protectLayeredScope(cmd string) string {
	if !strings.Contains(cmd, "--scope") {
		return cmd
	}
	var out strings.Builder
	rest := cmd
	for {
		i := strings.Index(rest, "--scope")
		if i < 0 {
			out.WriteString(rest)
			break
		}
		out.WriteString(rest[:i])
		out.WriteString("--scope")
		after := rest[i+len("--scope"):]

		// scope 值：跳过前导空白后，取到第一个空白（或行尾）为止。
		j := 0
		for j < len(after) && (after[j] == ' ' || after[j] == '\t') {
			j++
		}
		out.WriteString(after[:j])
		val := after[j:]
		end := len(val)
		for k := 0; k < len(val); k++ {
			if val[k] == ' ' || val[k] == '\t' || val[k] == '\n' || val[k] == ';' {
				end = k
				break
			}
		}
		out.WriteString(strings.ReplaceAll(val[:end], "||", ","))
		rest = val[end:]
	}
	return out.String()
}

// validateReferences 检查 payload 动词的行内引用都在 vars/args 里有值。
//
// # 为什么只在 payload 动词上生效
//
// termcp 的检查是有条件的：表为空时 `$X` 当字面量留给 shell 展开。这有它
// 的道理——出厂带 `run` 动词，`run echo $HOME` 里的 `$HOME` 必须到 shell 去。
//
// 但 `PayloadType: PayloadVar` 的动词不同：它已经声明「这个 payload 必须恰好
// 是一个引用」。在这样一个区域里，一个没有值的 `$X` 不可能是留给 shell 的，
// 因为 shell 根本不读这块区域——它只能是调用方拼错的名字，而后果是这个
// 字面量被当成正文存进记忆库。
//
// 反过来说，全局严格是错的：`grep $HOME` 是「搜索字面量 $HOME」，`recall
// $PRICE` 是「搜价格符号」，把它们拒掉等于削掉一个真实能力。这类动词的
// `$` 归 termcp 的既有规则管（想写字面量就用引号包住）。
func validateReferences(cmd string, vars map[string]string, args []string) error {
	for _, raw := range splitStatements(cmd) {
		fields := strings.Fields(raw)
		// 非 payload 动词：交给 termcp 的条件检查，这里不越界。
		if len(fields) == 0 || !payloadVerbs[fields[0]] {
			continue
		}
		for _, tok := range fields {
			if !strings.HasPrefix(tok, "$") || len(tok) <= 1 {
				continue
			}
			ref := tok[1:]
			// 位置参数 $1、$2 …
			if ref[0] >= '0' && ref[0] <= '9' {
				n := 0
				for _, c := range ref {
					if c < '0' || c > '9' {
						return fmt.Errorf("bad positional reference %q", tok)
					}
					n = n*10 + int(c-'0')
				}
				if n < 1 || n > len(args) {
					return fmt.Errorf("positional argument %s is not declared (have %d args)", tok, len(args))
				}
				continue
			}
			// 命名变量 $NAME
			if _, ok := vars[ref]; !ok {
				return fmt.Errorf("variable %s is not declared in vars", tok)
			}
		}
	}
	return nil
}

// splitStatements 按 `;` / 换行 切出各分句，但保留 `&&` / `||` 在原文里。
//
// 它只服务于上面两个函数（引用校验与多余 `--` 剥离），不参与执行——执行的切分
// 由 termcp 的 Parse 负责，那份才是唯一的真相。这里的关系必须保持
// 「粗粒度、宁可少切」：多切一次会让一个合法语句被拆开，而漏切只是
// 少做一次校验。
func splitStatements(cmd string) []string {
	var out []string
	var cur strings.Builder
	inOffset := 0
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if c == ';' || c == '\n' {
			if s := strings.TrimSpace(cur.String()); s != "" {
				out = append(out, s)
			}
			cur.Reset()
			inOffset = i + 1
			continue
		}
		cur.WriteByte(c)
	}
	if s := strings.TrimSpace(cur.String()); s != "" {
		out = append(out, s)
	}
	_ = inOffset
	return out
}

// joinWithOperators 把规整后的分句按原来的 `;` / `&&` / `||` 拼回一行。
//
// 传进来的 rewritten 与 cmd 的分句一一对应（数量相同），所以操作符可以
// 从原文里逐段抄回来——把 `||` 拼成 `;` 会直接抹掉门控语义。
func joinWithOperators(cmd string, rewritten []string) string {
	// 原文里每个分句之前的分隔符
	ops := statementOperators(cmd)
	var sb strings.Builder
	for i, part := range rewritten {
		if i > 0 {
			op := "; "
			if i-1 < len(ops) && ops[i-1] != "" {
				op = " " + ops[i-1] + " "
			}
			sb.WriteString(op)
		}
		sb.WriteString(strings.TrimSpace(part))
	}
	return sb.String()
}

// statementOperators 返回每个分句（第 2 个起）之前的分隔符：";"、"&&"、"||"。
func statementOperators(cmd string) []string {
	var ops []string
	for i := 0; i < len(cmd); i++ {
		switch {
		case cmd[i] == '&' && i+1 < len(cmd) && cmd[i+1] == '&':
			ops = append(ops, "&&")
			i++
		case cmd[i] == '|' && i+1 < len(cmd) && cmd[i+1] == '|':
			ops = append(ops, "||")
			i++
		case cmd[i] == ';' || cmd[i] == '\n':
			ops = append(ops, ";")
		}
	}
	return ops
}

// dashDashToArgs 把每个分句里 ` -- ` 之后的词变成**惰性原子**。
//
// 语义取 POSIX：`--` 是「选项到此为止」，后面每个词都是数据。
//
// 为什么是编码成原子，而不是变成位置参数 $N：
// 位置参数在拍平回一行（reconstructCmd）之后仍然是个普通词，
// 下游的 strings.Fields / splitScopes 会把它当语法再读一遍——
// `grep -- "--at"` 于是变成「未知开关 --at」或「搜不到」。
// 数据一旦有机会被第二次解析，它就迟早会被误读。
//
// 编码成 ~ZMEMARG~…~END~ 之后，它在任何一层都不含空白、引号、
// 也不以 - 开头：语法层看不到它，下游用 restorePayload 一次还原。
// 这条通道本来就是给正文用的（put/write 的 payload），这里复用。
//
// 不动的两种情况：
//   - payload 动词（put/write/...）：它们的 `--` 是「正文」的旧写法，
//     由 stripStrayDashBeforeRef 剥掉，不是选项终止符；
//   - `--` 后面紧跟的是引用（$1 / $NAME）：那是调用方在显式传值，
//     保持引用原样（它已经在 vars/args 里有定义）。
func dashDashToArgs(cmd string, pos []string) (string, []string) {
	if !strings.Contains(cmd, "--") {
		return cmd, pos
	}
	var out []string
	changed := false
	for _, raw := range splitStatements(cmd) {
		// splitWords 而不是 strings.Fields：引号要在这里剥掉，
		// 因为它只是调用方表达「这是数据」的传输格式，不是数据本身。
		fields := splitWords(raw)
		if len(fields) == 0 || payloadVerbs[fields[0]] {
			out = append(out, raw)
			continue
		}
		at := -1
		for i, f := range fields {
			if f == "--" && i > 0 {
				at = i
				break
			}
		}
		if at < 0 {
			out = append(out, raw)
			continue
		}
		kept := append([]string(nil), fields[:at]...)
		for _, f := range fields[at+1:] {
			if isWholeReference(f) {
				kept = append(kept, f)
				continue
			}
			// 一个词一个原子：grep 只收一个 pattern，多给几个是调用方的错，
			// 由动词自己报错，比在这里猜「它们是不是该连起来」诚实。
			kept = append(kept, encodePayload(f))
		}
		changed = true
		out = append(out, strings.Join(kept, " "))
	}
	if !changed {
		return cmd, pos
	}
	return joinWithOperators(cmd, out), pos
}

// isWholeReference 判断一个词是不是完整的引用（$1 / $NAME），而不是一段含 $ 的文本。
func isWholeReference(w string) bool {
	if len(w) < 2 || w[0] != '$' {
		return false
	}
	for i := 1; i < len(w); i++ {
		c := w[i]
		if !(c == '_' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return true
}

// encodeDataWord 把「以 - 开头的数据值」变成惰性原子。
//
// 只编码这种值：其余的普通词（路径、日期、项目名）在拍平与切词
// 过程中不会被误读，编码反而会让每个动词都要记得还原一次。
// 以 - 开头的才是唯一会被语法层抢走的形状。
func encodeDataWord(v string) string {
	if !strings.HasPrefix(v, "-") {
		return v
	}
	return encodePayload(v)
}
