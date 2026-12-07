package server

import "strings"

// 值的引号保护：让「数据」在内部这一层不会被当成「语法」。
//
// # 为什么需要它
//
// 语法层（termcp）已经把一句话解析成了 Statement：Op / Args / Flags。
// 但内部还有一层：Statement 被 reconstructCmd 拍平成一行字符串，各动词
// 再用 strings.Fields 读回来。**拍平是有损的**——`grep "-i"` 里的 -i
// 是数据（搜索词），拍平后变成 `grep -i`，读回来就是开关。
//
// 实测（2026-12-07）：`grep -- "--at"` 解析正确（args=["--at"]），
// 拍平后成 `grep "--at"`，splitScopes 切出带引号的 pattern，搜不到；
// 而 `grep "-i"` 更糟——直接变成开关，搜索词消失，返回全库命中。
//
// 这正是「正文永不参与解析」那条不变量缺的一半：**数据也要永不参与解析**。
// 语法层做到了（payload 必须是一个引用），拍平这一层没有。
//
// 修法取 POSIX 的答案：需要保护的值加引号，读的时候认引号。
// 引号只是传输形状，不进任何正文——quoteWord/splitWords 是一对。

// needsQuote 判断一个词拍平后会不会被误读成语法。
//
// 判据取「读回来会不会变样」而不是「看起来像不像开关」：空白会拆词、
// 引号会改配对、以 - 开头会被当开关。其余字符（包括 $ 与 =）在
// 这一层没有语义，不必包。
func needsQuote(s string) bool {
	if s == "" {
		return true
	}
	if strings.HasPrefix(s, "-") {
		return true
	}
	return strings.ContainsAny(s, " \t\n\r'\"")
}

// quoteWord 给需要保护的值加单引号。
//
// 用单引号而不是双引号：这一层没有变量展开，单引号的语义只有
// 「里面全是字面量」，与我们要表达的意思完全一致。
func quoteWord(s string) string {
	if !needsQuote(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// splitWords 按空白切词，但认单引号与双引号：引号内的空白不切。
//
// 与 shell 的差别只有一处：不处理反斜杠转义。这一层传的都是
// quoteWord 自己包出来的形状，以及调用方手写的简单引号，
// 加转义只会让「引号里到底是什么」变成第二个要猜的问题。
func splitWords(s string) []string {
	ws := words(s)
	out := make([]string, 0, len(ws))
	for _, w := range ws {
		out = append(out, w.Text)
	}
	return out
}

// joinWords 是 splitWords 的反向操作：需要保护的值加引号后拼回一行。
func joinWords(words []string) string {
	out := make([]string, 0, len(words))
	for _, w := range words {
		out = append(out, quoteWord(w))
	}
	return strings.Join(out, " ")
}

// word 是一个切出来的词，以及它是否被引号保护过。
//
// 为什么要带这个标志：`grep "-i"` 与 `grep -i` 在字节层面只差两个引号，
// 语义却相反——前者是「搜 -i 这个串」，后者是「不区分大小写」。
// 切词时把引号扔掉就等于把这个区别扔掉，而它是调用方唯一能表达
// 「这是数据」的手段。
type word struct {
	Text string
	// Quoted 表示这个词在原串里被引号包着，因此**永远是数据**。
	Quoted bool
}

// words 按空白切词，并记住每个词是否被引号保护。
func words(s string) []word {
	var out []word
	var cur strings.Builder
	inQuote := byte(0)
	started := false
	quoted := false
	flush := func() {
		if started || cur.Len() > 0 {
			out = append(out, word{Text: cur.String(), Quoted: quoted})
		}
		cur.Reset()
		started = false
		quoted = false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inQuote != 0:
			if c == inQuote {
				inQuote = 0
				continue
			}
			cur.WriteByte(c)
		case c == '\'' || c == '"':
			inQuote = c
			started = true
			quoted = true
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			flush()
		default:
			cur.WriteByte(c)
			started = true
		}
	}
	flush()
	return out
}

// dataWords 只返回被引号保护过的词——它们是纯数据，不参与任何开关判定。
func quotedWordSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range words(s) {
		if w.Quoted {
			out[w.Text] = true
		}
	}
	return out
}
