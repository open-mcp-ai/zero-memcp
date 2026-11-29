package server

import "strings"

// 这一组处理「读出来给人/给模型看」时的呈现形态。
//
// 起因（2026-11-28）：写进仓库的每条记忆都带一段 frontmatter
//
//	---
//	source: weft
//	endpoint: laptop
//	created: 2026-11-28T10:39:19+08:00
//	---
//
// 实测正好 95 个字符。而 agent 侧对工具返回值做摘要时只取**前 120 个字符**，
// 于是摘要窗口里只剩这段元数据，正文一个字都不剩——工具返回值的第一屏
// 被「这条从哪来、什么时候写的」占满，而调用方要的是「这篇讲什么」。
//
// recall 早就剥了这段（snippet 里那句注释：模型要看的是内容，不是元数据），
// 只有 read 一直原样吐整份文件。所以缺口只在一个动词上。

// noteFrontmatter 是一份记忆的溯源字段。
//
// 记忆文件里可能有**两层以上**的 frontmatter：
//
//	---                                  ← 外层：服务端写入时套的信封
//	source: weft
//	endpoint: laptop
//	created: 2026-11-29T12:00:32+08:00
//	---
//	---                                  ← 内层：内容自己声明的元数据
//	layer: thought
//	session: 01a22574-…
//	at: 2026-11-29T04:00:32.807Z
//	part: 3/6
//	---
//	# Reasoning
//
// 早先只剥了外层，于是内层那四行**原样留在正文最前面**——第一屏看到的
// 是 `layer:` / `session:` / `at:` / `part:`，正文一个字都没露。这正是
// 「搜索出来的东西前面怎么还是这一段」那个问题的来源。
//
// layer 不能因此丢掉：DeclaredLayer 靠它判定分层，但那读的是**原始 blob**
// （internal/server/gittree.go 的 data），不是渲染结果。所以这里剥掉、
// 挪到末尾一行不影响索引。
type noteFrontmatter struct {
	Kind     string
	Source   string
	Endpoint string
	Created  string
	Session  string
	// 内容自己声明的字段（内层 frontmatter）
	Layer        string
	At           string
	Part         string
	TokensBefore string
}

// splitFrontmatter 把内容拆成「溯源字段」与「正文」。
//
// 拆不出来时返回 ok=false，正文原样返回：宁可多给一行元数据，
// 也不能把一份没有 frontmatter 的普通文件砍掉开头。
// splitFrontmatter 把内容拆成「溯源字段」与「正文」。
//
// 连续剥掉**所有**前导 frontmatter 块，字段累积合并。同名字段以外层为准：
// 外层是服务端登记的事实（created 是真实写入时间），内层是内容自己的说法。
//
// 层数上限 4：正常数据最多两层（信封 + 内容声明），给一倍余量足够；
// 设上限是为了 `---` 反复出现时不至于把整份文件当元数据吃掉。
//
// 拆不出来时返回 ok=false，正文原样返回：宁可多给一行元数据，
// 也不能把一份没有 frontmatter 的普通文件砍掉开头。
func splitFrontmatter(content string) (fm noteFrontmatter, body string, ok bool) {
	body = content
	for depth := 0; depth < 4; depth++ {
		// 层与层之间常有**一个空行**——真实数据就是这样：
		//
		//	---                    ← 服务端信封
		//	source: root
		//	created: …
		//	---
		//	                       ← 这个空行
		//	---                    ← 内容自己的 frontmatter
		//	layer: thought
		//	---
		//
		// 第一版只看 "---\n" 前缀，于是剥掉信封后 body 以 "\n" 开头，
		// 循环当场 break，内层原样留在正文前——而单元测试用的样本是我
		// 手写的，恰好没有那个空行，测试全绿。真实数据一验就露。
		// 教训：样本必须复刻真实写入路径产出的字节，不能凭印象手写。
		//
		// 只在后面真的跟着 frontmatter 时才吃掉空行；不吃就是正文自己的
		// 开头空行，那属于内容。
		if trimmed := strings.TrimLeft(body, "\n"); strings.HasPrefix(trimmed, "---\n") {
			body = trimmed
		}
		if !strings.HasPrefix(body, "---\n") {
			break
		}
		// 找结束标记：紧跟在换行之后的 ---。用 "\n---\n" 而不是 "\n---"，
		// 否则正文里一行 "----" 也会被当成结束。
		end := strings.Index(body[4:], "\n---\n")
		if end < 0 {
			break
		}
		raw := body[4 : 4+end]
		body = body[4+end+5:]
		ok = true
		for _, line := range strings.Split(raw, "\n") {
			k, v, has := strings.Cut(line, ":")
			if !has {
				continue
			}
			v = strings.TrimSpace(v)
			switch strings.TrimSpace(k) {
			case "kind":
				fm.Kind = firstNonEmpty(fm.Kind, v)
			case "source":
				fm.Source = firstNonEmpty(fm.Source, v)
			case "endpoint":
				fm.Endpoint = firstNonEmpty(fm.Endpoint, v)
			case "created":
				fm.Created = firstNonEmpty(fm.Created, v)
			case "session":
				fm.Session = firstNonEmpty(fm.Session, v)
			case "layer":
				fm.Layer = firstNonEmpty(fm.Layer, v)
			case "at":
				fm.At = firstNonEmpty(fm.At, v)
			case "part":
				fm.Part = firstNonEmpty(fm.Part, v)
			case "tokens_before":
				fm.TokensBefore = firstNonEmpty(fm.TokensBefore, v)
			}
		}
	}
	if !ok {
		return noteFrontmatter{}, content, false
	}
	return fm, body, true
}

// firstNonEmpty 保留先到的值：外层（先剥到的）比内层权威。
func firstNonEmpty(old, cur string) string {
	if old != "" {
		return old
	}
	return cur
}

// provenanceLine 把溯源字段压成一行，放在正文之后。
//
// 为什么放在**末尾**而不是开头：摘要窗口只取前 120 个字符，而前 120 个
// 字符该给标题和正文。放在开头等于把刚拆掉的那段又原样装回去。
//
// 为什么不能干脆不显示：source/endpoint/created 是「这条从哪来」的唯一
// 凭证，写回时服务端会重新生成它们（created 变成当前时间），所以读出来
// 不给看就等于把原始时间戳藏了起来。
func provenanceLine(fm noteFrontmatter) string {
	var parts []string
	if fm.Kind != "" {
		parts = append(parts, "kind="+fm.Kind)
	}
	if fm.Source != "" {
		parts = append(parts, "source="+fm.Source)
	}
	if fm.Endpoint != "" {
		parts = append(parts, "endpoint="+fm.Endpoint)
	}
	if fm.Created != "" {
		parts = append(parts, "created="+fm.Created)
	}
	if fm.Session != "" {
		parts = append(parts, "session="+fm.Session)
	}
	if fm.Layer != "" {
		parts = append(parts, "layer="+fm.Layer)
	}
	if fm.Part != "" {
		parts = append(parts, "part="+fm.Part)
	}
	if fm.At != "" {
		parts = append(parts, "at="+fm.At)
	}
	if fm.TokensBefore != "" {
		parts = append(parts, "tokens_before="+fm.TokensBefore)
	}
	if len(parts) == 0 {
		return ""
	}
	return "-- " + strings.Join(parts, " · ")
}

// renderNote 把一份记忆渲染成「正文 + 溯源一行」。
//
// raw 为真时原样返回（字节精确，写回、比对、排障都要用到）。
func renderNote(content string, raw bool) string {
	if raw {
		return content
	}
	fm, body, ok := splitFrontmatter(content)
	if !ok {
		return content
	}
	body = strings.TrimSpace(body)
	line := provenanceLine(fm)
	if line == "" {
		return body
	}
	if body == "" {
		return line
	}
	return body + "\n\n" + line
}
