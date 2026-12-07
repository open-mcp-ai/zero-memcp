package server

import (
	"fmt"
	"sort"
	"strings"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
)

// 一轮的各个部件在存储上是分开的文件（内容寻址、跨轮去重都靠这个），
// 但**读的时候必须重新拼成一轮**。
//
// # 为什么这是必须的
//
// 按部件读的代价是上下文断裂：搜到第 3 片思维链，拿到一个 t/003.md 地址，
// 读完只知道第 3 片说了什么——第 1、2 片是什么、问题是什么、结论是什么，
// 全都不知道。而要补全就得再发 3 次 read。实际用起来的结果不是「多几次
// 往返」，是**根本不会去补**：模型看到一片思维链就开始回答，然后用错误的
// 前提给出自信的结论。
//
// # 判据
//
//	read <轮次目录>    -> 整轮：问、答、全部思维链、出处
//	read <具体文件>    -> 那一个文件（要精确取某一片时仍然可以）
//
// 目录与文件的区分是**路径形态**：轮次目录没有扩展名，部件都有 .md。
// 不猜内容、不查索引，只看名字。

// readDir 判断一个路径是不是目录，并给出它下面的文件。
//
// 用 List 而不是 Read：这里要的正是「这底下有什么」，而 Read 只回答
// 「这个路径的内容」。找不到任何条目就返回 nil——调用方据此回落成
// 「文件不存在」，与不存在的文件走同一条路。
func (s *Server) dirEntries(repo *gitstore.Repo, branch, dir string) ([]string, error) {
	// ListUnder 而不是 List：后者为了填 Size 会把全库每个 blob 解压一遍
	// （实测 15,809 条目 25 秒），而这里只要名字。read 一个轮次目录
	// 曾经因此超时，而 read 其中的文件是 200ms。
	paths, err := repo.ListUnder(branch, dir)
	if err != nil {
		// 工作层整棵子树被替换时 ListUnder 拒绝回答（展开它正是它要
		// 避开的开销）。这时退回全量，正确优先于快。
		entries, lerr := repo.List(branch)
		if lerr != nil {
			return nil, lerr
		}
		prefix := strings.Trim(dir, "/") + "/"
		out := make([]string, 0, len(entries))
		for _, e := range entries {
			if strings.HasPrefix(e.Path, prefix) {
				out = append(out, e.Path)
			}
		}
		if len(out) == 0 {
			return nil, nil
		}
		sort.Strings(out)
		return out, nil
	}
	if len(paths) == 0 {
		return nil, nil
	}
	return paths, nil
}

// renderRound 把一轮渲染成一个可读单元。
//
// 顺序固定：问、答、思维链按片号。出处放末尾（与单篇 read 一致：
// 摘要窗口只取前 120 个字符，那里该给正文）。
//
// 出处文件（src.md / ses.md）与 .meta 侧挂不出现在正文里——它们不是
// 这一轮说了什么，而是「谁写的」，混进来会让读者分不清哪些是内容。
func (s *Server) renderRound(repo *gitstore.Repo, branch, dir string, files []string) (string, error) {
	read := func(p string) (string, bool) {
		d, err := repo.Read(branch, p)
		if err != nil {
			return "", false
		}
		return strings.TrimRight(string(d), "\n"), true
	}

	var sb strings.Builder
	sb.WriteString("=== 轮次 " + strings.TrimPrefix(dir, "/") + " ===\n")

	wrote := false
	section := func(label, path string) {
		body, ok := read(path)
		if !ok || strings.TrimSpace(body) == "" {
			return
		}
		sb.WriteString("\n" + label + "：\n" + body + "\n")
		wrote = true
	}
	section("问", dir+"/q.md")
	section("答", dir+"/a.md")

	// 思维链：按片号排，不按字典序（000…009…010 的字典序正好也是片号序，
	// 但如果哪天名字变长（0100）字典序就会错，所以显式按数字排）。
	type piece struct {
		path string
		n    int
	}
	var pieces []piece
	for _, f := range files {
		if !strings.HasPrefix(f, dir+"/t/") || provSidecar(f) {
			continue
		}
		pieces = append(pieces, piece{f, numericSuffix(trimExt(pathBase(f)))})
	}
	sort.Slice(pieces, func(i, j int) bool { return pieces[i].n < pieces[j].n })
	if len(pieces) > 0 {
		sb.WriteString(fmt.Sprintf("\n思维链 %d 片：\n", len(pieces)))
		for _, p := range pieces {
			body, ok := read(p.path)
			if !ok {
				continue
			}
			sb.WriteString("--- " + strings.TrimPrefix(p.path, dir+"/") + " ---\n" + body + "\n")
			wrote = true
		}
	}

	if !wrote {
		// 目录里有东西，但一个部件都没有（比如只放了 .meta）。
		// 不返回空串：空串会被当成「未命中」，而这里的情况是「目录在、
		// 内容不在」，两者的差别对调用方是「换个地址」和「这条路走不通」。
		return "", fmt.Errorf("no readable pieces in %s", dir)
	}
	// 出处取自这一轮的部件（q.md 的 .meta，没有就退到 src.md / ses.md）。
	if prov, ok := s.provFor(repo, branch, dir+"/q.md"); ok {
		if line := provenanceLine(prov); line != "" {
			sb.WriteString("\n" + line + "\n")
		}
	}
	return sb.String(), nil
}

// renderDirList 列出目录里的条目——不是轮次目录时用它。
//
// 为什么需要：`ls` 是按日期列切片，不是列目录；而「read 一个目录」
// 是唯一能回答「这一层下面有什么」的入口。
func renderDirList(dir string, files []string) string {
	var sb strings.Builder
	sb.WriteString("=== 目录 " + strings.TrimPrefix(dir, "/") + " ===\n")
	for _, f := range files {
		sb.WriteString("  " + strings.TrimPrefix(f, strings.Trim(dir, "/")+"/") + "\n")
	}
	return sb.String()
}

// numericSuffix 取名字末尾的数字（001 -> 1）。取不到返回一个很大的数，
// 让没有编号的部件排在最后而不是最前。
func numericSuffix(s string) int {
	i := len(s)
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	if i == len(s) {
		return 1 << 30
	}
	n := 0
	for _, r := range s[i:] {
		n = n*10 + int(r-'0')
	}
	return n
}

// roundAddrOf 把一个部件地址换成它所在的轮次目录地址。
//
// 只在真的处于轮次目录里时才换。旧布局（weft 还没迁）的 thought 与 record
// 在**不同目录**，此时返回原地址——否则会给出一个目录地址，而那个目录里
// 有几百篇同一天的切片，读它等于把一天的内容全拉进上下文。
func roundAddrOf(addr string) string {
	i := strings.LastIndex(addr, "/")
	if i <= 0 {
		return addr
	}
	dir := addr[:i]
	j := strings.LastIndex(dir, "/")
	if j < 0 {
		return addr
	}
	if !isRoundDirName(dir[j+1:]) {
		return addr
	}
	return dir
}
