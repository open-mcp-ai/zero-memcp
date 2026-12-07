package server

import (
	"fmt"
	"strings"

	"github.com/open-mcp-ai/termcp/term"
)

// 入口规整：把调用方的值与语法分开，剩下的都交给 termcp。
//
// # 这里只做两件事
//
//  1. 校验引用：行内出现的每个 $REF 必须在 vars/args 里有值。未声明的引用
//     静默当字面量处理，会让调用方把拼错的变量名写进记忆库，而它以为写的
//     是值。termcp 自己不管这件事（缺值时报 "vars does not define"），但
//     「行内引用必须独成词、且必须已声明」这一条在这里补齐。
//  2. 补 target 哨兵：见 noTargetSentinel。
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

// noTargetSentinel 是「这个 payload 动词没有写 target」的占位符。
//
// termcp 的 KindPayload 要求 payload 引用之前必须有一个显式 target：
// `put $1` 会被它拒绝（"takes a VARIABLE, not a command line"），因为
// 那个引用被当成 target 消费掉了，payload 变空。
//
// 这是上游 issue #296（TargetOptional 与 payload 组合时单个引用被当作
// target）。上游修好之前用哨兵补位：协议看到一个合法的带 target 语句，
// reconstructCmd 在派发回动词之前把它剥掉。
//
// 注意：带了 --session 之类的 flag 时不需要哨兵——那属于「以 flag 开头」，
// termcp 的 TargetOptional 正好覆盖这种形态。
const noTargetSentinel = "~NOMEMTREE~"

// payloadVerbs 是 payload 动词：它们的正文只能是一个引用。
var payloadVerbs = map[string]bool{
	"put": true, "write": true, "apply": true, "replace": true,
	"remote-key": true, "remote-secret": true,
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
	//	3. 多余 `--` 剥离：`write p $X` 前的 `--` 不是 flag；
	//	4. 哨兵补位：得在箭头归一之后，否则位置词的个数还没定。
	cmd = protectLayeredScope(cmd)
	cmd = normalizeArrowSeparator(cmd)
	cmd = stripStrayDashBeforeRef(cmd)
	return injectMissingTarget(cmd), sub, nil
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

// injectMissingTarget 为「payload 动词 + 只有一个引用 + 没有 target」的行补哨兵。
//
// 只处理裸写形态 `put $TEXT`、`put $1`。带 flag 的形态（`put --session S $TEXT`）
// termcp 自己能处理，不要动它——给 flag 形态补哨兵会变成
// `put ~NOMEMTREE~ --session S $TEXT`，那是两个位置词，反而更糟。
func injectMissingTarget(cmd string) string {
	var out []string
	for _, raw := range splitStatements(cmd) {
		fields := strings.Fields(raw)
		if len(fields) == 2 && payloadVerbs[fields[0]] && strings.HasPrefix(fields[1], "$") {
			out = append(out, fields[0]+" "+noTargetSentinel+" "+fields[1])
			continue
		}
		out = append(out, raw)
	}
	return joinWithOperators(cmd, out)
}

// splitStatements 按 `;` / 换行 切出各分句，但保留 `&&` / `||` 在原文里。
//
// 它只服务于上面两个函数（校验与哨兵补位），不参与执行——执行的切分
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
