// Command flattend 把 `sessions/<session>/record/<日期>/...` 压成
// `sessions/<session>/<日期>/...`。
//
// # 为什么
//
// 会话目录里本来就只有一种东西：这一轮的存档。再夹一层 `record/` 是把
// 「记录的种类」说第二遍，带不来任何区分度——实测 main.chat 的 35,993 条
// 会话路径 100% 都在 record/ 里。
//
// 保留 thought/（配不上轮次的思维链）：它们确实不是「某一轮」，需要与
// 时间桶区分。
//
// # 用法
//
//	flattend -repo <git目录> -src main.chat -dry
//	flattend -repo <git目录> -src main.chat -dst main.chat.flat
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
)

const prefix = "sessions/"

// flatten 把 `sessions/<s>/record/...` 变成 `sessions/<s>/...`。
//
// 只剥**紧跟在会话名后面的那一个** record 段。不能用全局替换：
// 轮次 id 之后的路径里也可能出现 record（比如某个文件真叫 record），
// 全局替换会改坏不该改的东西。
func flatten(path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, prefix)
	if !ok {
		return path, false
	}
	i := strings.Index(rest, "/")
	if i < 0 {
		return path, false
	}
	sess, tail := rest[:i], rest[i+1:]
	if tail == "record" {
		return path, false // 只剩 record，没有子路径，不动
	}
	tail, ok = strings.CutPrefix(tail, "record/")
	if !ok {
		return path, false
	}
	return prefix + sess + "/" + tail, true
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

	moved := map[string]string{}
	for _, e := range entries {
		if to, ok := flatten(e.Path); ok {
			moved[e.Path] = to
		}
	}
	fmt.Printf("要压平 %d 条\n", len(moved))
	if len(moved) == 0 {
		return
	}

	if *dry {
		n := 0
		for from, to := range moved {
			if n >= 8 {
				break
			}
			n++
			fmt.Printf("  %s\n    -> %s\n", from, to)
		}
		fmt.Println("dry run，没有写盘")
		return
	}

	// 目标分支不是源分支时，没移动的条目也要写：dst 是空表，只写变了的
	// 会静默少掉一大批（这个问题在 resess / rethought 里各踩过一次）。
	if target != *src {
		copied := 0
		for _, e := range entries {
			if _, ok := moved[e.Path]; ok {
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

	// 先写后删。反过来中途崩了就是内容丢失。
	// 遍历 entries 而不是 map：输出顺序稳定，中途失败也能从日志看出停在哪。
	done := 0
	for _, e := range entries {
		to, ok := moved[e.Path]
		if !ok {
			continue
		}
		data, err := repo.Read(*src, e.Path)
		if err != nil {
			fmt.Fprintf(os.Stderr, "  read %s: %v\n", e.Path, err)
			continue
		}
		if err := repo.Write(target, to, data, gitstore.ModeContent); err != nil {
			fmt.Fprintf(os.Stderr, "  write %s: %v\n", to, err)
			continue
		}
		done++
		if done%20000 == 0 {
			fmt.Printf("  ...%d/%d\n", done, len(moved))
		}
	}
	for _, e := range entries {
		if _, ok := moved[e.Path]; !ok {
			continue
		}
		if err := repo.Delete(target, e.Path); err != nil {
			fmt.Fprintf(os.Stderr, "  del %s: %v\n", e.Path, err)
		}
	}
	// 写入是异步入队（dirty 层），不 flush 目标分支根本不出现。
	if err := repo.Flush(); err != nil {
		fail("flush: %v", err)
	}
	msg := fmt.Sprintf("flattend: 会话目录去掉 record/ 层（%d 条）", done)
	if _, err := repo.Commit(target, msg); err != nil {
		fail("commit %s: %v", target, err)
	}
	fmt.Printf("完成：%d 条\n", done)
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
	os.Exit(1)
}
