package config

import (
	"fmt"
	"os"
	"strings"
)

// Setup 是一次「初始化引导」收集到的信息。
//
// # 为什么需要这个结构
//
// «人只需要启动，配置都在 WebUI 里» 意味着第一次启动时**没有**配置文件，
// 而服务端硬性要求至少一个 [[user]]（否则没人能持有凭证）——
// 这个校验不能放松：放松了，一个没有用户的实例会静默地拒绝一切，
// 而拒绝的理由藏在权限代码里。
//
// 所以缺的那一步不是「放宽校验」，而是**补一个引导流程**：
// 服务在无配置时以「只能打开初始化页面」的模式启动，人设一个口令，
// 这时才第一次写出配置文件，之后一切照常。
//
// # 为什么表单只有一格：口令
//
// 引导页上的每一格都是「不填就走不下去」的负担，所以每问一项都要
// 有理由。三样东西里只有口令站得住：
//
//	名字   这台机器上只有一个人，名字没有正确答案。系统用户名就是
//	       诚实的答案（DefaultSetupUser），不该问。
//	仓库名 它是记忆的容器，名字确实会出现在每条写入结果里，但
//	       「先给一个、设置页能改」同样成立。给一个不是替他做决定，
//	       而是在他没有偏好时提供一个能改的起点。
//	口令   WebUI 得有凭证，而这是唯一一个只有他知道的值。
//
// 其余（数据目录、监听地址、索引开关、联想阈值）全部有正确答案可
// 推断或可以晚点再说，放在设置页里改。
type Setup struct {
	// User 是初始 root 用户名。空表示用 DefaultSetupUser()。
	User string
	// Password 是 WebUI 口令（同时也是这个人登录管理面的凭证）。
	Password string
	// Project 是第一个记忆仓库名。空表示用 DefaultSetupProject。
	//
	// 它是「层」的载体：层是仓库里的**文件夹**，所以想让记忆分成几层
	// 就在仓库里开几个文件夹，不受「一个项目一条分支」的限制。
	Project string
	// DataDir 与 Listen 是可选覆盖；空表示用内置默认。
	DataDir       string
	Listen        string
	DefaultBranch string
}

// DefaultSetupProject 是第一个记忆仓库的默认名。
//
// 用 "memory" 而不是 "record"：它描述的是「这里面装什么」，
// 而不是我们自己的某一种用法。名字会出现在每条写入结果里
// （memory@main:thought/…），所以它得读起来像那个东西本身。
const DefaultSetupProject = "memory"

// DefaultSetupUser 猜一个用户名：跑这个命令的人是谁。
//
// 用户不说自己叫什么的时候，系统里已经有答案了——环境变量里的
// 登录名。这比问一遍、或者硬填一个 "me" 都诚实：他既不用回答一个
// 没有正确答案的问题，事后在日志与权限表里看到的也是他认得的名字。
//
// 清洗而不是直接拒绝：Windows 的 USERNAME 可能带域
// （DOMAIN\user），而反斜杠在地址语法里是非法字符。直接拒绝会让
// 引导在那种环境下卡死在一个用户无法解决的错误上。
func DefaultSetupUser() string {
	for _, k := range []string{"USER", "USERNAME", "LOGNAME"} {
		if v := sanitizeName(os.Getenv(k)); v != "" {
			return v
		}
	}
	return "user"
}

// sanitizeName 只留下地址语法允许的字符。
//
// 截到 32 个字符：名字会出现在每条记忆地址与 ACL 规则里，
// 过长只是噪音。
func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' ||
			r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.'
		if !ok {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 32 {
			break
		}
	}
	return strings.Trim(b.String(), ".-")
}

// Validate 检查引导输入是否可用。
//
// 校验放在这里而不是 HTTP 层：这些规则与配置文件里的规则是同一套
// （用户名不能含 / 与 @、仓库名不能为空），分成两处写迟早会不一致。
func (s Setup) Validate() error {
	// 口令是唯一必填项：它是这个表单存在的理由（见上面 Setup 的注释）。
	if len(s.Password) < 8 {
		return fmt.Errorf("口令至少要 8 位")
	}
	if err := validPersonName(s.resolveUser()); err != nil {
		return fmt.Errorf("用户名: %w", err)
	}
	// 仓库名允许 owner/name 形式（多租户时用得上），所以逐段校验。
	for _, seg := range strings.Split(s.resolveProject(), "/") {
		if err := validPersonName(seg); err != nil {
			return fmt.Errorf("仓库名: %w", err)
		}
	}
	return nil
}

// resolveUser 返回实际会写进配置的用户名。
func (s Setup) resolveUser() string {
	if v := strings.TrimSpace(s.User); v != "" {
		return v
	}
	return DefaultSetupUser()
}

// resolveProject 返回实际会写进配置的仓库名。
func (s Setup) resolveProject() string {
	if v := strings.TrimSpace(s.Project); v != "" {
		return v
	}
	return DefaultSetupProject
}

// validPersonName 检查一个用户/仓库段名不会破坏地址语法。
//
// 这三个字符有结构含义：`/` 是仓库名的层级分隔，`@` 是
// 「仓库@分支」的分隔，`:` 是「地址:路径」的分隔。放进名字里会让
// 解析出错位——而错位之后每条记忆都会落到意料之外的地方。
//
// 复用 toml.go 里那个 validName（它管的是「哪些字符能在配置里当
// 标识符」），所以这一层只加地址语法特有的三条禁令。
func validPersonName(name string) error {
	if strings.ContainsAny(name, "/@:") {
		return fmt.Errorf("%q 不能包含 / @ :", name)
	}
	return validName(name)
}

// RenderSetup 生成初始化后的配置文件。
//
// # 为什么是「生成」而不是「模板填空」
//
// 这份文件从此是这个实例的唯一真相源，而它第一次出现时必须是
// **完整且自洽**的：能被自己的解析器读回来、能通过 Validate、
// 能被设置页按行编辑。所以它由代码直接生成，而不是从一份
// 带占位符的模板里替换字符串——模板里漏改一个占位符就是一次
// 「起不来」，而那种错在引导流程里最贵。
//
// 注释只写「为什么」，不写「是什么」：能改的项都在设置页里，
// 打开这个文件的人通常是想知道某个默认值背后的取舍。
func RenderSetup(s Setup) ([]byte, error) {
	if err := s.Validate(); err != nil {
		return nil, err
	}
	dataDir := s.DataDir
	listen := s.Listen
	if listen == "" {
		listen = "127.0.0.1:1729"
	}
	branch := s.DefaultBranch
	if branch == "" {
		branch = "main"
	}

	var b strings.Builder
	b.WriteString(`# zero-memcp 配置
#
# 这份文件由初始化引导生成，之后可以在 Web 界面「设置」里改大部分内容。
# 手改也没问题：设置页只重写它自己管的几个分节，其余内容逐字节保留。

[server]
`)
	if dataDir != "" {
		b.WriteString("data = " + tomlQuote(dataDir) + "\n")
	}
	b.WriteString("listen = " + tomlQuote(listen) + "\n")
	b.WriteString("default_branch = " + tomlQuote(branch) + "\n")
	b.WriteString(`
# 这台机器在同步拓扑里的名字（出现在 synclog 里）。留空用主机名。
# endpoint = "laptop"

[index]
# 检索索引。关掉之后仍可 write / read / ls / log，但 recall 与
# 语义搜索不可用——所以只在纯备份节点上关。
enabled = true
async   = true

[semantic]
# 嵌入模型。它决定语义搜索与「联想词」能不能用。
#
# 这里默认什么都不配：没有嵌入服务时关键词检索照常工作，
# 界面状态区会说明语义搜索未启用。
#
# 配上之后填这三行即可（endpoint 是 OpenAI 兼容的基地址，
# Ollama 就是 http://127.0.0.1:11434）：
#
# [[semantic.provider]]
# label    = "ollama"
# kind     = "http"
# endpoint = "http://127.0.0.1:11434"
# model    = "bge-m3"
# dim      = 1024

[wordgraph]
# 联想词：recall 一个词时顺带列出相关的词。
enabled = true
min_idf = 2.2
min_df  = 3
max_df  = 30000
# warm    = false   # 全库预热在 14 万篇的库上要几十小时，默认关闭

`)
	user := s.resolveUser()
	project := s.resolveProject()
	b.WriteString("[[user]]\n")
	b.WriteString("name = " + tomlQuote(user) + "\n")
	b.WriteString("root = true\n")
	// pwd 设成第一个仓库：于是这个人可以直接 `put $TEXT`，不必写全路径。
	//
	// 这不是替他做业务决定——仓库是他自己填的，而「默认写哪个仓库」
	// 是任何一个实例都必须回答的问题（空答案意味着每次写入都得写
	// 全路径，而新手第一件事就是漏写）。
	b.WriteString("pwd  = " + tomlQuote(project) + "\n")
	b.WriteString(`
[[project]]
`)
	b.WriteString("name  = " + tomlQuote(project) + "\n")
	b.WriteString("owner = " + tomlQuote(user) + "\n")
	b.WriteString("mode  = \"rwx------\"\n")
	return []byte(b.String()), nil
}

// tomlQuote 把一个字符串写成 TOML 基本字符串。
//
// Windows 路径必须转成正斜杠：反斜杠在 TOML 双引号里是转义符，
// C:\Users\me 里的 \U 会被当成 Unicode 转义而直接报错。
// TOML 与 Go 的 os 包在 Windows 上都认正斜杠，转一下既合法又等价。
func tomlQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, "/")
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}
