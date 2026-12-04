package config

import (
	"fmt"
	"strings"
)

// RenderDefault 生成一份「第一次启动时写出来的」配置文件。
//
// # 为什么要有它
//
// 拿到这个软件的人第一件事是把它跑起来。此前跑到的那一步给了
// 一个能写不能搜的实例：索引默认关、一个项目都没有、嵌入服务没配——
// 而他看不到任何一行解释（日志里那行 "index: disabled by
// configuration" 不会有人在第一次启动时去翻）。
//
// 现在的做法是：第一次 serve 时**写出一份完整的、带注释的配置文件**，
// 然后照着它启动。于是：
//
//   - 用户零配置就能跑起来（不必知道 TOML 是什么）
//   - 但他确实有一份文件可以看、可以改
//   - 想调什么，注释就在旁边
//
// # 为什么带这么多注释
//
// 这份文件是这个软件唯一「自带说明书」的地方。人在改配置时不会去
// 翻文档，但会读眼前这几行。所以每一条都写清「为什么」而不只是
// 「是什么」——尤其那些反直觉的默认值。
//
// dataDir 会被写进 [server] data；空表示让服务端按默认规则推导。
func RenderDefault(dataDir string) []byte {
	var b strings.Builder
	b.WriteString(`# zero-memcp 配置文件
#
# 这份文件是第一次启动时自动生成的。可以直接改，改完重启生效。
# 每一项都有默认值，删掉某一行就会退回默认——所以「只写你想改的」
# 是完全可行的用法。
#
# 三个最常改的东西：
#   1. 数据放哪          [server] data
#   2. 用哪个嵌入模型    [semantic] 与 [[semantic.provider]]
#   3. 谁有权限          [[user]] / [[project]] / [[access]]

[server]
`)
	if dataDir != "" {
		b.WriteString("data = " + tomlString(dataDir) + "\n")
	}
	b.WriteString(`# listen 是对外地址。只在本机用就保持 127.0.0.1。
listen = "127.0.0.1:1729"

# default_branch 是记忆写在哪个分支上。地址形如 memory@main:path。
#
# 显式写出来是因为代码里的内置默认是 "zero"——那是这个项目自己
# 的历史遗留（它的第一个部署把默认分支叫 zero），对新用户毫无意义。
# 新实例一律 main。
default_branch = "main"

# endpoint 是这台机器在同步拓扑里的名字（出现在日志与 synclog 里）。
# 留空则用主机名。多机同步时建议显式写一个短名，如 "laptop"、"3060"。

[index]
# 建不建检索索引。关掉之后仍可 write / read / ls / log / grep，
# 但 recall 与语义搜索不可用——所以只在纯备份节点上才关。
#
# 索引默认开：装了却搜不了是最糟的第一印象。
enabled = true

# 后台建索引：进程立刻可服务，索引在后台一段段建起来。
async = true

[semantic]
# 嵌入模型。它是语义搜索与「联想词」的前提。
#
# **什么都不配也可以**：启动时会自动探测本机的
# Ollama(11434) / LM Studio(1234) / LocalAI(8080) / vLLM(8000)，
# 找到就用。没找到则只有关键词搜索，其它功能照常。
#
# 想用远端的嵌入服务，把下面的 provider 取消注释并改地址：
#
# [[semantic.provider]]
# label    = "my-embedder"
# kind     = "http"
# endpoint = "http://10.0.0.2:11434"
# model    = "bge-m3"
# dim      = 1024
# timeout  = "30s"

[[user]]
# 默认用户。root = true 表示不受权限检查约束（相当于 POSIX 的 uid 0）。
name = "me"
root = true
# pwd 是默认工作目录（项目名）。设了它就能用相对路径写记忆。
pwd  = "memory"

[[project]]
# 默认项目。写记忆的地址形如 memory@main:thought/2026-12-01/xxx.md。
name  = "memory"
owner = "me"
mode  = "rwx------"

[wordgraph]
# 联想词：recall 一个词时，顺带列出跟它相关的词。
#
#    recall 冒领
#    → ...命中列表...
#    [related to 冒领] 像框 头像 装鱼 领头 删帖
#
# 它是纯增量功能：关掉不影响任何检索结果，只是少一行输出。
# 代价是启动时要在后台建一张词关联表（库越大越久，几十万篇约几分钟），
# 表本身常驻约 100MB。
enabled = true

# 三道阈值。改之前先看这里，它们决定质量：
#
#   min_idf  是「够不够格当邻居」的闸。出现率超过约 12% 的词
#            （不是／什么／没有／endpoint）idf 低于 2.2，不进邻居列表。
#            注意它对**语料规模免疫**——换个小库也是同一套语义。
#   min_df   挡长尾：只出现过一两次的词连出来的边没有统计意义。
#   max_df   只是成本上界，不参与质量判断。0 表示不设上界。
min_idf = 2.2
min_df  = 3
max_df  = 30000

# warm 决定启动时是否预建整张表。惰性算一个词要 40~300ms，
# 而一次 recall 要问五六个词——不预热等于把 recall 拖成两倍慢查询。
warm = true

# ── 下面这些都可以不写，默认值已经够用 ──

# [commit]
# interval = "30s"   # 攒多久提交一次
# count    = 50      # 或攒够多少条

# [gc]
# interval = "24h"   # git gc 周期

# [sync]
# interval = "5m"    # 与远端同步的周期

# [[remote]]
# 多机同步：把本项目推到另一台机器。
# project   = "memory"
# name      = "backup"
# url       = "http://10.0.0.3:1729"
# push      = ["main"]
# push_only = true   # 只推不拉，备份端不会反过来覆盖本机
# auto_sync = true
`)
	return []byte(b.String())
}

// tomlString 把一个字符串写成 TOML 基本字符串。
//
// Windows 路径必须转成正斜杠：反斜杠在 TOML 双引号里是转义符，
// C:\Users\me 里的 \U 会被当成 Unicode 转义而直接报错。
// TOML 与 Go 的 os 包在 Windows 上都认正斜杠，转一下既合法又等价。
func tomlString(s string) string {
	s = strings.ReplaceAll(s, `\`, "/")
	s = strings.ReplaceAll(s, `"`, `\"`)
	return fmt.Sprintf("%q", s)
}
