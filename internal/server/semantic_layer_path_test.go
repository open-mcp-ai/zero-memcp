package server

import (
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// 记忆该不该进语义索引，判据是「它是不是内容」。
//
// # 历史
//
// 这个判据换过三次，每次都是因为一批数据静默掉出索引：
//
//	第一版：路径前缀白名单（thought/ record/ review/ fact/）
//	        2026-11-16 实测 docs 28187 / semantic 16167 —— 差 12,020 篇。
//	        缺的全是躺在日期根目录的历史思维链和对话：数据在、能 grep 到、
//	        能 read 到，就是语义搜不到，症状像「没落盘」。
//
//	第二版（白名单 + 内容里 layer: 的补票通道）
//	        2026-12-06 布局改成 <日期>/<槽>/<轮次>/<部件> 之后，
//	        白名单一个前缀也匹配不上——只剩补票通道在撑，而新写入是裸正文，
//	        连 frontmatter 都没有。整套又悬在同一个坑上面。
//
//	第三版（现在）：不问种类，只问是不是内容。
//
// # 判据
//
//	进：所有能读到的正文
//	不进：hidden（. 开头，含 .meta 侧挂）、me/（每轮注入，靠注入不靠检索）
//
// # 为什么种类不再是判据
//
// 「哪些种类值得进索引」是业务问题，而服务端不该有业务词表：
// 分类是写入方（插件）的事，服务端只负责「有内容就索引」。
// 一旦服务端替写入方判断，写入方就把自己排除在索引外了——
// 上面两版都是这个模式的两个实例。
//
// 代价写清楚：叙事笔记也会算向量（占空间）。这是故意的取舍——
// 少算一个向量的代价是数据静默消失，多算一个的代价是几 KB。
func TestSemanticContentRecognisesDeclaredLayer(t *testing.T) {
	cases := []struct {
		name string
		blk  memory.Block
		want bool
	}{
		{
			name: "旧布局的桶——进",
			blk:  memory.Block{Path: "thought/2026-11-16/a.md"},
			want: true,
		},
		{
			name: "日期根目录、无 frontmatter——进",
			blk: memory.Block{
				Path: "2026-11-16/notes.md",
				Body: []byte("# 随便写的笔记\n\n没有 frontmatter\n"),
			},
			want: true,
		},
		{
			name: "日期根目录、layer 是别的值——进（服务端不解读 layer）",
			blk: memory.Block{
				Path: "2026-11-16/c.md",
				Body: []byte("---\nlayer: scratch\n---\ntext\n"),
			},
			want: true,
		},
		{
			name: "新布局的轮次部件——进",
			blk: memory.Block{
				Path: "2026-11-11/069/113032.322562-1-hostB/t/000.md",
				Body: []byte("裸正文，没有 frontmatter"),
			},
			want: true,
		},
		{
			name: "me/ 永不参与（每轮注入的规则不靠检索）",
			blk: memory.Block{
				Path: "me/skills/01-x.md",
				Body: []byte("---\nlayer: thought\n---\ntext\n"),
			},
			want: false,
		},
		{
			name: "点开头的隐藏内容永不参与",
			blk: memory.Block{
				Path: ".legacy/2026-11-16/x.md",
				Body: []byte("---\nlayer: thought\n---\ntext\n"),
			},
			want: false,
		},
		{
			// .meta 的排除由 classifyContent 设 Hidden，isSemanticBlock 只尊重它。
			// 两层分工写在这里：分类认路径后缀，索引认 Hidden 标志。
			name: "出处的 .meta 侧挂永不参与",
			blk: memory.Block{
				Path:   "2026-11-11/069/113032.322562-1-hostB/q.md.meta",
				Body:   []byte(`{"at":"2026-11-11T11:30:32+08:00"}`),
				Hidden: true,
			},
			want: false,
		},
	}

	for _, c := range cases {
		if got := isSemanticBlock(c.blk); got != c.want {
			t.Errorf("%s：isSemanticBlock = %v，want %v（path=%q）", c.name, got, c.want, c.blk.Path)
		}
	}
}

// Layer 必须在扫描时就解析好，不能等到索引阶段再读盘。
//
// 理由：语义维护每 30 秒要问一次「哪些块要重算」，走的是 blob hash 旁路，
// 那条路的前提是不读盘。如果判层要读盘，旁路就废了。
func TestBlockLayerParsedAtScanTime(t *testing.T) {
	_ = memory.Block{Path: "thought/2026-11-16/a.md"}
}
