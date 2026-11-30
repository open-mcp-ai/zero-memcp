// Package manifest 解析 SKILL.md 的声明部分。
//
// 只有 100755 的条目（规则）才会被当成 manifest 解析——
// 普通内容（100644）写了也不生效，避免切片伪造写入规则。
package manifest

import (
	"strings"
	"time"
)

// Policy 是从 SKILL.md 里读出的动作策略。
type Policy struct {
	// Name 是项目/模块名。
	Name string
	// Target 是写入目标仓库名。空表示用项目自己。
	Target string
	// Span 是日期目录下再分一层的**槽宽**（如 "10m"）。
	//
	// 这不是可选功能：单目录文件数会一直涨到几千，而 Git 的 tree 是
	// 不可变对象——往一个已有 6514 个文件的目录再写一条，要重写整张表。
	// 所以路径永远是「日期/槽/文件」，Span 只决定槽有多宽。
	//
	// 为什么要分：单目录文件数决定 tree 对象大小，而 tree 是不可变结构——
	// 往一个已有 3000 文件的目录再写一条，要重写 163 KB 的 tree。
	// 实测 thought/2026-11-11 = 3006 文件 / 163 KB，一天两千条写入
	// 就是 300 MB 的 tree 反复重写。
	//
	// 槽名 = 当天从 00:00 起的第几个 Span（0 开始），所以路径依然是
	// 纯函数：给定时间就能算出落在哪个目录，不需要查表。
	//
	// 为什么是「日期目录 + 数字槽」而不是纯数字桶：纯数字桶要保持
	// 叶子小，桶数就必须多，而桶数直接变成父目录的条目数——
	// span=10m 时一年 52,560 个桶，父目录 tree 2.6 MB，
	// 而且每小时开 6 个新桶，等于把热点从叶子搬到了父级。
	// 日期目录是冷目录（一天最多被创建一次），数字槽才是热的那个。
	Span time.Duration
	// Kinds 是允许写入的分类列表。空表示用默认白名单。
	Kinds []string
	// Inject 报告是否注入系统提示：every_turn / never（缺省根据文件名与 mode）
	Inject string
	// Index 报告是否进倒排索引：full / on_demand / none
	Index string
	// Tree 声明会话记录与默认写入落在那棵子树下（缺省为空，落根）。
	Tree string
	// Stream 标记这是「流水」项目：会话记录、日常笔记默认落这里。
	//
	// 为什么需要它：put 不带目标时，服务端要在多个可写项目里挑一个。
	// 早先是「挑第一个可写的」——那是个偶然成立的默认，改个挂载表
	// 顺序就可能把流水写进身份库，而且不报错。
	//
	// 现在由项目自己声明：谁写 stream: true，谁就是流水归宿。
	// 一个都不声明时，才回退到「唯一可写项目」；多于一个则报错，
	// 逼调用方显式指定——沉默地选错，比报错难查得多。
	Stream bool
}

// Default 返回未声明时的兜底策略。
// DefaultSpan 是日期目录下再分一层的默认跨度。
//
// 为什么默认不再是「不分槽」：单目录文件数会一直涨到几千，
// 而 Git 的 tree 是不可变对象——往一个已有 3000 文件的目录再写一条，
// 要重写整张 163 KB 的表。实测 thought/2026-11-27 = 6514 个文件，
// 每条新记录都在重写它。
//
// 10 分钟这一档是被数据挑出来的：一天 144 个槽、每槽约 21 篇，
// 同时落在两条约束内——叶目录「人滚动不难受」（约 100 以内），
// 以及每次写入只重写 1.1 KB 而不是 161 KB。
//
// 想回到老布局（日期目录直下）的项目，在 SKILL.md 里写 span: 0s。
const DefaultSpan = 10 * time.Minute

func Default(project string) Policy {
	return Policy{
		Name:   project,
		Target: project,
		Span:   DefaultSpan,
		Kinds:  []string{"fact", "episode", "preference", "observation"},
	}
}

// Parse 从 Markdown 文本的 YAML frontmatter 提取策略。
// 不带 frontmatter 或没有 write 节的，返回 Default。
func Parse(project string, raw []byte) Policy {
	p := Default(project)
	s := string(raw)
	if !strings.HasPrefix(s, "---") {
		return p
	}

	lines := strings.Split(s, "\n")
	end := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			end = i
			break
		}
	}
	if end < 0 {
		return p
	}

	fmLines := lines[1:end]
	inWrite := false

	for _, line := range fmLines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		// 顶层键
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			k, v, ok := strings.Cut(trimmed, ":")
			if !ok {
				continue
			}
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			if k == "write" {
				inWrite = true
				continue
			}
			inWrite = false
			switch {
			case k == "name" && v != "":
				p.Name = v
			case k == "inject":
				p.Inject = strings.ToLower(v)
			case k == "index":
				p.Index = strings.ToLower(v)
			case k == "stream":
				p.Stream = v == "true" || v == "yes" || v == "1"
			}
			continue
		}

		// write: 下的缩进字段
		if inWrite {
			k, v, ok := strings.Cut(trimmed, ":")
			if !ok {
				continue
			}
			k = strings.TrimSpace(k)
			v = strings.TrimSpace(v)
			switch k {
			case "target":
				if v != "" {
					p.Target = v
				}
			case "span":
				// 接受 Go duration 写法（"10m"、"600s"、"1h"）。
				//
				// 只调宽度，不能关。分槽不是可选功能：不分槽的目录
				// 实测涨到 6514 个文件，每条新写入都在重写那张 tree。
				// 早先允许 0（= 关掉）是个错误的开口——默认值当时也是 0，
				// 于是功能做了却从没被打开过，数据一天天堆进同一个目录。
				if d, err := time.ParseDuration(v); err == nil && d > 0 {
					p.Span = d
				}
			case "kinds":
				// 支持 [a, b, c] 或多行
				v = strings.Trim(v, "[]")
				var kinds []string
				for _, item := range strings.Split(v, ",") {
					item = strings.TrimSpace(item)
					if item != "" {
						kinds = append(kinds, item)
					}
				}
				if len(kinds) > 0 {
					p.Kinds = kinds
				}
			}
		}
	}

	return p
}

// AllowsKind 判断某分类是否允许写入。
func (p Policy) AllowsKind(kind string) bool {
	for _, k := range p.Kinds {
		if k == kind {
			return true
		}
	}
	return false
}
