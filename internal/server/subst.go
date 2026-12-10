package server

import (
	"encoding/base64"
	"fmt"
	"strconv"
	"strings"
)

// 参数替换：把 DSL 骨架与正文数据分开。
//
// 为什么必须分开：正文里可能包含 "--"、引号、换行、任意标点。
// 如果它和指令拼在同一行里再由服务端切分，切分器迟早会把正文当成语法。
// 那不只是解析错误——它会把用户的数据变成命令。
//
// 两条硬规则，都来自「引用必须独占一个词」：
//   - 一个词要么完全是引用（$NAME），要么完全不含引用；
//   - 引用所在的位置就是那段数据的全部，前后不允许再拼别的字。
//
// 于是替换只能发生在「整词」粒度上：值里有什么字符都不影响语法，
// 因为它替换掉的是一个完整的词，而不是插进某个词中间。

// expandArgs 把 cmd 里的 $NAME / $N 用 vars / args 替换掉。
//
// 返回值里的 hasRef 表示是否真有引用被替换（用于判断是否需要该校验）。
func expandArgs(cmd string, vars map[string]string, args []string) (string, error) {
	// vars 的纯数字键并入位置参数。
	//
	// 位置参数和命名参数本是两套，但对写调用的人来说「键是数字」就等于
	// 「这是第 1 个」——想传一个正则或一段正文时，vars={"1":...} 配 cmd 里的
	// $1 是最自然的写法之一。
	//
	// 实测（2026-12-10，Q8 超时）：模型先撞内联 '|' 的语法拒绝，再撞这个
	// （vars={"1":...} 配 $1 被判成「传了没人用」），60 秒里两次白跑在试
	// 语法上，最后差几秒没把已知的答案说完。
	//
	// 只在 args 没占住那个位置时搬：两边都给同一个位置是笔误，留着让既有
	// 的「传了没人用」报错指出来，比静默取一个更诚实。
	vars, posVars := foldNumericVars(vars)
	tokens := strings.Fields(cmd)
	usedVar := map[string]bool{}
	usedArg := map[int]bool{}
	// 位置参数与数字键分开记：两边都给同一个位置时，args 生效、数字键
	// 那一份必须仍然算「没人用」，否则它被静默丢掉。
	usedPos := map[int]bool{}

	out := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		name, pos, isRef, err := parseRef(tok)
		if err != nil {
			return "", err
		}
		if !isRef {
			// 非引用词里出现 $ 一律拒绝：那多半是想把引用塞进句子里，
			// 而「塞进去」正是注入的入口。
			if strings.Contains(tok, "$") {
				return "", fmt.Errorf("reference %q must occupy a whole word: values replace an entire word and cannot be combined with other text", tok)
			}
			out = append(out, tok)
			continue
		}
		if name != "" {
			v, ok := vars[name]
			if !ok {
				return "", fmt.Errorf("cmd references $%s, but vars has no such name", name)
			}
			usedVar[name] = true
			out = append(out, encodePayload(v))
			continue
		}
		// args 优先：两边都给同一个位置是笔误，让 args 生效并由下面的
		// 「传了没人用」把 posVars 那一份指出来。
		if pos > 0 && pos <= len(args) {
			usedArg[pos] = true
			out = append(out, encodePayload(args[pos-1]))
			continue
		}
		if v, ok := posVars[pos]; ok {
			usedPos[pos] = true
			out = append(out, encodePayload(v))
			continue
		}
		return "", fmt.Errorf("cmd references $%d, but only %d value(s) were supplied (args has %d, vars has %d numeric key(s))",
			pos, len(args)+len(posVars), len(args), len(posVars))
	}

	// 传了却没人用的参数必须报错。
	//
	// 静默丢掉一个参数，调用方会以为它生效了——那种错误不会报错，
	// 只会让结果在很久以后显得莫名其妙。
	for name := range vars {
		if !usedVar[name] {
			return "", fmt.Errorf("vars value %s is not referenced by cmd (argument was discarded)", name)
		}
	}
	for i := range args {
		if !usedArg[i+1] {
			return "", fmt.Errorf("args value %d is not referenced by cmd (argument was discarded)", i+1)
		}
	}
	for n := range posVars {
		if !usedPos[n] {
			return "", fmt.Errorf("vars value %q is not referenced by cmd (argument was discarded)", strconv.Itoa(n))
		}
	}
	return strings.Join(out, " "), nil
}

// foldNumericVars 把 vars 里键为纯数字的项搬成位置参数。
//
// 不改调用方的 map 与切片：map 是引用类型，就地删键会让调用方手里那份
// 悄悄少一项；切片追加在容量够时会写进原数组，同样会漏出去。
func foldNumericVars(vars map[string]string) (map[string]string, map[int]string) {
	numeric := 0
	for k := range vars {
		if _, ok := decimalKey(k); ok {
			numeric++
		}
	}
	if numeric == 0 {
		return vars, nil
	}
	out := make(map[string]string, len(vars)-numeric)
	pos := make(map[int]string, numeric)
	for k, v := range vars {
		if n, ok := decimalKey(k); ok {
			pos[n] = v
			continue
		}
		out[k] = v
	}
	return out, pos
}

// decimalKey 判断 vars 的键是不是位置参数写法（"1"、"2"…），返回位置号。
//
// 拒绝前导零（"01"）与 "0"：位置从 1 起，接受它们等于让一次写错看起来成功。
func decimalKey(k string) (int, bool) {
	if k == "" || (len(k) > 1 && k[0] == '0') {
		return 0, false
	}
	n := 0
	for _, c := range k {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
	}
	if n == 0 {
		return 0, false
	}
	return n, true
}

// parseRef 判断一个词是不是引用。
//
// 支持 $NAME 与 $N（1 起）。$0 拒绝：位置参数从 1 开始，
// 0 只会出现在「想当然」的调用里，静默接受它等于让一次错误看起来成功。
func parseRef(tok string) (name string, pos int, isRef bool, err error) {
	if !strings.HasPrefix(tok, "$") {
		return "", 0, false, nil
	}
	body := tok[1:]
	if body == "" {
		return "", 0, false, nil
	}
	// ${10} 形式：位数多了以后必须有括号，否则 $10 会和 $1 混淆。
	if strings.HasPrefix(body, "{") && strings.HasSuffix(body, "}") {
		body = body[1 : len(body)-1]
	}
	if body == "" {
		return "", 0, false, fmt.Errorf("empty reference %q", tok)
	}
	// A reference glued to a statement separator is a syntax error:
	// writing $B; means "$B then the next statement", but subst expects references
	// to occupy a whole word. Report the glued separator explicitly rather than
	// "no such variable $B;", which would send the caller to check their vars map.
	if i := strings.IndexAny(body, ";\n"); i >= 0 {
		return "", 0, true, fmt.Errorf(`reference %q is glued to a statement separator: ';' and newline must stand as their own word (write "$%s ;" not "$%s;")`, tok, body[:i], body[:i])
	}
	numeric := true
	for _, c := range body {
		if c < '0' || c > '9' {
			numeric = false
			break
		}
	}
	if numeric {
		n := 0
		for _, c := range body {
			n = n*10 + int(c-'0')
		}
		if n == 0 {
			return "", 0, true, fmt.Errorf("$0 is not a valid reference: positional arguments start at $1")
		}
		return "", n, true, nil
	}
	return body, 0, true, nil
}

// encodePayload 把一段任意正文编码成一个 DSL 安全的原子词。
//
// 为什么不能直接 strings.Join 再拆回去：值里的空格、换行、"--" 都會
// 改变语法。把它编码成无空白原子词，解析完指令骨架后，再只在正文槽
// 还原原值；数据从头到尾都没有机会参与 DSL 解析。
const (
	payloadPrefix = "~ZMEMARG~"
	payloadSuffix = "~END~"
)

func encodePayload(value string) string {
	// 已经是原子就不再包一层。
	//
	// 为什么要这一步：正文走两段路进来——替换表（vars/args）与
	// reconstructCmd 的 payload 槽。前者编码之后，后者会再编一次，
	// 于是动词 restorePayload 只还原一层，拿到的是**原子字符串本身**
	// 而不是正文。症状很隐蔽：内容能写进去、能读出来，只是写进去的
	// 是 `~ZMEMARG~…~END~` 这串字符，而判重键也跟着按原子算——
	// 同一段正文换个 at: 就成了两条，实测正是这个。
	if isPayloadAtom(value) {
		return value
	}
	return payloadPrefix + base64.RawURLEncoding.EncodeToString([]byte(value)) + payloadSuffix
}

// isPayloadAtom 判断一个词是不是完整的载荷原子。
//
// 内层必须是合法 base64：只看前后缀的话，一段恰好以 ~ZMEMARG~ 开头、
// 以 ~END~ 结尾的正文会被误认成原子而不再编码。
func isPayloadAtom(v string) bool {
	if !strings.HasPrefix(v, payloadPrefix) || !strings.HasSuffix(v, payloadSuffix) {
		return false
	}
	inner := v[len(payloadPrefix) : len(v)-len(payloadSuffix)]
	if inner == "" {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(inner)
	return err == nil
}

// restorePayload 把原子正文槽还原成原始字节。
func restorePayload(value string) string {
	const prefix = payloadPrefix
	const suffix = payloadSuffix
	var out strings.Builder
	cursor := 0
	for cursor < len(value) {
		relStart := strings.Index(value[cursor:], prefix)
		if relStart < 0 {
			out.WriteString(value[cursor:])
			break
		}
		start := cursor + relStart
		out.WriteString(value[cursor:start])
		bodyStart := start + len(prefix)
		relEnd := strings.Index(value[bodyStart:], suffix)
		if relEnd < 0 {
			out.WriteString(value[start:])
			break
		}
		end := bodyStart + relEnd
		encoded := value[bodyStart:end]
		decoded, err := base64.RawURLEncoding.DecodeString(encoded)
		if err != nil {
			out.WriteString(value[start : end+len(suffix)])
		} else {
			// 只扫原始模板一次：解码后的正文不再二次扫描。
			// 否则正文里长得像 marker 的字串会被当作嵌套引用改写。
			out.Write(decoded)
		}
		cursor = end + len(suffix)
	}
	return out.String()
}
