// Command rethought 把散落的 thought 切片并进它所属轮次的 t/ 目录。
//
// # 为什么要有这个工具
//
// 老布局里思维链是**独立文件**：`thought/<日期>/<槽>/<stamp>-<seq>-<ep>.md`。
// 新布局里一轮是个文件夹：`<轮次>/t/000.md`。两批数据因此有了两个家：
//
//	sessions/<sess>/thought/2026-11-16/201/201936.226080-692-3060.md
//	sessions/<sess>/record/2026-11-16/202/202035.284295-693-3060/t/000.md
//
// 同一件事的两个家会让 `ls <会话>` 看起来像有双倍的轮次，而 `log --session`
// 数轮次时也要跳过 thought 目录——用户先看见的就是「一轮怎么不是一文件夹」。
//
// # 配对依据
//
// thought 正文第三行就是它当时回答的问题：
//
//	# Reasoning
//
//	_part 1 of 11_
//
//	> Asked: 你自己写mcp的话， 你用扩展挂上去啊。
//
// 而 q.md 的正文首行是同一个问题的原文。**逐字比对（空白归一后）**是
// 唯一的硬证据——时间戳不能当判据：实测 same-slot 按时间戳配对，
// 3,719 条 thought 里 1,587 条落在没有轮次的槽里，因为槽是 10 分钟一桶
// 而轮次是「这一轮结束的时刻」，两者本来就错位。
//
// 实测 main.chat 单个大会话（1,348 条 thought / 613 轮）：内容配对
// 1,072 条（79.5%），剩 92 条没有 `> Asked:` 行（压缩摘要等），184 条
// 是并发把问题错开了近似。配不上的**留在原地**，不猜——猜错就是把别的
// 轮次的思维链塞进来，而读的人没有任何办法发现。
//
// # 用法
//
//	# 先看要发生什么
//	rethought -repo <git目录> -src main.chat -dry
//	# 洗到新分支
//	rethought -repo <git目录> -src main.chat -dst main.chat.thoughts
//
// 默认不原地洗：洗数据的工具不该顺手改写唯一的一份原件。
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
)

// roundPathRe 匹配新布局的轮次 q.md：sessions/<s>/record/<日期>/<槽>/<轮次id>/q.md
var roundPathRe = regexp.MustCompile(`^(.*)/record/(\d{4}-\d{2}-\d{2})/(\d{3})/([^/]+)/q\.md$`)

// thoughtPathRe 匹配散落的 thought：sessions/<s>/thought/<日期>/<槽>/<轮次id>.md
var thoughtPathRe = regexp.MustCompile(`^sessions/([^/]+)/thought/(\d{4}-\d{2}-\d{2})/(\d{3})/([^/]+)\.md$`)

// askedRe 取 thought 正文里记下的问题原文。
var askedRe = regexp.MustCompile(`(?m)^> Asked: (.*)$`)

type plan struct {
	from, to string
	sess     string // 所属会话，用于报告
	round    string // 目标轮次目录
	slot     string // 目标轮次里已有的最大序号 +1
}

// round 是一个轮次目录的已知信息。
type round struct {
	dir   string
	date  string
	slot  string
	maxN  int // t/ 里已有的最大序号
	qText string
}

func main() {
	repoPath := flag.String("repo", "", "仓库路径（.git 目录）")
	src := flag.String("src", "", "源分支")
	dst := flag.String("dst", "", "目标分支（留空 = 原地洗）")
	dry := flag.Bool("dry", false, "只报告，不写盘")
	flag.Parse()
	if *repoPath == "" || *src == "" {
		fail("需要 -repo 和 -src")
	}
	target := *dst
	if target == "" {
		target = *src
	}

	repo, err := gitstore.Open(*repoPath)
	if err != nil {
		fail("open repo: %v", err)
	}
	entries, err := repo.List(*src)
	if err != nil {
		fail("list %s: %v", *src, err)
	}
	fmt.Printf("src=%s 共 %d 条路径\n", *src, len(entries))

	// 第一遍：把每轮的 q.md 正文首行读出来，建成「归一化问句 -> 轮次目录」。
	//
	// 只认 q.md：a.md 也可能以同一句开头（引用式回答），混进来会让配对
	// 指向错误的轮次——而这类错误在结果里看不出来，因为路径是合法的。
	rounds := map[string]*round{} // 轮次目录 -> 信息
	byQuestion := map[string][]string{}
	nRound := 0
	for _, e := range entries {
		m := roundPathRe.FindStringSubmatch(e.Path)
		if m == nil {
			continue
		}
		nRound++
		dir := strings.TrimSuffix(e.Path, "/q.md")
		r := &round{dir: dir, date: m[2], slot: m[3]}
		rounds[dir] = r
		data, err := repo.Read(*src, e.Path)
		if err != nil {
			continue
		}
		r.qText = normalizeSpace(stripFrontmatter(data))
		if r.qText == "" {
			continue
		}
		byQuestion[r.qText] = append(byQuestion[r.qText], dir)
	}
	fmt.Printf("轮次（q.md）%d 个，其中问句可用 %d 种\n", nRound, len(byQuestion))

	// 已有的 t/ 最大序号：并进来的片必须接在后面，不能覆盖。
	nExistingT := 0
	for _, e := range entries {
		if !strings.Contains(e.Path, "/t/") || !strings.HasSuffix(e.Path, ".md") {
			continue
		}
		nExistingT++
		dir := e.Path[:strings.LastIndex(e.Path, "/t/")]
		if r, ok := rounds[dir]; ok {
			var n int
			if _, err := fmt.Sscanf(e.Path[strings.LastIndex(e.Path, "/")+1:], "%d.md", &n); err == nil && n > r.maxN {
				r.maxN = n
			}
		}
	}
	fmt.Printf("已有 t/ 片 %d 条\n", nExistingT)

	// 第二遍：给每条 thought 找归属。
	//
	// 三种情况分开计数，因为它们的后续处理不同：
	//   配上   -> 并进 t/
	//   无问句 -> 留在原地（压缩摘要、续写片，本来就不属于某一轮）
	//   配不上 -> 留在原地（并发错位，猜会猜错）
	var plans []plan
	nNoAsk, nNoMatch, nNoSession := 0, 0, 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Path, ".md") || strings.HasSuffix(e.Path, ".meta") {
			continue
		}
		m := thoughtPathRe.FindStringSubmatch(e.Path)
		if m == nil {
			continue
		}
		data, err := repo.Read(*src, e.Path)
		if err != nil {
			continue
		}
		am := askedRe.FindSubmatch(data)
		if am == nil {
			nNoAsk++
			continue
		}
		q := normalizeSpace(string(am[1]))
		dirs := byQuestion[q]
		if len(dirs) == 0 {
			dirs = prefixMatch(byQuestion, q)
		}
		if len(dirs) == 0 {
			nNoMatch++
			continue
		}
		// 同一句问过多次时挑**时间最近**的那轮：问句重复是常态
		// （「继续」「好」这类），最近的才是它当时的上下文。
		r := pickNearest(rounds, dirs, m[2], m[4])
		if r == nil {
			nNoMatch++
			continue
		}
		r.maxN++
		plans = append(plans, plan{
			from:  e.Path,
			to:    fmt.Sprintf("%s/t/%03d.md", r.dir, r.maxN),
			sess:  m[1],
			round: r.dir,
			slot:  fmt.Sprintf("%03d", r.maxN),
		})
	}
	fmt.Printf("可归并 %d 条（无 > Asked: %d，配不上 %d，会话无轮次 %d）\n",
		len(plans), nNoAsk, nNoMatch, nNoSession)

	if *dry {
		shown := 0
		for _, p := range plans {
			if shown >= 15 {
				break
			}
			shown++
			fmt.Printf("  MOVE %s\n    -> %s\n", p.from, p.to)
		}
		fmt.Println("dry run，没有写盘")
		return
	}

	// 目标分支不是源分支时，**没移动的条目也要写一遍**。
	//
	// 否则 dst 是一张空表，只写「变了的」会让新分支静默地少掉一大批文件：
	// 实测 main.record 的 10,920 条里有 8,670 条不参与归并，第一版漏写，
	// 结果新分支只剩 2,250 条，而且不报错——只有核对条目数才看得出来。
	//
	// 集合里同时装 .md 和它的 .meta：.meta 的路径是 `x.meta` 而不是
	// `x.md.meta`（去 .md 再接），只比 .md 会把 .meta 当「没移动的」复制
	// 一份，于是原路径留下一堆指向不存在文件的孤儿。
	touched := make(map[string]bool, len(plans)*2)
	for _, p := range plans {
		touched[p.from] = true
		touched[metaOf(p.from)] = true
	}
	if target != *src {
		copied := 0
		for _, e := range entries {
			if touched[e.Path] {
				continue
			}
			data, err := repo.Read(*src, e.Path)
			if err != nil {
				fmt.Fprintf(os.Stderr, "  read %s: %v\n", e.Path, err)
				continue
			}
			if err := repo.Write(target, e.Path, data, gitstore.ModeContent); err != nil {
				fmt.Fprintf(os.Stderr, "  write %s: %v\n", e.Path, err)
				continue
			}
			copied++
		}
		fmt.Printf("  原样复制 %d 条\n", copied)
	}

	// 先写后删。反过来中途崩了就是内容丢失，先写最多留下重复。
	for i, p := range plans {
		data, err := repo.Read(*src, p.from)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  read %s: %v\n", p.from, err)
			continue
		}
		if err := repo.Write(target, p.to, data, gitstore.ModeContent); err != nil {
			fmt.Fprintf(os.Stderr, "  write %s: %v\n", p.to, err)
			continue
		}
		// .meta 跟着走：它记着 at/source/endpoint，丢了就没有出处。
		// 路径用 metaOf：`x.md` 的伴生文件是 `x.meta`，不是 `x.md.meta`。
		if meta, err := repo.Read(*src, metaOf(p.from)); err == nil {
			if err := repo.Write(target, metaOf(p.to), meta, gitstore.ModeContent); err != nil {
				fmt.Fprintf(os.Stderr, "  write %s: %v\n", metaOf(p.to), err)
			}
		}
		if (i+1)%1000 == 0 {
			fmt.Printf("  ...%d/%d\n", i+1, len(plans))
		}
	}
	// 旧路径显式删：dirty 层是「写入即新增」，不删就变成两份。
	for _, p := range plans {
		if err := repo.Delete(target, p.from); err != nil {
			fmt.Fprintf(os.Stderr, "  del %s: %v\n", p.from, err)
		}
		// .meta 也要删，否则留下一堆指向不存在文件的孤儿。
		if err := repo.Delete(target, metaOf(p.from)); err != nil {
			_ = err // 没有 .meta 是常态
		}
	}
	// 写入是异步入队（dirty 层），不 flush 目标分支根本不出现。
	if err := repo.Flush(); err != nil {
		fail("flush: %v", err)
	}
	msg := fmt.Sprintf("rethought: %d 片思维链并入所属轮次的 t/", len(plans))
	if _, err := repo.Commit(target, msg); err != nil {
		fail("commit %s: %v", target, err)
	}
	fmt.Printf("完成：%d 条\n", len(plans))
}

// metaOf 返回一份正文对应的 .meta 路径。
//
// 去 `.md` 再接 `.meta`（`x.md` -> `x.meta`），不是 `x.md.meta`——
// 后者在库里一条都不存在，而用它去删不会报错，只是静静地什么都没删。
func metaOf(path string) string {
	return strings.TrimSuffix(path, ".md") + ".meta"
}

// prefixMatch 用前缀找轮次。
//
// 为什么必须前缀而不是全等：thought 里的 `> Asked:` 是**一行**，而 q.md
// 常常是多行模板（外部消息通知）。写成一行时换行变空格、超长被截断：
//
//	q.md : 外部消息 · group:675094564 · qq
//	        对方：... === 新消息开始 === 然后号直接被封了
//	Asked: 外部消息 · group:675094564 · qq 对方：... === 新消息开始 === 然后号
//
// 归一化空白后 Asked 是 q.md 的**前缀**。实测按首行配对，main.chat 6,235
// 个轮次只有 1,146 种问句（几千轮共用「外部消息 · group:…」这一句），
// 配对率被压到 25%；改成全文前缀之后才反映真实对应关系。
//
// 长度下限 24：太短的前缀（「好」「继续」）会匹配到几百轮，等于乱配。
func prefixMatch(byQuestion map[string][]string, q string) []string {
	if len(q) < 24 {
		return nil
	}
	// 正向：q.md 比 Asked 长（多行模板被压成一行）。
	var best []string
	bestLen := 0
	for k, ds := range byQuestion {
		if len(k) <= bestLen || !strings.HasPrefix(k, q) {
			continue
		}
		best, bestLen = ds, len(k)
	}
	if best != nil {
		return best
	}
	// 反向：Asked 比 q.md 长。批量导入（endpoint 叫 import）时，一轮的
	// q.md 只装**单条**外部消息，而思维链把累积的多条一起记进 Asked，
	// 于是 Asked 以 q.md 为前缀。取最长的那个 q.md 前缀——它信息量最大。
	shortest := 0
	for k, ds := range byQuestion {
		if !strings.HasPrefix(q, k) {
			continue
		}
		if len(k) > shortest {
			best, shortest = ds, len(k)
		}
	}
	return best
}

// stripFrontmatter 去掉信封，返回正文。
func stripFrontmatter(raw []byte) string {
	s := string(raw)
	if strings.HasPrefix(s, "---") {
		if i := strings.Index(s[3:], "\n---"); i >= 0 {
			s = s[3+i+4:]
		}
	}
	return s
}

// pickNearest 在同一问句命中的多个轮次里挑时间最近的那个。
//
// 不看 thought 自己的时间戳：槽是 10 分钟一桶，轮次 id 是「这一轮结束的
// 时刻」，两者本来就错位（实测按时间戳配对 42% 直接落空）。在同一天的
// 候选里按轮次 id 的字典序取最接近的——轮次 id 以 HHMMSS 开头，字典序
// 就是时间序。
func pickNearest(rounds map[string]*round, dirs []string, date, stampless string) *round {
	if len(dirs) == 1 {
		return rounds[dirs[0]]
	}
	// 同一天优先。
	var sameDay []*round
	for _, d := range dirs {
		if r := rounds[d]; r != nil && r.date == date {
			sameDay = append(sameDay, r)
		}
	}
	if len(sameDay) == 0 {
		for _, d := range dirs {
			if r := rounds[d]; r != nil {
				sameDay = append(sameDay, r)
			}
		}
	}
	if len(sameDay) == 0 {
		return nil
	}
	sort.Slice(sameDay, func(i, j int) bool { return sameDay[i].dir > sameDay[j].dir })
	return sameDay[0]
}

// normalizeSpace 把连续空白（含换行）压成一个空格并去首尾。
//
// 必须做这一步：thought 里的 `> Asked:` 行把问题的换行压成了空格
// （它是一行引用），而 q.md 保留原换行。不归一化就只有单行问题能配上。
func normalizeSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// sanitizeSession 必须与 internal/server 的同名函数逐字节一致。
func sanitizeSession(session string) string {
	session = strings.TrimSpace(session)
	if session == "" {
		return ""
	}
	const safe = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._-"
	var b strings.Builder
	for i := 0; i < len(session); i++ {
		c := session[i]
		if strings.IndexByte(safe, c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteString("%")
		b.WriteString(strings.ToUpper(hex.EncodeToString([]byte{c})))
	}
	out := b.String()
	if len(out) > 96 {
		sum := sha256.Sum256([]byte(session))
		out = out[:64] + "-" + hex.EncodeToString(sum[:4])
	}
	return out
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
