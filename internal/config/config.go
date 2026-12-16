package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
)

// File 是整份配置的语义形态。
type File struct {
	Server   Server
	Commit   Commit
	GC       GC
	Sync     Sync
	Semantic Semantic
	Users    []User
	Groups   []Group
	Listens  []ListenBlock
	Projects []Project
	Access   []AccessRule
	Remotes  []Remote
	Erase    EraseConfig
	Search   SearchConfig
	Index    IndexConfig
	AuthKeys []AuthKey

	// Path 是它被读出来的位置，仅用于错误信息与日志。
	Path string
}

// EraseConfig 控制世界树改写（erase/replace）的第二道门。
//
// 配了 public_key 或 require_ticket = true 后，光有 x 能力令牌还不够，
// 每次改写必须附带持私钥人现场签出的单次票据。
type EraseConfig struct {
	PublicKey     string
	RequireTicket bool
}

// Index 控制这台实例要不要建索引。
//
// 为什么默认关闭：索引（倒排表 + 树快照 + 正文缓存 + 向量）服务的是
// read/grep/recall，而这些只有一个「活节点」才需要。冷备份节点的职责
// 只有一条——收下命令流、落进 Git、定时折成 commit。给它建索引是在
// 4GB 的板子上白烧 2.3GB 内存和 20 秒启动，实测宿主只剩 154MB 可用。
//
// 默认关闭还有一层：不配置就不做重活，比「配置错了才发现」安全。
// 要搜索的实例必须显式声明：[index] enabled = true。
//
// 未启用时绝不静默：recall/grep 直接报错，status 明写 index: disabled。
// 「返回空结果」会被当成「库里没有」，那是最坏的一种误导。

// WordGraphConfig 是词关联图的配置。
type WordGraphConfig struct {
	// Enabled 是总开关。关掉时 recall 不带联想词，也不建任何图。
	Enabled bool

	// MinDF 是参与连边的最小文档频次：挡长尾（只出现一两次的词，
	// 连出来的边没有统计意义）。
	MinDF int

	// MinIDF 是参与连边的最低逆文档频率——**过滤样板词的正解**。
	//
	// 它对语料规模不敏感：出现在 90% 文档里的词（endpoint/source/2026）
	// 无论在 1000 篇还是 100 万篇的库里，idf 都趋近 0。
	// 而 df 上限是绝对值，换个规模的库就完全失效——
	// 实测 max_df=3000 在 8.4 万篇的库上误杀 72% 的业务词。
	MinIDF float64

	// MaxDF 是可选的**成本**上界，不参与质量判断。
	// 一个 df=24000 的词要扫 24000×294 次，预热时偏贵。
	MaxDF int

	// SemanticMinDF 是参与语义边的最小文档频次。
	// 语义边按需计算（每词约 40ms），长尾词不值得。
	SemanticMinDF int

	// TopK 是每个词返回的邻居上限（两种边合计）。
	TopK int
	// CooccurTopK / SemanticTopK 是两种边各自的候选上限。
	CooccurTopK  int
	SemanticTopK int
	// SemanticDocs 是算语义邻居时取多少篇最相似的文档。
	SemanticDocs int

	// CacheSize 是邻居缓存的条目数。
	CacheSize int

	// Warm 决定冷启动时是否预计算全部共现邻居。
	//
	// **默认关闭**（2026-12-09 改）。早先默认开着，理由是「惰性算一个词
	// 要 40-300ms，recall 要问五六个词」。实测证明那个估算只在小库成立：
	//
	//   - 全库词表 413990 个，每个词算一次共现约 0.5 秒
	//     （140047 篇，采样 2000 篇）；
	//   - 16 个 worker 并行 → 413990 × 0.5 / 16 ≈ **57 小时**才能跑完；
	//   - 期间 16 个核被吃满，recall 从毫秒级退化到 16-72 秒，
	//     用户看到的现象是「服务卡死」。
	//
	// 而惰性路径本身现在是毫秒到亚秒级，且命中已有的邻居缓存
	// （CacheSize）。手机上更不可能跑 57 小时的预热。
	//
	// 需要预热的部署可以显式写 [wordgraph] warm = true。
	Warm bool
	// WarmWorkers 是预热的并行度。0 表示按 CPU 核数。
	WarmWorkers int
}

// IndexScope 是一条声明式的召回分层（[[index.scope]]）。
//
// 为什么需要它：索引是**全部分支的合集**，于是不同规模的内容在同一份
// 名次里竞争。知识层（main 上的 04-names.md / SKILL.md / law/）只有
// 几十篇，而同一棵树里的会话记录有十几万篇——合成一条榜单排名次时，
// 知识层永远排在几千名之后，被 limit 截断。症状不是报错，是
// 「搜自己叫什么，返回的全是聊天记录」。
//
// 早先的修法是在融合代码里写死一个 `br == "main"` 的特例。那对的道理
// （名次只在同层内可比）但错的形状：人设分支改个名字就静默失效，
// 文件夹级分层无从表达，而且它和同仓库里已有的通用分层机制没接上。
//
// 现在把它变成数据：N 个 scope，各自成榜，统一 RRF 融合。
type IndexScope struct {
	// Name 是诊断用名字，出现在日志与 status 里，必须唯一。
	Name string

	// Branch 是分支模式（project@branch 或 project 或 *），空 = 任意分支。
	Branch string

	// Dir 是路径前缀（如 "skills/law/"），空 = 任意路径。
	//
	// 前缀匹配而不是通配：目录是树，前缀就是子树，语义唯一；
	// 而 `*` 在路径上会引出「** 匹配几层」这种没有唯一答案的问题。
	Dir string

	// Weight 是这一路对融合分的贡献倍率，缺省 1。
	//
	// 它不是给某层编的魔法系数——分层靠拆榜（各自名次从 1 起），
	// 权重只表达「这一路整体多重要」。写 0 等于临时关掉这一路。
	Weight float64

	// weightSet 区分「没写」（默认 1）与「写了 0」（静音这一路）：
	// 零值在这里是有意义的数据，不能当「没写」。
	weightSet bool
}

// DefaultScopeName 是未声明任何 [[index.scope]] 时那条「全量」范围的名字。
const DefaultScopeName = "all"

// BuiltinScopes 返回未声明 [[index.scope]] 时的分层：**一条，不分层**。
//
// 这里曾经是两条：{knowledge, branch="main"} + {all}，理由是「旧代码里
// `br == "main"` 是硬编码的正确行为，升级不能静默变差」。
//
// 那是把一处写死的分支名从代码搬进了默认值，问题一点没少：
//
//   - 一个分支叫 main.record 的库（weft 就是这样），knowledge 那层
//     永远匹配不到任何东西——不是报错，是那层静默失效；
//   - 一个分支叫 trunk 的库，同理；
//   - 而「为什么我的结果里全是聊天记录」这个问题的答案，藏在一个
//     只有读过源码才知道的默认值里。
//
// 分层是一个需要按自己的库来定的东西：哪个分支算知识、哪段路径算
// 正文，只有库的主人知道。所以没有默认——想要分层就在配置里写
// [[index.scope]]，写得出来就读得懂；不写就是一条榜，排名次按相关度。
func BuiltinScopes() []IndexScope {
	return []IndexScope{{Name: DefaultScopeName, Weight: 1}}
}

type IndexConfig struct {
	Enabled bool
	// enabledSet 记录 [index] 节里是否显式写了 enabled。
	//
	// 默认是**开**（见 Default）；写 enabled = false 才关。
	// 保留这个标志是为了让「没写」与「写了 true」在诊断上可区分——
	// 两者的行为相同，但 status 该说清「这是默认值」还是「你要求的」。
	enabledSet bool

	// Include / Exclude 按分支控制「建不建索引」。
	//
	// 动机是实测出来的：本机 ~60,800 个块里，zero@main.chat（29,182）
	// + weft@main.record（20,121）+ zero@inbox（4,578）三条就占了 89%，
	// 而它们几乎不需要 BM25 / 向量检索——索引体积、常驻内存、启动时间
	// 基本都由这几条原始归档流决定。
	//
	// 注意「不建索引」不等于「看不见」：被排除的分支照样能 read / ls /
	// log / grep（它们读的是仓库本身）。但它**不能**被 recall 的倒排/向量
	// 命中，所以显式 --scope 指名它时必须报错，绝不能回「没有命中」——
	// 那会让调用方以为「聊天记录里没提过这件事」。
	//
	// 两者互斥：同时配 include 与 exclude 时「哪些算在内」没有唯一答案，
	// 而不猜是这个项目的规矩。要么白名单，要么黑名单。
	Include []string
	Exclude []string

	// Scopes 是召回分层（[[index.scope]]）。空表示用 BuiltinScopes()。
	//
	// 每一条都是一个独立榜单：查询时各自取自己的 top-N，名次从 1 起，
	// 再统一按 RRF 融合。所以「知识层不被会话记录淹没」只是
	// 「main 那条 scope 存在」的自然结果，不再是融合代码里的特例。
	Scopes []IndexScope

	// WordGraph 是「词关联图」的阈值。Enabled 为假时完全不建图，
	// recall 的行为与引入本功能之前完全一致。
	//
	// 为什么不给默认值：这些阈值直接决定联想质量，而「合理」取决于
	// 库的规模与内容。零值 = 关闭，与 [index] enabled 同一套规矩——
	// 不配置就不会悄悄生效。
	WordGraph WordGraphConfig

	// Async 让索引在后台构建：进程立即开始服务，status 报告进度。
	//
	// 默认**开启**（见 Default）；直接构造 server.Config 的测试保留
	// 同步语义，否则「New() 返回后立刻查询」会随机拿到半份索引。
	Async    bool
	asyncSet bool

	// Mmap 控制索引快照是否用 mmap 打开。
	//
	// 默认**开**（见 UseMmap）。两条路的内存账不同：
	//
	//	mmap     查找结构在堆（~22 MB），其余是文件页，OS 可随时丢掉
	//	ReadAt   查找结构在堆（~40 MB），大段数据按需读，不映射
	//
	// 实测 140833 篇 / 538 MB 快照：mmap 打开 49 ms、3200 次随机查词
	// 2.0 ms；ReadAt 打开 57 ms、15.6 ms（约 8 倍）。所以 mmap 仍是
	// 默认——它更快，而且内存上不吃亏。
	//
	// 这个开关存在的理由是**环境**：9p、部分网络挂载、某些容器与沙箱
	// 里 mmap 直接失败。那里 ReadAt 是唯一能跑的路。
	//
	// 真正的低内存手段是三个，都只需配置：
	//   1. [index] enabled = false —— 不建索引，recall 退回 grep，
	//      省掉快照与树结构；
	//   2. 不配 [[semantic.provider]] —— 不加载向量层（~573 MB）；
	//   3. [index] include/exclude —— 只索引需要搜的分支。
	Mmap    bool
	mmapSet bool
}

// UseMmap 报告快照是否走 mmap。未显式配置时为 true。
func (c IndexConfig) UseMmap() bool {
	if c.mmapSet {
		return c.Mmap
	}
	return true
}

// AsyncBuild 报告是否后台建索引。未显式配置时为 true。
func (c IndexConfig) AsyncBuild() bool {
	if c.asyncSet {
		return c.Async
	}
	return true
}

// Validate 检查分支过滤与召回分层配置。
func (c IndexConfig) Validate() error {
	if len(c.Include) > 0 && len(c.Exclude) > 0 {
		return fmt.Errorf("[index]: include and exclude cannot both be set " +
			"(a whitelist and a blacklist at once has no single answer; pick one)")
	}
	for _, pat := range append(append([]string{}, c.Include...), c.Exclude...) {
		if strings.TrimSpace(pat) == "" {
			return fmt.Errorf("[index]: empty branch pattern")
		}
	}
	seen := map[string]bool{}
	for _, sc := range c.Scopes {
		if strings.TrimSpace(sc.Name) == "" {
			return fmt.Errorf("[[index.scope]]: name is required " +
				"(it is what status and logs call this lane)")
		}
		if seen[sc.Name] {
			return fmt.Errorf("[[index.scope]]: duplicate name %q", sc.Name)
		}
		seen[sc.Name] = true
		if sc.Weight < 0 {
			return fmt.Errorf("[[index.scope]] %q: weight cannot be negative (got %v); "+
				"use 0 to silence a lane", sc.Name, sc.Weight)
		}
		if strings.TrimSpace(sc.Dir) != "" {
			d := filepath.ToSlash(sc.Dir)
			if strings.HasPrefix(d, "/") {
				return fmt.Errorf("[[index.scope]] %q: dir must be relative to the branch root, got %q", sc.Name, sc.Dir)
			}
			if !strings.HasSuffix(d, "/") {
				return fmt.Errorf("[[index.scope]] %q: dir %q must end with / (it is a subtree prefix, "+
					"and \"law\" would also match \"laws/\")", sc.Name, sc.Dir)
			}
		}
	}
	return nil
}

// MatchScope 报告一个地址（project@branch:path 或 project@branch/path）
// 是否落在本 scope 里。
//
// Branch 模式的匹配对象：
//
//	"main"                    分支名（字段叫 branch，这是最自然的写法）
//	"zero@main"               项目 + 分支，用于同名分支跨项目消歧
//	"*@main.chat"             所有项目的这条分支
//	"*" 或空                  任意分支
//
// 带 @ 时只比 project@branch（写了限定就得完全对得上）；
// 不带 @ 时比分支名——**不比项目名**：字段名是 branch，
// 一个值既可能是项目又可能是分支的通配匹配会引出「到底匹的是哪个」的疑问。
//
// 与 MatchBranch 放在一起、共用同一个 globMatch：两处各写一份通配实现，
// 就会有一处的 `*` 不匹配斜杠，而调用方看不出来两者判据为何不同。
func (sc IndexScope) MatchScope(project, branch, path string) bool {
	if pat := strings.TrimSpace(sc.Branch); pat != "" && pat != "*" {
		target := branch
		if strings.Contains(pat, "@") {
			target = project + "@" + branch
		}
		if !globMatch(pat, target) {
			return false
		}
	}
	if dir := strings.TrimSpace(sc.Dir); dir != "" {
		d := strings.TrimSuffix(filepath.ToSlash(dir), "/")
		return path == d || strings.HasPrefix(path, d+"/")
	}
	return true
}

// ActiveScopes 返回生效的分层：显式配了就用它，否则用内置默认。
func (c IndexConfig) ActiveScopes() []IndexScope {
	if len(c.Scopes) == 0 {
		return BuiltinScopes()
	}
	out := make([]IndexScope, len(c.Scopes))
	copy(out, c.Scopes)
	for i := range out {
		if out[i].Weight == 0 && !out[i].weightSet {
			out[i].Weight = 1
		}
	}
	return out
}

// SetWeight 显式设定权重，包括 0（静音这一路）。
//
// 存在的理由：零值是有意义的数据，所以「没写」与「写了 0」必须能区分。
// 直接用 Weight 字段赋值表达不了后者，而那是配置解析与测试都需要的能力。
func (sc *IndexScope) SetWeight(w float64) {
	sc.Weight = w
	sc.weightSet = true
}

// WeightIsSet 报告权重是不是显式写的。
func (sc IndexScope) WeightIsSet() bool { return sc.weightSet }

// MatchBranch 报告某条分支是否**参与索引**。
//
// 模式支持 * 通配（匹配任意字符，含 /）：
//
//	"BlackEggAI/zero@main.chat"   精确一条
//	"BlackEggAI/zero"              该项目所有分支
//	"*@main.chat"                  所有项目的 main.chat
//	"*"                            全部（含 include 全开 / exclude 全关）
func (c IndexConfig) MatchBranch(project, branch string) bool {
	target := project + "@" + branch
	if !c.Enabled {
		return false
	}
	if len(c.Include) > 0 {
		return matchAnyPattern(c.Include, target, project)
	}
	if len(c.Exclude) > 0 {
		return !matchAnyPattern(c.Exclude, target, project)
	}
	return true
}

func matchAnyPattern(patterns []string, target, project string) bool {
	for _, p := range patterns {
		if globMatch(p, target) || (!strings.Contains(p, "@") && globMatch(p, project)) {
			return true
		}
	}
	return false
}

// globMatch 是只认 * 的极简通配匹配。
//
// 为什么不用 path.Match：`*` 在那里不跨 `/`，而项目名本身带斜杠
// （BlackEggAI/zero），`*@main.chat` 会匹配不到任何东西——一个「看起来
// 能用、实际永远不命中」的配置项比没有这个配置项更坏。
func globMatch(pattern, s string) bool {
	if pattern == "*" {
		return true
	}
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == s
	}
	// 首段必须对齐，末段必须对齐，中间按序出现。
	if !strings.HasPrefix(s, parts[0]) {
		return false
	}
	s = s[len(parts[0]):]
	for i := 1; i < len(parts)-1; i++ {
		if parts[i] == "" {
			continue
		}
		idx := strings.Index(s, parts[i])
		if idx < 0 {
			return false
		}
		s = s[idx+len(parts[i]):]
	}
	last := parts[len(parts)-1]
	return strings.HasSuffix(s, last)
}

// Semantic 是本地语义向量检索配置。
type Semantic struct {
	Lib     string // ONNX Runtime 动态库路径（dylib/so）
	Model   string // int8 量化 ONNX 模型路径
	Vocab   string // BERT 词表路径
	Vectors string // 向量缓存落盘目录，空则在 data/vectors

	// Providers 是降级链，按优先级排列。非空时优先于上面的单后端字段。
	//
	// 为什么要链而不是单一后端：目标环境是「3060 主机跑 GPU 推理 +
	// Mac 本地兜底」。3060 会断网、会休眠、会重启；每次都让人手工改
	// 配置不现实。链上第一个不可用就降到下一个，粘性降级避免每次
	// 请求都先吃一次超时。
	//
	// 硬约束：链上所有后端必须同模型同维度。不同模型的向量不可比，
	// 混在一个索引里检索会直接失效。加载时会校验。
	Providers []SemanticProvider

	// BatchSize 是建索引时一次请求的文本条数。0 表示用默认值（32）。
	// HTTP 后端靠它吃到批处理吞吐，ONNX 后端忽略。
	BatchSize int

	// MaintainInterval 是后台追平的兜底周期（如 "60s"）。
	// 0 表示用默认值。这个周期负责「嵌入服务恢复后自动补算」——
	// 没有它，服务不可用期间写入的记忆要等到下次重启才进索引。
	MaintainInterval time.Duration
}

// SemanticProvider 是降级链上的一个向量化后端。
type SemanticProvider struct {
	// Label 是诊断用的名字（"3060"、"local"），出现在日志与 status。
	Label string
	// Kind 是 "http"、"static" 或 "onnx"。
	Kind string
	// Endpoint 是 HTTP 后端的基地址。
	Endpoint string
	// Model 是模型标识。同一条链上必须一致。
	Model string
	// Dim 是向量维度。同一条链上必须一致；0 表示由首次响应推断。
	Dim int
	// APIKey 是 Bearer token（可选）。
	APIKey string
	// Timeout 是单次请求超时。远端应设短，让断网快速降级。
	Timeout time.Duration
	// ONNX 后端专用路径（不填则继承 [semantic] 的 lib/model/vocab）。
	LibPath   string
	ModelPath string
	VocabPath string
	// ModelRev 是该模型权重的修订号（如 "sha256:abc..." 或量化版本 "q4_k"）。
	// 变更它会自动让旧缓存判过期重建，防止新旧权重混用导致空间失真。
	ModelRev string
	// Lang 是该后端专长语言（如 "zh"、"en"、"multilingual"），空表示通用。
	Lang string
	// GateThreshold 是给唤醒闸门标定的绝对阈值。各模型分数区间不同，
	// 必须随模型走（例如 bge-m3 用 0.025，bge-small 可能用 0.41）。
	GateThreshold float64
	// IndexDir 手动指定落盘子目录（不填则由 Model+ModelRev 自动推导）。
	IndexDir string
}

// Server 是监听与身份。
type Server struct {
	Data     string
	Listen   string
	Endpoint string
	// DefaultBranch 是默认分支名。空表示用内置缺省（zero）。
	//
	// 分支是「这份记忆的版本线」，不是「谁在用」——
	// 所以它是一个存储参数，而不是身份参数。
	DefaultBranch string
	// EnforceAuth 为真时，即使是回环地址也强制要求凭证。
	EnforceAuth bool
}

// ListenBlock 是一个独立的监听端口及其安全策略。
//
// 为什么要把权限放在端口上：
//
//	端口是内核级的边界，比代码里的 if 坚固得多。
//	一个端口如果不配写动词，它的路由里根本没有写代码；
//	一个端口如果挂载了某个分支，它物理上看不见其他分支。
type ListenBlock struct {
	Addr    string
	Allow   []string
	Require string
	// Mount 格式与 token 的 mount 一致，端口级兜底收窄
	Mount []MountSpec
	// WebUI 为真时，这个端口才注册管理面路由，默认关闭。
	WebUI bool
	// TLSCert 与 TLSKey 指向服务端私有证书与私钥。
	TLSCert string
	TLSKey  string
}

type MountSpec struct {
	Project string
	At      string
	Branch  string
	Cap     string
}

// Commit 控制攒批提交。
//
// 为什么不每条写入都 commit：一条记忆一个 commit 会让对象数变成五倍，
// 而且两台机器各自写就各自分叉，合并粒度从「一批」变成「一个点」。
type Commit struct {
	// Interval 是最大等待时间。0 表示不按时间触发。
	Interval time.Duration
	// Count 是最大积累条数。0 表示不按条数触发。
	Count int
}

// GC 控制打包。
//
// 不做 gc 的后果不是磁盘满，是 inode 先耗尽——而 inode 耗尽的表现
// 是「磁盘还有空间但什么都写不进去」，排查起来毫无头绪。
type GC struct {
	Interval time.Duration
}

// Sync 是后台对等同步的全局策略。
//
// 触发条件是「时间 或 数据量，看哪个先到」：
//   - 数据量：maintain 的 [commit] 判定（count 条）折叠成功后立刻踢一次
//   - 时间：  这里的 Interval 兜底（默认 2 小时），
//     同时覆盖「本地没写东西但远端有新提交」这种只读场景
//
// 为什么时间兜底不能省：只读节点（比如一台专门查询的机器）永远
// 不会触发「数据量」，没有兜底就永远拉不到别人的更新。
type Sync struct {
	// Interval 是兜底同步周期。0 表示用默认值（2h）；
	// 负数表示禁用后台同步（手动 fetch/merge/push 仍可用）。
	Interval time.Duration
	// Disabled 为真时整个后台同步循环不启动。
	Disabled bool
}

// User 是一个可以持有凭证的身份。
type User struct {
	Name   string
	Groups []string
	// Root 为真时绕过所有权限检查。对应 POSIX 的 uid 0。
	Root bool
	// Pwd 是这个用户的默认工作目录（项目名）。
	//
	// 设了它，该用户就能用相对路径读写（"2026-10-30/x.md"），
	// 服务端自动补成 "<pwd>/2026-10-30/x.md"。
	// 空表示必须写全路径——这是安全的缺省：不给默认值就不会误写别处。
	Pwd string
}

// Group 是一组用户，用于项目权限里的「属组」那三位。
type Group struct {
	Name    string
	Members []string
}

// Project 是一个裸仓库。Name 就是 <data>/repos/<name>.git 的目录名。
type Project struct {
	Name string
	// Owner 是属主用户名。空表示无主（只有 root 和其他位生效）。
	Owner string
	// Group 是属组名。空表示无组。
	Group string
	// Mode 是九字符或八进制权限位。
	Perm auth.Perm
}

// Remote 是一个项目记忆仓库的远端。
//
// 它只声明「能去哪」和「能推什么」，不含任何凭证：
// url 里内嵌密码会让它出现在 TOML、日志和错误信息里三处。
type Remote struct {
	// Project 是本地项目名，例如 blackegg/me。
	Project string
	// Name 是远端别名，例如 origin / github / blackbox。
	Name string
	// URL 是远端地址，禁止内嵌凭证。
	URL string
	// FetchOnly 为真时禁止推送（只拉）。
	FetchOnly bool
	// PushOnly 为真时禁止拉取（只推）。
	//
	// 为什么需要它（2026-11-22 配备份节点时发现）：Pull 为空会回落到
	// Push 列表，所以「只推不拉」在配置层无法表达。而备份节点必须只推——
	// 一旦从备份回头拉，备份某分支只落地了一半（blob 缺失留下的 Missing），
	// 它播种出的权威整树就是残缺的，接收端会把「批次里没有」的路径全部
	// 墓碑，等于用半个备份删掉主机上的记忆。
	PushOnly bool
	// Push 是允许推送的分支白名单；空表示不推任何分支。
	Push []string
	// Pull 是允许拉取的分支白名单；空表示不主动拉任何分支。
	// 下游节点把上游配成 remote 并声明 pull，就能实现「他多了你拉」。
	Pull []string
	// Subscribe 控制要不要向这个工作层对端订阅分支变更。
	//
	// nil 表示没写，按默认判：工作层对端、开了 auto_sync、不是 push_only
	// 或 fetch_only、且分支列表非空，就订阅。
	//
	// 为什么需要它（2026-11-26）：kickSync 只在**本机写入**时触发，
	// 反方向没有任何触发点——上游写了内容，下游要等 [[sync]].interval
	// （默认 5m）的定时器才知道。备份没坏，只是慢了最多五分钟，
	// 而这个「慢」在 status 上完全看不出来。
	//
	// 指针而不是 bool：`subscribe = false` 与「没写」必须能区分开，
	// 否则没法「默认开、显式关」。
	Subscribe *bool
	// SSHKey 是服务端 system/sshkeys 下的私钥名；不包含私钥内容。
	SSHKey string
	// HostKey 是 SSH server 的 SHA256 host-key fingerprint，必须显式 pin。
	HostKey string
	// HTTPUser 是 HTTP Basic 的用户名（GitHub 用 x-access-token）。
	HTTPUser string
	// HTTPToken 是服务端密钥库里的 token 名，不是 token 本身。
	HTTPToken string
	// TLSCA 指向私有根证书路径。
	TLSCA string
	// TLSPin 是对端证书公钥的 SHA-256 指纹（显式 pin，防冒名）。
	TLSPin string
	// AutoSync 为真时，后台同步循环会把这条远端纳入自动 fetch/merge/push。
	//
	// 缺省（false）是保守的：配了一条远端不等于授权它自动双向同步。
	// 自动同步意味着「本机的记忆会流到那里，那里也会流进本机」，
	// 这该是一次显式选择，而不是配了 url 就默认发生。
	AutoSync bool
	// OnReceive 为真时，收到外部针对该项目的推送（且 ref 确实推进了）
	// 会立即向该远端（以及其他配置了 on_receive 的远端）扇出，
	// 不需要等待下一个 periodic 轮询周期。
	OnReceive bool
}

// AccessRule 是绕过项目 mode 的一条例外授权。
//
// 它的用处是「给某个用户单独开某个项目的口子」，而不必为此改项目归属
// 或者把人塞进组里。优先级高于 mode。
//
// Branch 把授权粒度从项目细化到分支：留空或 "*" 表示整条项目的所有分支，
// 写了具体分支名就只对那条分支生效。
//
// 为什么需要它：mode 是项目级的，表达不了「看得见 main.dev、看不见
// main.chat」。而这两个分身的隔离恰恰是分支级的——不细化到分支，
// 就只能把隔离写进凭证的挂载表，于是每加一条共享分支都要重签一次凭证。
type AccessRule struct {
	User    string
	Project string
	Branch  string // 空或 "*" = 所有分支
	Perm    string // rwx 的子集
}

// Default 是要么全默认、要么全报错的那一组缺省值。
func Default() File {
	return File{
		Server: Server{Listen: "127.0.0.1:1729"},
		Commit: Commit{Interval: 30 * time.Second, Count: 50},
		GC:     GC{Interval: 24 * time.Hour},
		// 索引默认开。它曾经默认关，理由是「本实例是冷备节点，不需要
		// 检索」——那是我们自己的部署形态，不该是所有人的默认。
		//
		// 对一个刚拿到这个软件的人，「装了但搜不了」是最糟的第一印象：
		// 他能写进去、能 ls、能 read，唯独 recall 永远没有命中，
		// 而日志里那行 "index: disabled by configuration" 他看不到。
		Index: IndexConfig{
			Enabled: true,
			Async:   true,
			WordGraph: WordGraphConfig{
				// 联想层默认开：它是这个软件最容易被感知的增强功能，
				// 而代价只是启动时后台建一张表。
				Enabled: true,
				// 阈值取实测最优值，见 internal/wordgraph 的包注释。
				MinDF:         3,
				MaxDF:         30000,
				MinIDF:        2.2,
				SemanticMinDF: 50,
				TopK:          8,
				CooccurTopK:   10,
				SemanticTopK:  8,
				SemanticDocs:  40,
				CacheSize:     20000,
				Warm:          false,
			},
		},
	}
}

// Load 读并校验一份配置文件。
func Load(path string) (*File, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	f, err := ParseFile(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	f.Path = path
	return f, nil
}

// 每个分节允许的键。写错一个键名不能被静默忽略——
// 那会变成「配置里写了但没生效」，而症状是权限不对、不是报错。
var knownKeys = map[string]map[string]bool{
	"server":   {"data": true, "listen": true, "endpoint": true, "default_branch": true, "enforce_auth": true},
	"semantic": {"lib": true, "model": true, "vocab": true, "vectors": true, "batch_size": true, "maintain_interval": true},
	"semantic.provider": {
		"label": true, "kind": true, "endpoint": true, "model": true,
		"dim": true, "api_key": true, "timeout": true,
		"lib": true, "model_path": true, "vocab": true,
		"model_rev": true, "lang": true, "gate_threshold": true, "index_dir": true,
	},
	"commit":      {"interval": true, "count": true},
	"gc":          {"interval": true},
	"sync":        {"interval": true, "disabled": true},
	"search":      {"body_cache_mb": true},
	"index":       {"enabled": true, "include": true, "exclude": true, "async": true, "mmap": true},
	"index.scope": {"name": true, "branch": true, "dir": true, "weight": true},
	"wordgraph": {
		"enabled": true, "min_df": true, "max_df": true, "min_idf": true, "semantic_min_df": true,
		"top_k": true, "cooccur_top_k": true, "semantic_top_k": true,
		"semantic_docs": true, "cache_size": true, "warm": true, "warm_workers": true,
	},
	"erase":    {"public_key": true, "require_ticket": true},
	"user":     {"name": true, "groups": true, "root": true, "pwd": true},
	"group":    {"name": true, "members": true},
	"project":  {"name": true, "owner": true, "group": true, "mode": true},
	"access":   {"user": true, "project": true, "branch": true, "perm": true},
	"auth.key": {"name": true, "public_key": true, "caps": true, "root": true},
	"listen":   {"addr": true, "allow": true, "require": true, "mount": true, "webui": true, "tls_cert": true, "tls_key": true},
	"remote":   {"project": true, "name": true, "url": true, "fetch_only": true, "push_only": true, "push": true, "pull": true, "subscribe": true, "ssh_key": true, "host_key": true, "http_user": true, "http_token": true, "auto_sync": true, "on_receive": true, "tls_ca": true, "tls_pin": true},
}

// checkKeys 拒绝未知分节与未知键。
func checkKeys(doc *Document) error {
	for name, sec := range doc.Sections {
		allowed, ok := knownKeys[name]
		if !ok {
			return fmt.Errorf("unknown section [%s] (typo?)", name)
		}
		for k, v := range sec {
			if !allowed[k] {
				return fmt.Errorf("unknown key %q in [%s] (line %d)", k, name, v.Line)
			}
		}
	}
	for name, list := range doc.Arrays {
		allowed, ok := knownKeys[name]
		if !ok {
			return fmt.Errorf("unknown array table [[%s]] (typo?)", name)
		}
		for i, sec := range list {
			for k, v := range sec {
				if !allowed[k] {
					return fmt.Errorf("unknown key %q in [[%s]] #%d (line %d)", k, name, i+1, v.Line)
				}
			}
		}
	}
	return nil
}

// ParseFile 解析配置内容。
func ParseFile(raw []byte) (*File, error) {
	doc, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	if err := checkKeys(doc); err != nil {
		return nil, err
	}

	f := Default()

	if sec, ok := doc.Sections["server"]; ok {
		if v, err := str(sec, "server", "data"); err != nil {
			return nil, err
		} else if v != "" {
			// "~/..." is the natural thing to write in a config file, and the
			// example config uses it. Expanding only the -data flag meant a
			// config-supplied path created a literal directory named "~" in the
			// current working directory - data written somewhere nobody looks,
			// and a stray directory in the repo.
			f.Server.Data = ExpandHome(v)
		}
		if v, err := str(sec, "server", "listen"); err != nil {
			return nil, err
		} else if v != "" {
			f.Server.Listen = v
		}
		if v, err := str(sec, "server", "endpoint"); err != nil {
			return nil, err
		} else if v != "" {
			f.Server.Endpoint = v
		}
		if v, err := str(sec, "server", "default_branch"); err != nil {
			return nil, err
		} else if v != "" {
			f.Server.DefaultBranch = v
		}
		if v, err := boolean(sec, "server", "enforce_auth"); err != nil {
			return nil, err
		} else {
			f.Server.EnforceAuth = v
		}
	}

	if sec, ok := doc.Sections["semantic"]; ok {
		if v, err := str(sec, "semantic", "lib"); err != nil {
			return nil, err
		} else {
			f.Semantic.Lib = v
		}
		if v, err := str(sec, "semantic", "model"); err != nil {
			return nil, err
		} else {
			f.Semantic.Model = v
		}
		if v, err := str(sec, "semantic", "vocab"); err != nil {
			return nil, err
		} else {
			f.Semantic.Vocab = v
		}
		if v, err := str(sec, "semantic", "vectors"); err != nil {
			return nil, err
		} else {
			f.Semantic.Vectors = v
		}
		if v, err := intAt(sec, "semantic", "batch_size"); err != nil {
			return nil, err
		} else if v != 0 {
			f.Semantic.BatchSize = v
		}
		if v, err := dur(sec, "semantic", "maintain_interval"); err != nil {
			return nil, err
		} else {
			f.Semantic.MaintainInterval = v
		}
	}

	// [[semantic.provider]] 降级链。
	// 注意：自研 TOML 解析器用 Arrays 存数组段，键名就是段名，
	// 所以 [[semantic.provider]] 以 "semantic.provider" 为键。
	for _, sec := range doc.Arrays["semantic.provider"] {
		var p SemanticProvider
		var err error
		const ctx = "[[semantic.provider]]"
		if p.Label, err = str(sec, ctx, "label"); err != nil {
			return nil, err
		}
		if p.Kind, err = str(sec, ctx, "kind"); err != nil {
			return nil, err
		}
		if p.Endpoint, err = str(sec, ctx, "endpoint"); err != nil {
			return nil, err
		}
		if p.Model, err = str(sec, ctx, "model"); err != nil {
			return nil, err
		}
		if v, err := integer(sec, ctx, "dim"); err != nil {
			return nil, err
		} else {
			p.Dim = int(v)
		}
		if p.APIKey, err = str(sec, ctx, "api_key"); err != nil {
			return nil, err
		}
		if v, err := dur(sec, ctx, "timeout"); err != nil {
			return nil, err
		} else {
			p.Timeout = v
		}
		if p.LibPath, err = str(sec, ctx, "lib"); err != nil {
			return nil, err
		}
		if p.ModelPath, err = str(sec, ctx, "model_path"); err != nil {
			return nil, err
		}
		if p.VocabPath, err = str(sec, ctx, "vocab"); err != nil {
			return nil, err
		}
		if p.ModelRev, err = str(sec, ctx, "model_rev"); err != nil {
			return nil, err
		}
		if p.Lang, err = str(sec, ctx, "lang"); err != nil {
			return nil, err
		}
		if p.IndexDir, err = str(sec, ctx, "index_dir"); err != nil {
			return nil, err
		}
		if v, err := number(sec, ctx, "gate_threshold"); err != nil {
			return nil, err
		} else {
			p.GateThreshold = v
		}
		if p.Kind == "" {
			p.Kind = "http"
		}
		if p.Kind != "http" && p.Kind != "static" && p.Kind != "onnx" {
			return nil, fmt.Errorf("[[semantic.provider]] kind: want http, static, or onnx, got %q", p.Kind)
		}
		if p.Kind == "static" && p.ModelPath == "" {
			return nil, fmt.Errorf("[[semantic.provider]] %q: kind=\"static\" requires model_path", p.Label)
		}
		if p.Kind == "http" && p.Endpoint == "" {
			return nil, fmt.Errorf("[[semantic.provider]] %q: http provider requires endpoint", p.Label)
		}
		f.Semantic.Providers = append(f.Semantic.Providers, p)
	}

	if sec, ok := doc.Sections["commit"]; ok {
		if v, err := dur(sec, "commit", "interval"); err != nil {
			return nil, err
		} else if hasKey(sec, "interval") {
			f.Commit.Interval = v
		}
		if v, err := intAt(sec, "commit", "count"); err != nil {
			return nil, err
		} else if hasKey(sec, "count") {
			f.Commit.Count = v
		}
	}

	for _, sec := range doc.Arrays["remote"] {
		var rm Remote
		var err error
		if rm.Project, err = str(sec, "[[remote]]", "project"); err != nil {
			return nil, err
		}
		if rm.Name, err = str(sec, "[[remote]]", "name"); err != nil {
			return nil, err
		}
		if rm.URL, err = str(sec, "[[remote]]", "url"); err != nil {
			return nil, err
		}
		if rm.PushOnly, err = boolean(sec, "[[remote]]", "push_only"); err != nil {
			return nil, err
		}
		if rm.FetchOnly, err = boolean(sec, "[[remote]]", "fetch_only"); err != nil {
			return nil, err
		}
		if rm.Push, err = list(sec, "[[remote]]", "push"); err != nil {
			return nil, err
		}
		if rm.Pull, err = list(sec, "[[remote]]", "pull"); err != nil {
			return nil, err
		}
		// subscribe 是三态：没写 = 按默认判，写了就听写下的。
		if _, present := sec["subscribe"]; present {
			v, berr := boolean(sec, "[[remote]]", "subscribe")
			if berr != nil {
				return nil, berr
			}
			rm.Subscribe = &v
		}
		if rm.SSHKey, err = str(sec, "[[remote]]", "ssh_key"); err != nil {
			return nil, err
		}
		if rm.HostKey, err = str(sec, "[[remote]]", "host_key"); err != nil {
			return nil, err
		}
		if rm.SSHKey != "" {
			if err := ValidateSSHKeyName(rm.SSHKey); err != nil {
				return nil, fmt.Errorf("[[remote]] ssh_key: %w", err)
			}
		}
		if rm.HostKey != "" && !strings.HasPrefix(rm.HostKey, "SHA256:") {
			return nil, fmt.Errorf("[[remote]] host_key must be a SHA256:... fingerprint")
		}
		if rm.HTTPUser, err = str(sec, "[[remote]]", "http_user"); err != nil {
			return nil, err
		}
		if rm.HTTPToken, err = str(sec, "[[remote]]", "http_token"); err != nil {
			return nil, err
		}
		if rm.AutoSync, err = boolean(sec, "[[remote]]", "auto_sync"); err != nil {
			return nil, err
		}
		if rm.OnReceive, err = boolean(sec, "[[remote]]", "on_receive"); err != nil {
			return nil, err
		}
		if rm.OnReceive && !rm.AutoSync {
			return nil, fmt.Errorf("[[remote]] on_receive requires auto_sync = true")
		}
		// pull 只在后台同步循环里执行。没开 auto_sync 就等于写了一条
		// 永远不会被执行的配置——看起来配了，实际一次都不会拉。
		// 静默不生效比报错更贵：人会以为下游在跟着上游。
		if len(rm.Pull) > 0 && !rm.AutoSync {
			return nil, fmt.Errorf("[[remote]] %q pull requires auto_sync = true (pull only runs in the background sync loop)", rm.Name)
		}
		// 传统 Git 远端的拉取由 fetch 完成，工作层 pull 对它们没有意义。
		// 写了必须当场报错，否则它会安静地被忽略。
		if len(rm.Pull) > 0 && strings.HasSuffix(strings.ToLower(strings.TrimRight(rm.URL, "/")), ".git") {
			return nil, fmt.Errorf("[[remote]] %q pull is only for work-layer peers (URL without .git suffix); a Git remote already pulls via fetch", rm.Name)
		}
		// push_only 与 pull 互斥：前者说「绝不从这个对端拉」，
		// 后者说「要从这个对端拉这些分支」。
		if rm.PushOnly && len(rm.Pull) > 0 {
			return nil, fmt.Errorf("[[remote]] %q push_only = true conflicts with pull = [...]; drop one (push_only is for backup targets that must never write back)", rm.Name)
		}
		// push_only 与 fetch_only 一起写等于两边都不做，这条远端没有任何作用。
		if rm.PushOnly && rm.FetchOnly {
			return nil, fmt.Errorf("[[remote]] %q push_only = true conflicts with fetch_only = true; the remote would neither push nor pull", rm.Name)
		}
		// 订阅的用途只有一个：知道对端有新内容，好去拉。
		// 对「永不从它拉」或「不跑后台同步」的远端开订阅，只会多一条
		// 永远建不起来的连接，而配置看起来是生效的。
		if rm.Subscribe != nil && *rm.Subscribe {
			if !rm.AutoSync {
				return nil, fmt.Errorf("[[remote]] %q subscribe = true requires auto_sync = true (a subscription only exists to trigger the background sync pass)", rm.Name)
			}
			if rm.PushOnly {
				return nil, fmt.Errorf("[[remote]] %q subscribe = true conflicts with push_only = true (we never pull from it, so its changes are none of our business)", rm.Name)
			}
			if rm.FetchOnly {
				return nil, fmt.Errorf("[[remote]] %q subscribe = true conflicts with fetch_only = true", rm.Name)
			}
			if len(rm.Pull) == 0 && len(rm.Push) == 0 {
				return nil, fmt.Errorf("[[remote]] %q subscribe = true needs a non-empty pull or push list to know what to watch", rm.Name)
			}
			if strings.HasSuffix(strings.ToLower(strings.TrimRight(rm.URL, "/")), ".git") {
				return nil, fmt.Errorf("[[remote]] %q subscribe is only for work-layer peers (URL without .git suffix); a Git remote has no MCP endpoint to subscribe to", rm.Name)
			}
		}
		if rm.HTTPToken != "" {
			if err := ValidateSSHKeyName(rm.HTTPToken); err != nil {
				return nil, fmt.Errorf("[[remote]] http_token: %w", err)
			}
		}
		// 凭证名与传输方式必须对得上：ssh_key 配 https、http_token 配 ssh://
		// 都是「配了却没生效」的典型来源，只有启动期报错才治得住。
		if rm.SSHKey != "" && (strings.HasPrefix(rm.URL, "http://") || strings.HasPrefix(rm.URL, "https://")) {
			return nil, fmt.Errorf("[[remote]] %s/%s: ssh_key cannot be used with an HTTP remote; use http_token", rm.Project, rm.Name)
		}
		if rm.HTTPToken != "" && !strings.HasPrefix(rm.URL, "http://") && !strings.HasPrefix(rm.URL, "https://") {
			return nil, fmt.Errorf("[[remote]] %s/%s: http_token only applies to http(s) remotes", rm.Project, rm.Name)
		}
		if rm.Project == "" || rm.Name == "" || rm.URL == "" {
			return nil, fmt.Errorf("[[remote]] requires project, name and url")
		}
		if err := validateRemoteURL(rm.URL); err != nil {
			return nil, fmt.Errorf("[[remote]] %s/%s: %w", rm.Project, rm.Name, err)
		}
		f.Remotes = append(f.Remotes, rm)
	}

	if sec, ok := doc.Sections["search"]; ok {
		// 只在这一项真的写了时才置「已设置」：光有 [search] 段不算数。
		// 早先无条件置真，于是 [search] 里没写 body_cache_mb 时预算被读成
		// 0（=禁用），正文缓存静默关掉，每次 grep 重新解压全库。
		if v, set, err := integerIfSet(sec, "[search]", "body_cache_mb"); err != nil {
			return nil, err
		} else if set {
			f.Search.BodyCacheMB = int(v)
			f.Search.bodyCacheSet = true
		}
	}
	if sec, ok := doc.Sections["index"]; ok {
		// 只在真写了这一项时才置「已设置」：光有 [index] 段不算数，
		// 否则「写了 [index] 但没写 enabled」会覆盖掉默认的开。
		if v, set, err := booleanIfSet(sec, "[index]", "enabled"); err != nil {
			return nil, err
		} else if set {
			f.Index.Enabled = v
			f.Index.enabledSet = true
		}
		if f.Index.Include, err = list(sec, "[index]", "include"); err != nil {
			return nil, err
		}
		if f.Index.Exclude, err = list(sec, "[index]", "exclude"); err != nil {
			return nil, err
		}
		// async 的默认是「开」，所以这里必须区分「没写」与「写了 false」：
		// 无条件置 asyncSet = true 会让默认值永远不生效，[index] 段里
		// 只写 enabled = true 的实例都会退回同步建索引。
		if v, set, err := booleanIfSet(sec, "[index]", "async"); err != nil {
			return nil, err
		} else if set {
			f.Index.Async = v
			f.Index.asyncSet = true
		}
		if v, set, verr := booleanIfSet(sec, "[index]", "mmap"); verr != nil {
			return nil, verr
		} else if set {
			f.Index.Mmap = v
			f.Index.mmapSet = true
		}
		if err := f.Index.Validate(); err != nil {
			return nil, err
		}
	}
	// [[index.scope]] 是数组段，必须写在 [index] 的 if 之外：
	// 只有 scope 没有其它 [index] 键是完全合法的配置。
	for _, sec := range doc.Arrays["index.scope"] {
		const ctx = "[[index.scope]]"
		var sc IndexScope
		var err error
		if sc.Name, err = str(sec, ctx, "name"); err != nil {
			return nil, err
		}
		if sc.Branch, err = str(sec, ctx, "branch"); err != nil {
			return nil, err
		}
		if sc.Dir, err = str(sec, ctx, "dir"); err != nil {
			return nil, err
		}
		if v, set, verr := numberIfSet(sec, ctx, "weight"); verr != nil {
			return nil, verr
		} else if set {
			sc.Weight = v
			sc.weightSet = true
		}
		f.Index.Scopes = append(f.Index.Scopes, sc)
	}
	// 数组段在 [index] 节不存在时也要校验，所以单独跑一次。
	if len(f.Index.Scopes) > 0 {
		if err := f.Index.Validate(); err != nil {
			return nil, err
		}
	}
	// [wordgraph] 从**默认值**出发，只覆盖真的写出来的键。
	//
	// 此前这里是「每个键都读一遍，没写就当零值」，于是只写
	//
	//     [wordgraph]
	//     enabled = true
	//
	// 会把 semantic_min_df 等十几项全部清成 0，然后在装配时报
	// "SemanticMinDF must be >= MinDF"——日志里一行，界面上显示
	// 「未启用」，用户完全不知道自己做错了什么。实测这连我们
	// 自己生成的那份起始配置都能打倒。
	//
	// 为什么不用「v != 0 才赋值」那个老套路：max_df = 0 是合法取值
	// （表示不设上界），零值在这里是有意义的数据，不能当「没写」。
	if sec, ok := doc.Sections["wordgraph"]; ok {
		wg := &f.Index.WordGraph
		if hasKey(sec, "enabled") {
			if wg.Enabled, err = boolean(sec, "[wordgraph]", "enabled"); err != nil {
				return nil, err
			}
		}
		if hasKey(sec, "min_df") {
			if wg.MinDF, err = intAt(sec, "[wordgraph]", "min_df"); err != nil {
				return nil, err
			}
		}
		if hasKey(sec, "max_df") {
			if wg.MaxDF, err = intAt(sec, "[wordgraph]", "max_df"); err != nil {
				return nil, err
			}
		}
		if hasKey(sec, "min_idf") {
			if wg.MinIDF, err = floatAt(sec, "[wordgraph]", "min_idf"); err != nil {
				return nil, err
			}
		}
		if hasKey(sec, "semantic_min_df") {
			if wg.SemanticMinDF, err = intAt(sec, "[wordgraph]", "semantic_min_df"); err != nil {
				return nil, err
			}
		}
		if hasKey(sec, "top_k") {
			if wg.TopK, err = intAt(sec, "[wordgraph]", "top_k"); err != nil {
				return nil, err
			}
		}
		if hasKey(sec, "cooccur_top_k") {
			if wg.CooccurTopK, err = intAt(sec, "[wordgraph]", "cooccur_top_k"); err != nil {
				return nil, err
			}
		}
		if hasKey(sec, "semantic_top_k") {
			if wg.SemanticTopK, err = intAt(sec, "[wordgraph]", "semantic_top_k"); err != nil {
				return nil, err
			}
		}
		if hasKey(sec, "semantic_docs") {
			if wg.SemanticDocs, err = intAt(sec, "[wordgraph]", "semantic_docs"); err != nil {
				return nil, err
			}
		}
		if hasKey(sec, "cache_size") {
			if wg.CacheSize, err = intAt(sec, "[wordgraph]", "cache_size"); err != nil {
				return nil, err
			}
		}
		if hasKey(sec, "warm") {
			if wg.Warm, err = boolean(sec, "[wordgraph]", "warm"); err != nil {
				return nil, err
			}
		}
		if hasKey(sec, "warm_workers") {
			if wg.WarmWorkers, err = intAt(sec, "[wordgraph]", "warm_workers"); err != nil {
				return nil, err
			}
		}
	}
	if sec, ok := doc.Sections["erase"]; ok {
		if f.Erase.PublicKey, err = str(sec, "[erase]", "public_key"); err != nil {
			return nil, err
		}
		if v, err := boolean(sec, "[erase]", "require_ticket"); err != nil {
			return nil, err
		} else {
			f.Erase.RequireTicket = v
		}
	}
	if sec, ok := doc.Sections["sync"]; ok {
		if v, err := dur(sec, "sync", "interval"); err != nil {
			return nil, err
		} else {
			f.Sync.Interval = v
		}
		if v, err := boolean(sec, "sync", "disabled"); err != nil {
			return nil, err
		} else {
			f.Sync.Disabled = v
		}
	}

	if sec, ok := doc.Sections["gc"]; ok {
		if v, err := dur(sec, "gc", "interval"); err != nil {
			return nil, err
		} else if hasKey(sec, "interval") {
			f.GC.Interval = v
		}
	}

	for _, sec := range doc.Arrays["user"] {
		u := User{}
		if u.Name, err = str(sec, "[[user]]", "name"); err != nil {
			return nil, err
		}
		if u.Groups, err = list(sec, "[[user]]", "groups"); err != nil {
			return nil, err
		}
		if u.Root, err = boolean(sec, "[[user]]", "root"); err != nil {
			return nil, err
		}
		if u.Pwd, err = str(sec, "[[user]]", "pwd"); err != nil {
			return nil, err
		}
		f.Users = append(f.Users, u)
	}

	for _, sec := range doc.Arrays["group"] {
		g := Group{}
		if g.Name, err = str(sec, "[[group]]", "name"); err != nil {
			return nil, err
		}
		if g.Members, err = list(sec, "[[group]]", "members"); err != nil {
			return nil, err
		}
		f.Groups = append(f.Groups, g)
	}

	for i, sec := range doc.Arrays["project"] {
		p := Project{}
		if p.Name, err = str(sec, "[[project]]", "name"); err != nil {
			return nil, err
		}
		if p.Owner, err = str(sec, "[[project]]", "owner"); err != nil {
			return nil, err
		}
		if p.Group, err = str(sec, "[[project]]", "group"); err != nil {
			return nil, err
		}
		mode, err := str(sec, "[[project]]", "mode")
		if err != nil {
			return nil, err
		}
		if mode == "" {
			// 缺省 0755：主可读写执行、同组可读可执行、其他可读。
			// 这是「默认别人能看但不能改」，比默认 0777 安全，
			// 比默认 0700 少一次「为什么别人读不到」的排查。
			mode = "0755"
		}
		p.Perm, err = auth.ParsePerm(mode)
		if err != nil {
			return nil, fmt.Errorf("[[project]] #%d mode: %w", i+1, err)
		}
		f.Projects = append(f.Projects, p)
	}

	for _, sec := range doc.Arrays["listen"] {
		var lb ListenBlock
		if v, err := str(sec, "[[listen]]", "addr"); err != nil {
			return nil, err
		} else {
			lb.Addr = v
		}
		if v, err := str(sec, "[[listen]]", "require"); err != nil {
			return nil, err
		} else {
			lb.Require = v
		}
		if v, err := list(sec, "[[listen]]", "allow"); err != nil {
			return nil, err
		} else {
			lb.Allow = v
		}
		if v, err := list(sec, "[[listen]]", "mount"); err != nil {
			return nil, err
		} else {
			for _, item := range v {
				lb.Mount = append(lb.Mount, parseMountSpec(item))
			}
		}
		if v, err := boolean(sec, "[[listen]]", "webui"); err != nil {
			return nil, err
		} else {
			lb.WebUI = v
		}
		// 没配 addr 的块直接忽略：宁可少开一个端口，也不要开在意外的地方
		if lb.Addr == "" {
			continue
		}
		f.Listens = append(f.Listens, lb)
	}

	for _, sec := range doc.Arrays["access"] {
		a := AccessRule{}
		if a.User, err = str(sec, "[[access]]", "user"); err != nil {
			return nil, err
		}
		if a.Project, err = str(sec, "[[access]]", "project"); err != nil {
			return nil, err
		}
		if a.Branch, err = str(sec, "[[access]]", "branch"); err != nil {
			return nil, err
		}
		if a.Perm, err = str(sec, "[[access]]", "perm"); err != nil {
			return nil, err
		}
		f.Access = append(f.Access, a)
	}

	if err := f.Validate(); err != nil {
		return nil, err
	}
	return &f, nil
}

// Validate 校验内部一致性。
//
// 全部在启动前做完：配置错误在运行中才暴露出来时，表现往往是
// 「某个身份忽然什么都没有权限」，而不是一条清晰的错误。
func (f *File) Validate() error {
	if f.Commit.Count < 0 {
		return fmt.Errorf("[commit] count must not be negative")
	}
	if f.Semantic.BatchSize < 0 {
		return fmt.Errorf("[semantic] batch_size must not be negative")
	}
	if len(f.Users) == 0 {
		return fmt.Errorf("at least one [[user]] is required (otherwise nobody can hold a credential)")
	}

	userNames := map[string]bool{}
	for i, u := range f.Users {
		if err := auth.ValidateName(u.Name); err != nil {
			return fmt.Errorf("[[user]] #%d name: %w", i+1, err)
		}
		if userNames[u.Name] {
			return fmt.Errorf("duplicate user %q", u.Name)
		}
		userNames[u.Name] = true
	}

	groupNames := map[string]bool{}
	for i, g := range f.Groups {
		if err := auth.ValidateName(g.Name); err != nil {
			return fmt.Errorf("[[group]] #%d name: %w", i+1, err)
		}
		if groupNames[g.Name] {
			return fmt.Errorf("duplicate group %q", g.Name)
		}
		groupNames[g.Name] = true
	}

	// 用户声明的组必须存在。静默忽略一个拼错的组名，结果是
	// 这个用户对某个项目忽然失去权限，而且没有任何提示。
	for _, u := range f.Users {
		for _, g := range u.Groups {
			if !groupNames[g] {
				return fmt.Errorf("user %q references undeclared group %q", u.Name, g)
			}
		}
	}
	for _, g := range f.Groups {
		for _, m := range g.Members {
			if !userNames[m] {
				return fmt.Errorf("group %q member %q is not a declared user", g.Name, m)
			}
		}
	}

	projNames := map[string]bool{}
	for i, p := range f.Projects {
		if err := auth.ValidateRepoName(p.Name); err != nil {
			return fmt.Errorf("[[project]] #%d name: %w", i+1, err)
		}
		if projNames[p.Name] {
			return fmt.Errorf("duplicate project %q", p.Name)
		}
		projNames[p.Name] = true

		if p.Owner != "" && !userNames[p.Owner] {
			return fmt.Errorf("project %q owner %q is not a declared user", p.Name, p.Owner)
		}
		if p.Group != "" && !groupNames[p.Group] {
			return fmt.Errorf("project %q group %q is not a declared group", p.Name, p.Group)
		}
	}

	// 用户的 pwd 必须是已声明的项目，否则相对路径会指向一个不存在的仓库，
	// 而症状是「明明写对了却 not found」。
	for _, u := range f.Users {
		if u.Pwd != "" && !projNames[u.Pwd] {
			return fmt.Errorf("user %q pwd %q is not a declared project", u.Name, u.Pwd)
		}
	}

	for i, a := range f.Access {
		if !userNames[a.User] {
			return fmt.Errorf("[[access]] #%d user %q is not a declared user", i+1, a.User)
		}
		if !projNames[a.Project] {
			return fmt.Errorf("[[access]] #%d project %q is not a declared project", i+1, a.Project)
		}
		if a.Perm == "" {
			return fmt.Errorf("[[access]] #%d is missing perm", i+1)
		}
		// 分支名写错不会报错、只会静默不生效——那是最难查的一类故障。
		// 通配 "*" 是合法值，代表「整条项目的所有分支」。
		if b := strings.TrimSpace(a.Branch); b != "" && b != "*" {
			if err := auth.ValidateBranchName(b); err != nil {
				return fmt.Errorf("[[access]] #%d branch: %w", i+1, err)
			}
		}
		for _, c := range a.Perm {
			if !strings.ContainsRune("rwx", c) {
				return fmt.Errorf("[[access]] #%d perm %q may only contain rwx", i+1, a.Perm)
			}
		}
	}

	// 端口级挂载项同样要校验。
	//
	// 这一层以前完全不查：写错的项目名、写错的 cap 字母、写错的
	// 虚拟路径都会静默变成一个「永远不匹配」的挂载项，而症状是
	// 「这个端口什么都看不到」——一个需要读完 portpolicy.go 才能
	// 解释的现象。端口策略是安全边界，它的配置就该在启动时校验。
	seenAddr := map[string]bool{}
	for i, lb := range f.Listens {
		if lb.Addr == "" {
			continue
		}
		if seenAddr[lb.Addr] {
			return fmt.Errorf("duplicate [[listen]] addr %q", lb.Addr)
		}
		seenAddr[lb.Addr] = true
		// An empty allow list must be rejected, not guessed.
		//
		// The two consumers disagreed: the verb layer treated an empty list as
		// "everything allowed" while the git layer treated it as "nothing
		// allowed". A config that forgot `allow` therefore produced a port with
		// every memory verb enabled - the opposite of what someone writing a
		// restricted listener intends. There is no safe default here, so demand
		// the list explicitly.
		if len(lb.Allow) == 0 {
			return fmt.Errorf("[[listen]] %q needs an allow list; write allow = [\"*\"] to enable everything", lb.Addr)
		}
		for j, m := range lb.Mount {
			if err := auth.ValidateRepoName(m.Project); err != nil {
				return fmt.Errorf("[[listen]] #%d mount #%d project name: %w", i+1, j+1, err)
			}
			if strings.ContainsRune(m.At, 0) || strings.ContainsAny(m.At, `\\:*?\"<>|`) {
				return fmt.Errorf("[[listen]] #%d mount #%d has an invalid virtual path: %q", i+1, j+1, m.At)
			}
			trimmedAt := strings.Trim(m.At, "/") // root "/" is valid
			if trimmedAt != "" {
				for _, seg := range strings.Split(trimmedAt, "/") {
					if seg == "" || seg == "." || seg == ".." {
						return fmt.Errorf("[[listen]] #%d mount #%d virtual path may not contain empty, . or .. segments: %q", i+1, j+1, m.At)
					}
				}
			}
			for _, c := range m.Cap {
				if !strings.ContainsRune("rwx", c) {
					return fmt.Errorf("[[listen]] #%d mount #%d cap %q may only contain rwx", i+1, j+1, m.Cap)
				}
			}
			if m.Branch != "" && m.Branch != "*" {
				if err := auth.ValidateBranchName(m.Branch); err != nil {
					return fmt.Errorf("[[listen]] #%d mount #%d branch name: %w", i+1, j+1, err)
				}
			}
		}
	}

	return nil
}

// Lookup 是 Validate 之后建好的索引，供运行时使用。
type Lookup struct {
	users    map[string]User
	groups   map[string]Group
	projects map[string]Project
	access   []AccessRule // 按声明顺序；精确分支优先于通配
}

// Build 建立运行时索引。
func (f *File) Build() *Lookup {
	l := &Lookup{
		users:    map[string]User{},
		groups:   map[string]Group{},
		projects: map[string]Project{},
		access:   []AccessRule{},
	}
	for _, u := range f.Users {
		l.users[u.Name] = u
	}
	for _, g := range f.Groups {
		l.groups[g.Name] = g
	}
	for _, p := range f.Projects {
		l.projects[p.Name] = p
	}
	for _, a := range f.Access {
		l.access = append(l.access, a)
	}
	return l
}

// User 按名字取用户。
func (l *Lookup) User(name string) (User, bool) {
	u, ok := l.users[name]
	return u, ok
}

// Users 返回全部用户，按名字排序。
func (l *Lookup) Users() []User {
	out := make([]User, 0, len(l.users))
	for _, u := range l.users {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Project 按名字取项目。
func (l *Lookup) Project(name string) (Project, bool) {
	p, ok := l.projects[name]
	return p, ok
}

// Projects 返回全部项目，按名字排序。
func (l *Lookup) Projects() []Project {
	out := make([]Project, 0, len(l.projects))
	for _, p := range l.projects {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// GroupsOf 返回某个用户所属的全部组名。
//
// 两个来源取并集：user.groups 里写的，以及 group.members 里写的。
// 只认一处会让「我明明把他加进组了」变成一次无效排查。
func (l *Lookup) GroupsOf(user string) []string {
	seen := map[string]bool{}
	var out []string
	if u, ok := l.users[user]; ok {
		for _, g := range u.Groups {
			if !seen[g] {
				seen[g] = true
				out = append(out, g)
			}
		}
	}
	for name, g := range l.groups {
		for _, m := range g.Members {
			if m == user && !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	sort.Strings(out)
	return out
}

// AccessFor 返回某用户对某项目**某分支**的显式授权（可能为空）。
//
// 匹配优先级：精确分支 > 通配（空或 "*"）。
//
// 为什么要定优先级而不是「最后一条生效」：通配规则是用来「整片开门」的，
// 精确规则是用来「单个房间关门」的。如果按声明顺序胜出，一条写在后面的
// 通配会把前面所有精确限制吃掉——那正是权限系统最不该有的隐械行为。
// 反过来，精确规则永远能覆盖通配，意味着「先给一片、再挖个洞」这个最
// 常见的授权写法不会被顺序意外打破。
func (l *Lookup) AccessFor(user, project, branch string) (string, bool) {
	branch = strings.TrimSpace(branch)
	wildcard, hasWildcard := "", false
	for _, a := range l.access {
		if a.User != user || a.Project != project {
			continue
		}
		ab := strings.TrimSpace(a.Branch)
		if ab == "" || ab == "*" {
			if !hasWildcard {
				wildcard, hasWildcard = a.Perm, true
			}
			continue
		}
		if branch != "" && ab == branch {
			return a.Perm, true
		}
	}
	if hasWildcard {
		return wildcard, true
	}
	return "", false
}

// ---------- 取值辅助：类型不对时报错而不是返回零值 ----------

func str(sec map[string]Value, section, key string) (string, error) {
	v, ok := sec[key]
	if !ok {
		return "", nil
	}
	if v.Kind != KindString {
		return "", fmt.Errorf("%s in %s must be a string (line %d)", section, key, v.Line)
	}
	return v.Str, nil
}

func list(sec map[string]Value, section, key string) ([]string, error) {
	v, ok := sec[key]
	if !ok {
		return nil, nil
	}
	if v.Kind != KindList {
		return nil, fmt.Errorf("%s in %s must be an array of strings (line %d)", section, key, v.Line)
	}
	return v.List, nil
}

// intAt 读一个整数并窄化成 int。
//
// 单独一个函数而不是让调用方写 int(x)：类型转换散落在十几处调用点时，
// 任何一处漏写都会静默截断（int64 → int 在 32 位平台会溢出）。
func intAt(sec map[string]Value, section, key string) (int, error) {
	v, err := integer(sec, section, key)
	if err != nil {
		return 0, err
	}
	if int64(int(v)) != v {
		return 0, fmt.Errorf("%s: %s exceeds int range", section, key)
	}
	return int(v), nil
}

// floatAt 读一个浮点数。
func floatAt(sec map[string]Value, section, key string) (float64, error) {
	v, ok := sec[key]
	if !ok {
		return 0, nil
	}
	if v.Kind != KindFloat && v.Kind != KindInt {
		return 0, fmt.Errorf("%s: %s must be a number", section, key)
	}
	if v.Kind == KindInt {
		return float64(v.Int), nil
	}
	return v.Float, nil
}

func integer(sec map[string]Value, section, key string) (int64, error) {
	v, ok := sec[key]
	if !ok {
		return 0, nil
	}
	if v.Kind != KindInt {
		return 0, fmt.Errorf("%s in %s must be an integer (line %d)", section, key, v.Line)
	}
	return v.Int, nil
}

// booleanIfSet 与 boolean 的唯一差别：多报一个「配置里到底写没写这一项」。
//
// 为什么必须有它：凡是「未配置时用默认值」的字段，都得先分清「没写」与
// 「写了 false」。boolean 把两者都返回 false，调用方若据此置「已设置」
// 标记，默认值就永远不生效——[index] 段里没写 async 时，后台建索引的
// 默认被读成 false，启动时同步重建全量索引，端口几分钟不监听（实测
// >120s 拿不到 /health）。
// hasKey 报告某个键是否真的写在配置里。
//
// 它存在的理由：零值对有些键是合法数据（max_df = 0 表示不设上界），
// 所以「读到 0」不等于「没写」。要区分这两件事只能问原文。
func hasKey(sec map[string]Value, key string) bool {
	_, ok := sec[key]
	return ok
}

func booleanIfSet(sec map[string]Value, section, key string) (val, set bool, err error) {
	if _, ok := sec[key]; !ok {
		return false, false, nil
	}
	v, err := boolean(sec, section, key)
	if err != nil {
		return false, false, err
	}
	return v, true, nil
}

// integerIfSet 是 integer 的「带是否设置」版本，理由同 booleanIfSet。
func integerIfSet(sec map[string]Value, section, key string) (val int64, set bool, err error) {
	if _, ok := sec[key]; !ok {
		return 0, false, nil
	}
	v, err := integer(sec, section, key)
	if err != nil {
		return 0, false, err
	}
	return v, true, nil
}

// numberIfSet 与 integerIfSet 同理：区分「没写」与「写了 0」。
// scope 的 weight 需要这个区分——0 是「静音这一路」的合法取值。
func numberIfSet(sec map[string]Value, section, key string) (val float64, set bool, err error) {
	if _, ok := sec[key]; !ok {
		return 0, false, nil
	}
	v, err := number(sec, section, key)
	if err != nil {
		return 0, false, err
	}
	return v, true, nil
}

// number 读一个数值，整数与小数都收。
//
// 阈值（gate_threshold）是典型的「写成 0.025 才自然」的字段，
// 强制整数会逼人写 25 再除 1000，那种换算迟早出错。
func number(sec map[string]Value, section, key string) (float64, error) {
	v, ok := sec[key]
	if !ok {
		return 0, nil
	}
	switch v.Kind {
	case KindInt:
		return float64(v.Int), nil
	case KindFloat:
		return v.Float, nil
	default:
		return 0, fmt.Errorf("%s in %s must be a number (line %d)", section, key, v.Line)
	}
}

func boolean(sec map[string]Value, section, key string) (bool, error) {
	v, ok := sec[key]
	if !ok {
		return false, nil
	}
	if v.Kind != KindBool {
		return false, fmt.Errorf("%s in %s must be true/false (line %d)", section, key, v.Line)
	}
	return v.Bool, nil
}

func dur(sec map[string]Value, section, key string) (time.Duration, error) {
	s, err := str(sec, section, key)
	if err != nil || !hasKey(sec, key) {
		return 0, err
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("%s in %s is not a valid duration (want 30s / 5m / 24h), got %q", section, key, s)
	}
	if d < 0 {
		return 0, fmt.Errorf("%s in %s must not be negative", section, key)
	}
	return d, nil
}

// parseMountSpec 解析端口级挂载项：project[=at[/:cap[@branch]]]
func parseMountSpec(raw string) MountSpec {
	m := MountSpec{Project: raw, At: "/"}
	if proj, rest, ok := strings.Cut(raw, "="); ok {
		m.Project = strings.TrimSpace(proj)
		at, capRest, _ := strings.Cut(rest, ":")
		m.At = strings.TrimSpace(at)
		if m.At == "" {
			m.At = "/"
		}
		capStr, branch, _ := strings.Cut(capRest, "@")
		m.Cap = strings.TrimSpace(capStr)
		m.Branch = strings.TrimSpace(branch)
	}
	return m
}

// EffectiveListens 返回实际要监听的端口列表。
//
// 没写 [[listen]] 时退回单 [server] listen，视作「一个全能力端口」。
// 这样老配置不用改，而新配置一旦出现 [[listen]] 就以它为准。
func (f *File) EffectiveListens() []ListenBlock {
	if len(f.Listens) > 0 {
		return f.Listens
	}
	addr := f.Server.Listen
	if addr == "" {
		addr = "127.0.0.1:1729"
	}
	return []ListenBlock{{Addr: addr, Allow: []string{"*"}}}
}

// Declared 报告项目是否在配置里显式声明。
//
// 与 Project 的区别只在语义：这个方法是「配置知道它吗」，
// 而 Project 还带着它的权限位。调用方想问的是前者时用这个，
// 读到零值权限位不会造成误判。
func (l *Lookup) Declared(name string) bool {
	_, ok := l.Project(name)
	return ok
}

// validateRemoteURL 拒绝内嵌凭证的远端地址。
//
// 与 gitremote.ValidateURL 同一条规则，但这里在配置解析期就执行：
// 一个带着密码的配置项如果能保存到磁盘，它就已经泄漏了。
func validateRemoteURL(url string) error {
	if strings.Contains(url, "@") {
		// git@host:path 是 SSH 用户名，不是密码；只有 scheme://user:pass@ 才是。
		if i := strings.Index(url, "://"); i >= 0 {
			rest := url[i+3:]
			if at := strings.Index(rest, "@"); at > 0 {
				userinfo := rest[:at]
				if strings.Contains(userinfo, ":") {
					return fmt.Errorf("remote URL must not embed a password (use a credential helper or SSH agent)")
				}
			}
		}
	}
	if strings.HasPrefix(url, "-") {
		return fmt.Errorf("remote address must not start with -")
	}
	return nil
}

// RemotesOf 返回某个项目声明的远端。
func (f *File) RemotesOf(project string) []Remote {
	var out []Remote
	for _, r := range f.Remotes {
		if r.Project == project {
			out = append(out, r)
		}
	}
	return out
}

// ValidateSSHKeyName accepts a short, path-safe identifier, never key material.
func ValidateSSHKeyName(name string) error {
	if len(name) == 0 || len(name) > 64 {
		return fmt.Errorf("SSH key name must be 1..64 characters")
	}
	for i, r := range name {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || i > 0 && (r == '-' || r == '_' || r == '.')
		if !ok {
			return fmt.Errorf("SSH key name may only contain letters, digits and ._- : %q", name)
		}
	}
	return nil
}

// ExpandHome replaces a leading "~" with the user's home directory.
//
// Config files and command-line flags both go through this: a path like
// "~/.zero-memcp/data" is what people write, and leaving it unexpanded creates
// a directory literally named "~" in the working directory instead.
func ExpandHome(p string) string {
	if p == "" || !strings.HasPrefix(p, "~") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	rest := strings.TrimPrefix(p, "~")
	if rest == "" {
		return home
	}
	if !strings.HasPrefix(rest, "/") && !strings.HasPrefix(rest, string(filepath.Separator)) {
		// "~user/..." is not supported; leave it alone rather than guess.
		return p
	}
	return filepath.Join(home, rest)
}

// AuthKey 是配置里预置的主控公钥（信任锚）。
//
// 为什么允许配多把：
//
//	实际组织里人不是孤立的——有根钥（root = true，全权）、
//	有运维钥（只给 caps = ["rule"] 改规则）、有归档钥（caps = ["erase"]）。
//	每把钥的名字进审计日志，于是一眼看出是哪个人、哪台离线设备签的字。
type AuthKey struct {
	Name      string
	PublicKey string
	Caps      []string
	Root      bool
}

// SearchConfig 控制全文检索的资源占用。
type SearchConfig struct {
	// BodyCacheMB 是正文缓存预算（MB）。0 表示禁用，-1 表示用默认值。
	//
	// 为什么需要它：grep 不带 scope 时要把全库正文读出来跑正则，
	// 实测 2,000 块 594ms、且第二次仍然 594ms——每次都在从 Git 对象里
	// 重新 zlib 解压。按线性外推，38,000 篇约 11 秒，而 MCP 调用会超时。
	//
	// 缓存键是 blob 哈希，所以不存在失效问题；预算到顶就停止收新条目，
	// 已有的继续服务。小盒子设小甚至设 0，正确性不变、只是慢回去。
	BodyCacheMB int

	// bodyCacheSet 记录配置里到底写没写这一项：
	// 没写 → 用默认值；写了 0 → 明确禁用（小盒子的选择）。
	bodyCacheSet bool
}

// BodyCacheBudget 返回生效的正文缓存预算（字节）。
//
// 缺省 512MB：38,000 篇 × 平均 3~5KB ≈ 150MB，一次全库 grep 就能全部
// 装下，之后重复 grep 直接命中内存。小盒子把 body_cache_mb 设小甚至 0，
// 正确性不变，只是每次重新解压。
func (c SearchConfig) BodyCacheBudget() int64 {
	if !c.bodyCacheSet {
		return 512 << 20
	}
	if c.BodyCacheMB <= 0 {
		return 0
	}
	return int64(c.BodyCacheMB) << 20
}
