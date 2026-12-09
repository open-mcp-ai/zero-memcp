package server

import (
	"encoding/json"
	"os"
	"strings"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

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

// provenanceShort 把溯源字段压成**一行短标签**，给召回摘要用。
//
// 为什么和 provenanceLine 分开：那一个给 read（单条、有上下文、可以长），
// 这一个给召回（每条一席、一屏三席，多一个字都是挤掉正文）。
// 所以这里只留读者最先要问的：谁写的、哪天的、哪一轮的哪一片。
//
// created 只取日期不取时分秒：召回要回答的是「这是哪天的」，
// 而 2026-11-29T20:06:56+08:00 里 12 个字符只有前 10 个有用。
// 时分秒属于 read 的职责——那里要精确到秒。
//
// 为什么是**独立字段**而不是拼进摘要：recall 的 foldKey 拿摘要当去重指纹，
// 同一段内容被三个会话各写一遍时摘要逐字相同、于是折成一条；
// 一旦把 created/session 拼进去，三份的指纹立刻各不相同，折叠当场失效，
// 席位又被副本吃满——那正是 2026-12-05 刚修好的问题。
func provenanceShort(fm noteFrontmatter) string {
	var parts []string
	if s := strings.TrimSpace(fm.Source); s != "" {
		parts = append(parts, s)
	}
	if e := strings.TrimSpace(fm.Endpoint); e != "" && e != fm.Source {
		parts = append(parts, e)
	}
	if d := dateOf(fm.Created); d != "" {
		parts = append(parts, d)
	} else if d := dateOf(fm.At); d != "" {
		// 外层 created 缺失时才退回内层 at：外层是服务端登记的真实写入时间，
		// 内层是内容自己的说法，两者不一致时以前者为准。
		parts = append(parts, d)
	}
	if p := strings.TrimSpace(fm.Part); p != "" {
		parts = append(parts, "part "+p)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " · ")
}

// dateOf 从时间戳里取日期部分，取不出来就返回空串。
//
// 只认前 10 个字符是 YYYY-MM-DD 的形状，不做时间解析：
// 这些值来自各端写入，格式未必都是 RFC3339，而解析失败就丢掉日期
// 比猜一个错误的日期更坏。
func dateOf(ts string) string {
	ts = strings.TrimSpace(ts)
	if len(ts) < 10 {
		return ""
	}
	d := ts[:10]
	if d[4] != '-' || d[7] != '-' {
		return ""
	}
	for i, c := range d {
		if i == 4 || i == 7 {
			continue
		}
		if c < '0' || c > '9' {
			return ""
		}
	}
	return d
}

// provSidecar 判断路径是不是正文的出处旁挂（与正文同名，后缀 .meta）。
//
// 旁挂与正文一一对应，跟着正文走。它单独出现时没有任何意义，
// 所以任何面向「有几条记忆」的计数都不该把它算进去。
func provSidecar(path string) bool {
	if strings.HasSuffix(path, ".meta") {
		return true
	}
	// 目录级出处：一个目录一份 src/ses，管这个轮次里的所有部件。
	return provFolderSidecar(path)
}

// provFor 读出与正文旁挂的出处。
//
// 两种摆法，先看 .meta、再看同目录的 src.md / ses.md：
//
//	q.md + q.md.meta              运行时写入（服务端自己产）
//	q.md + src.md + ses.md        迁移后的存量（写入方产，内容寻址天然去重）
//
// 为什么两种都认：源/会话只有 21 / 849 种取值，把它们各存成一个文件，
// 整个库只需 875 个 blob；而 .meta 每篇一份，重复几万份。前者适合存量，
// 后者适合运行时（一次写入只有一个目录可写）。
//
// 正文是裸的，出处不在里面。取不到就当没有——缺失出处是常态
// （早期数据、手工放进仓库的文件），绝不能因此让读取失败。
func (s *Server) provFor(repo *gitstore.Repo, branch, path string) (noteFrontmatter, bool) {
	if !strings.HasSuffix(path, ".md") {
		return noteFrontmatter{}, false
	}
	// 出处文件自己不拿出处：否则 src.md 会读出「source=zero」这种废话，
	// 而且递归调用没有终点。
	switch pathBase(path) {
	case "src.md", "ses.md":
		return noteFrontmatter{}, false
	}
	d, err := repo.Read(branch, strings.TrimSuffix(path, ".md")+".meta")
	if err != nil {
		// 没 .meta：看同目录的 src.md / ses.md（只在轮次目录里找）。
		if !isRoundProvenancePath(path) {
			return noteFrontmatter{}, false
		}
		// 出处放在**轮次目录**上，不在部件自己的子目录里：
		// 一轮只有一份出处，t/000.md 和 q.md 共用它。
		dir := roundDirOf(path)
		src, _ := repo.Read(branch, dir+"/src.md")
		ses, _ := repo.Read(branch, dir+"/ses.md")
		if len(src) == 0 && len(ses) == 0 {
			return noteFrontmatter{}, false
		}
		return noteFrontmatter{
			Source:  strings.TrimSpace(string(src)),
			Session: strings.TrimSpace(string(ses)),
		}, true
	}
	var m struct {
		At       string `json:"at"`
		Source   string `json:"source"`
		Endpoint string `json:"endpoint"`
		Session  string `json:"session"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(string(d))), &m) != nil {
		return noteFrontmatter{}, false
	}
	return noteFrontmatter{
		Source:   m.Source,
		Endpoint: m.Endpoint,
		Created:  m.At,
		Session:  m.Session,
	}, true
}

// provForCached 是 provFor 的按-blob 记忆版本。
//
// # 为什么要它
//
// 出处内容是**内容寻址**的：`src.md` 全库只有几十种取值，`ses.md`
// 几百种，`.meta` 里真正变动的字段也只有 at/session。同一份内容在
// git 里是同一个 blob，解压一次就够。
//
// 按**路径**记忆没有用（每条路径都不同），按 blob 的 SHA 记忆才有用。
// 实测（14 万块、3 万轮）：`log --session` 从 35–40 秒降到 2 秒级。
//
// 缓存只活一次调用（调用方传进来的 map），不跨请求——它不是索引，
// 只是「这一遍别重复解压同一份内容」。
//
// hashOf 是 path -> blob hash（调用方用一次 repo.List() 建好）。
// 逐路径去树里查 hash 是错的解法：每次都要从 commit 走到那条路径的
// 树节点，14 万轮比不缓存还慢（35 秒 → 62 秒，实测）。
func (s *Server) provForCached(repo *gitstore.Repo, branch, path string, hashOf map[string]string, cache map[string][]byte) (noteFrontmatter, bool) {
	if !strings.HasSuffix(path, ".md") {
		return noteFrontmatter{}, false
	}
	switch pathBase(path) {
	case "src.md", "ses.md":
		return noteFrontmatter{}, false
	}
	read := func(p string) ([]byte, error) {
		if hashOf != nil {
			sha := hashOf[p]
			if sha == "" {
				// 不在 path->hash 表里 = 这棵树里没有这个文件。
				//
				// 这里绝不能退回 repo.Read：那会走一遍「commit → 逐层
				// 解压 tree 对象」去找一个不存在的路径，实测 1.15ms/次。
				// 而调用方是逐轮判定的（14 万块），于是
				// 56,000 次 × 1.15ms = 72 秒全花在找不存在的文件上
				// （实测：候选 56,370 轮，命中 3 轮，不同出处 blob 只有 74 个）。
				return nil, os.ErrNotExist
			}
			if b, hit := cache[sha]; hit {
				return b, nil
			}
			b, berr := repo.ReadBlob(sha)
			if berr == nil {
				cache[sha] = b
			}
			return b, berr
		}
		return repo.Read(branch, p)
	}
	d, err := read(strings.TrimSuffix(path, ".md") + ".meta")
	if err != nil {
		if !isRoundProvenancePath(path) {
			return noteFrontmatter{}, false
		}
		dir := roundDirOf(path)
		src, _ := read(dir + "/src.md")
		ses, _ := read(dir + "/ses.md")
		if len(src) == 0 && len(ses) == 0 {
			return noteFrontmatter{}, false
		}
		return noteFrontmatter{
			Source:  strings.TrimSpace(string(src)),
			Session: strings.TrimSpace(string(ses)),
		}, true
	}
	var m struct {
		At       string `json:"at"`
		Source   string `json:"source"`
		Endpoint string `json:"endpoint"`
		Session  string `json:"session"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(string(d))), &m) != nil {
		return noteFrontmatter{}, false
	}
	return noteFrontmatter{
		Source:   m.Source,
		Endpoint: m.Endpoint,
		Created:  m.At,
		Session:  m.Session,
	}, true
}

// pathBase 取路径最后一段。
func pathBase(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// renderNote 把一份记忆渲染成「正文 + 溯源一行」。
//
// raw 为真时原样返回（字节精确，写回、比对、排障都要用到）。
// prov 为旁挂出处；传零值表示没有，此时只输出正文。
func renderNote(content string, prov noteFrontmatter, raw bool) string {
	if raw {
		return content
	}
	// 正文里的 frontmatter 是内容自带的（外部写入、旧数据），仍然剥掉。
	_, body, hadFM := splitFrontmatter(content)
	body = strings.TrimSpace(body)
	if prov.Source == "" && prov.Created == "" {
		// 没有旁挂。存量数据把出处写在正文的 frontmatter 里，用它作兜底；
		// 迁移完成后这条分支自然就空了。
		if fm, _, ok := splitFrontmatter(content); ok {
			prov = fm
		}
	}
	line := provenanceLine(prov)
	if line == "" {
		// 没出处、也没 frontmatter：这份文件不是我们写的，原样给。
		if !hadFM {
			return content
		}
		return body
	}
	if body == "" {
		return line
	}
	return body + "\n\n" + line
}

// provFolderSidecar 判断路径是不是**目录级**出处（同目录的 src.md / ses.md）。
//
// 与 provSidecar 的区别是作用域：.meta 管一个文件，src/ses 管整个目录。
// 它们同样不是「一条记忆」，不该进任何记忆计数或索引。
func provFolderSidecar(path string) bool {
	if !isRoundProvenancePath(path) {
		return false
	}
	switch pathBase(path) {
	case "src.md", "ses.md":
		return true
	}
	return false
}

// isRoundProvenancePath 判断「这个路径所在的目录是不是一个轮次目录」。
//
// 为什么要这道限定：src.md / ses.md 是极通用的名字，人完全可能写一篇
// 叫 `law/src.md` 的文档。把它们一律当出处，症状是那篇文档**静默消失**——
// 能 read 到、永远搜不到，且不报任何错。
// 轮次目录的形状（HHMMSS.微秒-endpoint）把它钉死在轮次里。
// roundDirOf 返回路径所属的轮次目录；不在轮次里则返回空串。
func roundDirOf(path string) string {
	dir := path
	if i := strings.LastIndex(path, "/"); i >= 0 {
		dir = path[:i]
	} else {
		return ""
	}
	if isRoundDirName(pathBase(dir)) {
		return dir
	}
	if i := strings.LastIndex(dir, "/"); i >= 0 && isRoundDirName(pathBase(dir[:i])) {
		return dir[:i]
	}
	return ""
}

func isRoundProvenancePath(path string) bool {
	dir := path
	if i := strings.LastIndex(path, "/"); i >= 0 {
		dir = path[:i]
	} else {
		return false
	}
	if isRoundDirName(pathBase(dir)) {
		return true
	}
	// 再往上看一层：部件可以装在自己的子目录里（t/000.md），
	// 那一层的父才是轮次目录。只看一层的话，思维链的出处全读不到。
	if i := strings.LastIndex(dir, "/"); i >= 0 {
		return isRoundDirName(pathBase(dir[:i]))
	}
	return false
}

// firstLineOf 取一块记忆正文的第一行有效内容，用来当标签。
//
// # 为什么标签要取第一行
//
// `ls` 一行一轮、`recall` 的 ↳ 同轮 都只需要一件事：让人一眼知道
// 那轮在聊什么。q.md 中位数 77 字节、a.md 2.4KB，而整轮中位数是
// 几十片思维链——标签取错一层，读者就得再 read 一次整轮（实测最大的
// 一轮 1.2MB / 13297 行）才知道自己点开的是什么。
//
// 取不到就返回空：标签这一步永远不能把动词变成会失败的操作。
// 列目录失败与记忆缺失是两回事。
func (s *Server) firstLineOf(b memory.Block) string {
	repo, err := s.projects.Get(b.Project)
	if err != nil {
		return ""
	}
	d, err := repo.Read(b.Branch, b.Path)
	if err != nil {
		return ""
	}
	return firstBodyLine(string(d))
}

// firstBodyLine 从一份带 frontmatter 的文件里取正文首个非空非标题行。
func firstBodyLine(raw string) string {
	_, body, _ := splitFrontmatter(raw)
	for _, ln := range strings.Split(body, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		r := []rune(ln)
		if len(r) > 80 {
			ln = string(r[:80]) + "…"
		}
		return ln
	}
	return ""
}

// roundQuestion 取一轮的问句首行；没有问句就退到答句。
//
// # 为什么需要它
//
// recall 命中一片思维链时，早先只给轮次目录。目录是
//
//	BlackEggAI/weft/record/2026-12-05/065/105153.744872-98-hostB
//
// ——读不出「这轮在聊什么」。读者只能盲跟指针，或者 read 整轮；而整轮
// 实测最大的有 1.2MB / 13297 行，其中 99% 是那 320 片思维链。真正想
// 知道的「问的是什么、结论是什么」只占 2.5KB（q.md 中位 77B、a.md
// 中位 2.4KB）。所以给一行标签，是 1.2MB 与 77B 的差别。
//
// # 为什么这不违反「recall 不做 N 次树读」
//
// 只对思维链片调用，而列表里同轮只占一席（foldHits），所以上界是
// recallTop（默认 8）次树读，读到的正文还会进 body cache。
//
// 顺序：q.md 优先。答句往往以「好」「是的」开头，脱离问题读不出主题。
func (s *Server) roundQuestion(proj, br, dir string) string {
	if dir == "" {
		return ""
	}
	for _, name := range []string{"q.md", "a.md"} {
		for _, t := range s.snapshotTrees() {
			if t.Project != proj || t.Branch != br {
				continue
			}
			b, found := t.Find(dir + "/" + name)
			if !found {
				continue
			}
			if ln := s.firstLineOf(b); ln != "" {
				return ln
			}
		}
	}
	return ""
}
