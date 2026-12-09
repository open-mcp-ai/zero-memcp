// Command resess 把存量数据洗成「会话在路径里」的新格式。
//
// # 为什么要有这个工具
//
// 早先会话 id 写在轮次目录的 ses.md（新写入）或正文的 frontmatter
// 信封里（老数据），而查询侧要建一张全量 path->hash 表才能知道哪一轮
// 属于哪条会话——main.chat 的 96,072 条要 38.6 秒。
//
// 把会话写进路径段之后，查询变成前缀定位，写入也不再多一个文件。
//
// # 规则
//
//	有会话：record/<日期>/<槽>/<轮次id>/q.md
//	     -> sessions/<session>/record/<日期>/<槽>/<轮次id>/q.md
//	无会话：路径不变
//
// 层名（record/thought/fact）留在会话目录**里面**：它是 scope 的路径
// 前缀（persona 配的正是 `...@branch:record`），而 addrUnderScope 按
// 前缀匹配。剥掉它，带路径的 scope 会静默地一条都取不到会话内容。
//
// ses.md 不再产生；.meta 保留（带着 at/source/endpoint），只把 session
// 字段清空——两处事实留着迟早会打架。
//
// # 用法
//
//	# 先看要发生什么
//	resess -repo <git目录> -src main.record -dry
//	# 从备份库的信封里捞 session，再洗
//	resess -repo <git目录> -src main.chat -sessions sess_chat.tsv
//
// 默认不原地洗：洗数据的工具不该顺手改写唯一的一份原件。
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
)

type move struct{ from, to string } // to == "" 表示删除

func main() {
	repoPath := flag.String("repo", "", "仓库路径（.git 目录）")
	src := flag.String("src", "", "源分支")
	dst := flag.String("dst", "", "目标分支（留空 = 原地洗）")
	dry := flag.Bool("dry", false, "只报告，不写盘")
	sessFile := flag.String("sessions", "", "会话映射表（路径前缀 TAB session）")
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

	// 外部映射表优先。上一轮迁移用的是**已经洗过一遍的副本**，信封在
	// 那一轮就被剥掉了，于是 .meta 的 session 全是空字符串。备份库的
	// 正文里还留着原始信封：
	//
	//	---
	//	source: jian-v2
	//	session: 01a1c790-ba96-7565-b9a1-9708f65b7ac5
	//	---
	//
	// 这份表由 sessmap.py 从备份库读出来。键是路径前缀：一轮的 q/a/t
	// 各有自己的路径，但共享同一个轮次目录前缀，按前缀匹配一次就够。
	prefixSess := map[string]string{}
	if *sessFile != "" {
		data, err := os.ReadFile(*sessFile)
		if err != nil {
			fail("read sessions: %v", err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			if line == "" {
				continue
			}
			k, v, ok := strings.Cut(line, "\t")
			if ok && k != "" && v != "" {
				prefixSess[k] = v
			}
		}
		fmt.Printf("外部会话映射：%d 条\n", len(prefixSess))
	}

	// 再读 .meta，建「轮次目录 -> session」表。
	//
	// 读两遍（先建表、再搬）而不是边读边写：边读边写会让 List 的结果
	// 在遍历中途变化。洗数据宁可慢一点也要可重入。
	sessByDir := map[string]string{}
	for _, e := range entries {
		// 两种出处摆法都要读：新写入的轮次有 ses.md，存量是 per-piece 的 .meta。
		// 只读一种的话，另一种数据的会话会静默丢掉——洗完之后它们看起来
		// 就跟「从来没有过会话」一模一样，没有任何报错。
		var sess string
		switch {
		case strings.HasSuffix(e.Path, "/ses.md"):
			if data, err := repo.Read(*src, e.Path); err == nil {
				sess = strings.TrimSpace(string(data))
			}
		case strings.HasSuffix(e.Path, ".meta"):
			data, err := repo.Read(*src, e.Path)
			if err != nil {
				continue
			}
			var m struct {
				Session string `json:"session"`
			}
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			sess = strings.TrimSpace(m.Session)
		default:
			continue
		}
		if sess == "" {
			continue
		}
		if dir := roundDirOf(e.Path); dir != "" {
			if _, ok := sessByDir[dir]; !ok {
				sessByDir[dir] = sess
			}
		}
	}
	fmt.Printf("带会话的轮次目录：%d 个\n", len(sessByDir))

	// 计算每条路径的新位置。
	toOf := make(map[string]string, len(entries))
	for _, e := range entries {
		if strings.HasSuffix(e.Path, "/ses.md") {
			toOf[e.Path] = "" // 删除
			continue
		}
		sess := sessionFor(e.Path, sessByDir, prefixSess)
		if sess == "" {
			continue
		}
		toOf[e.Path] = "sessions/" + sanitizeSession(sess) + "/" + e.Path
	}

	nDel, nMove := 0, 0
	for _, to := range toOf {
		if to == "" {
			nDel++
		} else {
			nMove++
		}
	}
	fmt.Printf("要移动 %d 条，删除 ses.md %d 条\n", nMove, nDel)

	if *dry {
		shown := 0
		for from, to := range toOf {
			if shown >= 20 {
				break
			}
			shown++
			if to == "" {
				fmt.Printf("  DEL  %s\n", from)
			} else {
				fmt.Printf("  MOVE %s\n    -> %s\n", from, to)
			}
		}
		fmt.Println("dry run，没有写盘")
		return
	}

	// 先写后删。反过来中途崩了就是内容丢失；先写最多留下重复，而重复
	// 可以重跑（同一 to 覆盖写是幂等的）。
	//
	// 没有移动的条目**也要写**：dst 是新分支时它是一张空表，只写「变了的」
	// 会让新分支静默地少掉一批文件——实测 11,908 条里会少 92 条，而且
	// 不报错，只在核对条目数时才看得出来。
	done := 0
	for _, e := range entries {
		to, moved := toOf[e.Path]
		if !moved {
			to = e.Path
		}
		if to == "" {
			continue
		}
		data, err := repo.Read(*src, e.Path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  read %s: %v\n", e.Path, err)
			continue
		}
		if strings.HasSuffix(e.Path, ".meta") {
			data = clearSession(data)
		}
		if err := repo.Write(target, to, data, gitstore.ModeContent); err != nil {
			fmt.Fprintf(os.Stderr, "  write %s: %v\n", to, err)
			continue
		}
		done++
		if done%5000 == 0 {
			fmt.Printf("  ...%d/%d\n", done, len(entries))
		}
	}
	// 旧路径必须显式删：dirty 层是「写入即新增」，不会把旧路径自动搬走。
	for from, to := range toOf {
		if to == "" || from == to {
			continue
		}
		if err := repo.Delete(target, from); err != nil {
			fmt.Fprintf(os.Stderr, "  del %s: %v\n", from, err)
		}
	}
	// 写入是异步入队（dirty 层），不 flush 的话目标分支根本不会出现——
	// 而进程一退，队列跟着没，看起来就像「跑了 65 秒什么都没干」。
	if err := repo.Flush(); err != nil {
		fail("flush: %v", err)
	}
	if _, err := repo.Commit(target, "resess: 会话进路径（ses.md/frontmatter -> sessions/<id>/）"); err != nil {
		fail("commit %s: %v", target, err)
	}
	fmt.Printf("完成：%d 条\n", done)
}

// sessionFor 找这条路径所属的会话。
//
// 两个来源，按可靠性排序：.meta/ses.md（写入时就在）优先，外部映射表
// （从备份库的信封里捞回来的）兜底。两者都没有就是真没有会话。
func sessionFor(path string, byDir map[string]string, byPrefix map[string]string) string {
	if dir := roundDirOf(path); dir != "" {
		if s, ok := byDir[dir]; ok {
			return s
		}
	}
	// 前缀匹配：逐级往回退。q.md 的键是轮次目录，单片的键带 .md，
	// 两种都在表里，所以不能只比一次。
	probe := path
	for probe != "" {
		if s, ok := byPrefix[probe]; ok {
			return s
		}
		i := strings.LastIndex(probe, "/")
		if i < 0 {
			break
		}
		probe = probe[:i]
	}
	return ""
}

// roundDirOf 返回路径所属的轮次目录，不在轮次里则返回空串。
//
// 与 internal/server 的同名函数同规则，这里独立实现是因为它不导出。
// 轮次 id 是目录名（新数据）或文件名前缀（老数据），两种都要认。
func roundDirOf(path string) string {
	segs := strings.Split(path, "/")
	for i := len(segs) - 1; i >= 0; i-- {
		if isRoundName(segs[i]) {
			return strings.Join(segs[:i], "/")
		}
		// 老数据：`<槽>/<轮次id>.md` 或 `<槽>/<轮次id>.md.meta`
		base := strings.TrimSuffix(strings.TrimSuffix(segs[i], ".meta"), ".md")
		if isRoundName(base) {
			return strings.Join(segs[:i], "/")
		}
	}
	return ""
}

func isRoundName(s string) bool {
	if len(s) < 15 {
		return false
	}
	for i := 0; i < 6; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s[6] == '.' && s[13] == '-'
}

// sanitizeSession 必须与 internal/server 的同名函数逐字节一致，
// 否则迁移后的路径和运行时写的路径对不上。
func sanitizeSession(session string) string {
	session = strings.TrimSpace(session)
	if session == "" {
		return ""
	}
	var b strings.Builder
	for i := 0; i < len(session); i++ {
		c := session[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	out := b.String()
	if len(out) <= 96 {
		return out
	}
	sum := sha256.Sum256([]byte(session))
	return out[:64] + "-" + hex.EncodeToString(sum[:8])
}

// clearSession 把 .meta 里的 session 清空。
//
// 会话已经是路径的一部分，留着两处事实迟早会打架——重洗时就分不清
// 哪份是新的。at/source/endpoint 保留，别处还在用。
func clearSession(data []byte) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil {
		return data
	}
	if _, ok := m["session"]; !ok {
		return data
	}
	m["session"] = json.RawMessage(`""`)
	// 键排序：同一份数据每次洗出的字节必须一致，否则 git 里会多出
	// 一堆只是键顺序不同的「新」对象。
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		b.Write(kb)
		b.WriteByte(':')
		b.Write(m[k])
	}
	b.WriteString("}\n")
	return []byte(b.String())
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
