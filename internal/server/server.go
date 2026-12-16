// Package server 实现 zero-memcp 的 HTTP MCP 服务端。
//
// 监听 127.0.0.1:1729。
// 绝不绑 0.0.0.0：这里面装的是身份与私有日记，不能向局域网暴露。
// 端口被占直接报错退出，不静默换端口——换端口会让插件连到一个空服务。
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/open-mcp-ai/termcp/term"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/open-mcp-ai/zero-memcp/internal/acl"
	"github.com/open-mcp-ai/zero-memcp/internal/auth"
	"github.com/open-mcp-ai/zero-memcp/internal/config"
	"github.com/open-mcp-ai/zero-memcp/internal/embed"
	"github.com/open-mcp-ai/zero-memcp/internal/index"
	"github.com/open-mcp-ai/zero-memcp/internal/manifest"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
	"github.com/open-mcp-ai/zero-memcp/internal/rrf"
	"github.com/open-mcp-ai/zero-memcp/internal/weights"
	"github.com/open-mcp-ai/zero-memcp/internal/wordgraph"
)

// DefaultPort 是约定的固定端口：哈代-拉马努金数 1729。
const DefaultPort = 1729

// Config 启动配置。
type Config struct {

	// DataDir 是数据根。<data>/system/ 放密钥与吊销名单，
	// <data>/repos/<name>.git 放裸仓库。
	DataDir string

	// Semantic 控制是否启用向量语义检索。
	//
	// 零值（全部空串）等于关闭：不加载模型、不建向量索引、
	// srecall 返回明确错误。
	//
	// 新版支持 Providers 降级链（3060 GPU 优先 + 本地兜底），
	// 旧版单后端字段（LibPath/ModelPath/VocabPath）保留向前兼容。
	Semantic struct {
		LibPath   string // libonnxruntime 动态库路径
		ModelPath string // ONNX 模型路径
		VocabPath string // 词表路径
		// VectorDir 是向量缓存的落盘目录。空则用 <DataDir>/vectors。
		VectorDir string

		// Providers 降级链（来自配置或命令行）。
		Providers []config.SemanticProvider
		// BatchSize 批量大小，默认 32。
		BatchSize int
		// MaintainInterval 是后台追平的兜底周期。0 用默认 60s。
		MaintainInterval time.Duration
	}

	// ConfigFile 是配置文件路径。
	ConfigFile string

	// IndexEnabled 显式启用倒排索引、正文缓存与语义向量。
	//
	// 零值（false）= 不建倒排表：不建倒排索引、不建向量索引、
	// recall/grep 直接报错，status 打 index: disabled。
	//
	// **树照建**。树是「库里有哪那些文件」（ls / log / WebUI 目录树 /
	// identity 注入读它），来自 Git 的 List，与倒排表无关。关掉索引
	// 不该让一个能 read 的库在 WebUI 里看起来是空的。
	//
	// 从配置文件构造时由 [index] enabled 决定；直接用 Config 构造的
	// 调用方（库用户、测试）必须自己声明它为 true，否则拿到的是无索引形态。
	IndexEnabled bool

	// Listen 监听地址，缺省 "127.0.0.1:1729"。
	Listen string

	// ClaimListeners 让 New 在碰数据目录之前就把监听面全部占住。
	//
	// 打开它的是 CLI（serve / daemon）：那里才有「一个实例 = 一个人手动启动
	// 或一个 service 拉起」的语义。库用户和测试默认不开：它们经常同时
	// 存在几十个实例（每个自己的临时目录），而端口是机器级资源——在 New
	// 里默认绑 1729 会让测试与正在运行的服务打架。
	//
	// 细节与理由见 New 里那段注释。
	ClaimListeners bool

	// Endpoint 本端点标识，例如 local / blackbox。
	Endpoint string

	// SetupOnly 让实例以「只能打开初始化页面」的模式启动。
	//
	// 由 serve 命令在**没有配置文件**时设置。这时实例还没有任何用户，
	// 而 config.Validate 硬性要求至少一个（否则没人能持有凭证）——
	// 这条校验不该放松：放松了，一个没有用户的实例会静默地拒绝一切，
	// 而拒绝的理由藏在权限代码里。
	//
	// 所以缺的不是「放宽校验」，是**补一个引导流程**：服务起在
	// 初始化模式，人在页面上填用户名、口令、第一个仓库，这时才第一次
	// 写出配置文件，之后照常启动数据面。
	SetupOnly bool

	// 引导模式曾经有一个 SetupBranch 字段，用来在还没有配置文件时
	// 先定下分支名，并且必须与引导写出的 default_branch 逐字一致。
	//
	// 它被删掉了：那个字段存在的理由是「服务在引导完成前就要知道
	// 分支名」，而分支名本来就不该由代码决定。现在引导不预设分支，
	// 填表后的第一个仓库自己决定 HEAD，第一条记忆落在它上面。

	// WeightsDir 阅读频次状态的目录。按项目分片存放
	// （<dir>/BlackEggAI/zero.json 等），不再是一个大文件。
	WeightsDir string

	// DefaultBranch 是默认分支名。
	//
	// 分支是「这份记忆的版本线」，不是「谁在用」——
	// 所以它是存储参数，不是身份参数。
	DefaultBranch string

	// EnforceAuth 即使在 127.0.0.1 也强制要求带 JWT Token。
	//
	// 除了代码里传（SDK），也可以由配置 [server] enforce_auth 打开。
	// 后者必须存在：运维的人不会改 Go 代码。早先这个开关只有 SDK 字段，
	// 于是「本机免签即 root」这条降级没法靠配置关掉——
	// 而同机任意进程不带凭证就能读走全部记忆，是记忆库里最大的洞。
	EnforceAuth bool

	// WebUI 控制这个实例是否提供管理面（在没有 [[listen]] 块时的默认端口）。
	//
	// 默认关闭：不是怕管理员麻烦，而是管理面一旦开在错误的端口上，
	// 就等于把「谁能签发凭证」交给网络。显式声明才算意图。
	WebUI bool

	// UIBootstrapPassword 是首次启动时自动生成的管理口令。
	//
	// 非空意味着「这是刚初始化的实例，口令还没被人换过」。
	// 只在 New 里赋值一次，调用方打印一次后就不再重复提供：
	// 引导口令的价值就是一次性，重复打印等于把它变成常驻秘密。
	UIBootstrapPassword string
}

// Viewer 标识调用方形态。
type Viewer struct {
	Channel string
}

// Server 是 zero-memcp 的核心实例。
type Server struct {
	cfg Config

	// dataDir 是数据根，吊销凭证时需要它定位 system/tokens。
	dataDir string

	// heapProfilePath 是 status 里写堆剖析的落点。
	//
	// 取 data 目录下一个固定文件而不是每次都新建：这是诊断探针，
	// 看一次就够，留着上一份更好——多份堆文件每个几十 MB，
	// 积累几百份反而成为新的内存/磁盘问题。
	heapProfilePath string

	// cfgFilePtr 是配置的原子快照。Reload 在运行中整体替换它，
	// 读者一次 Load 就拿到完整的一份，不会读到半个新旧混合体。
	cfgFilePtr atomic.Pointer[config.File]

	// setupOnly 表示实例还在初始化模式（没有配置文件、没有用户）。
	setupOnly atomic.Bool
	// dataStarted 保证数据面只启动一次（引导完成后要再启动一次）。
	dataStarted atomic.Bool

	// wordGraph 是词关联图（联想层）。nil 表示未启用。
	//
	// 存 atomic.Pointer 而不是普通字段：它由配置在启动时装配，
	// 而读侧（recall）在多个 goroutine 里并发访问，装配与读取
	// 之间没有 happens-before 保证。
	wordGraph wordGraphPtr

	// treesPtr 是「记忆库当前长什么样」的不可变快照（树列表 + 索引）。
	//
	// 原来这里是 mu sync.RWMutex + trees []*memory.Tree + idx *index.Index。
	// 那把锁是 2026-11-16 那次 fatal error 的保护对象：
	// concurrent map iteration and map write，进程直接没掉。
	// 根因不是「忘了加锁」，而是「靠纪律保护一个可变的共享结构」——
	// 纪律一定漏。
	//
	// 现在：读路径一次 Load 拿到底，写路径取 treeTok 令牌后
	// 造新快照再 Store。Index 自身也已无锁（见 internal/index）。
	treesPtr atomic.Pointer[treeSet]

	// branchGen 记录每条分支被写入侧发布过几次（见 publishWriteTrees）。
	// 全量扫描用它判断扫描结果对某条分支是否已经过时。
	branchGen sync.Map // key: project@branch → *atomic.Uint64

	// roles 是收窄档案表（roles.json）。与 ACL 同包不同文件：
	// ACL 回答「这格开没开」，role 回答「这一次只让它看多小」。
	roles *acl.RoleStore

	// tuning 是服务端这一层的数值门槛（覆盖率、席位、碎片判据……）。
	//
	// 存 atomic.Pointer 的理由同 wordGraph：recall 在多个 goroutine 里
	// 并发读它，而 `tune` 动词会整份替换。读路径一次 Load 拿到底，
	// 不会读到改了一半的字段组合（半个新门槛比旧门槛更难查）。
	tuning atomic.Pointer[Tuning]

	// syncWant 是待办方向位（kickPush / kickPull 的位或）。
	//
	// kick 通道只能表达「有事」，表达不了「哪边有事」，而两者该跑的
	// 工作量差一个量级：推有变化的分支是一两次往返，整轮 pass 是十几秒。
	// 位或进这里，循环醒来时一并取走（Swap 保证不丢也不重复）。
	syncWant atomic.Uint32

	// logOut 是日志输出端（默认 os.Stderr）。
	//
	// 唯一用途是让「该出声的地方有没有出声」可被测试断言——
	// 见 logf 的说明与 issue #14。
	logOut atomic.Pointer[logSink]

	// verifyCalls 统计整树校验（verifyBatchContent）跑了几遍。
	//
	// 用途同 flattenCalls：让「这件事做了几遍」是可断言的事实。
	// 一次拉取里它跑两遍还是三遍，决定了要多花几个十几秒，
	// 而这种重复在日志里看不出来（它自己不出声）。
	verifyCalls atomic.Int64

	// flattenCalls 统计「摊平整条分支」被调用的次数（O(条数) 的那件事）。
	//
	// 用途只有一个：让「这一轮没有做那件昂贵的事」可以被断言。
	// 用时间断言会在慢机器上假红，而这个计数是事实。
	flattenCalls atomic.Int64

	// contentTrees 缓存「某条分支当前的内容树」。
	//
	// 内容树是「已提交树叠加工作层」的纯函数，而算一次要摊平整棵分支再
	// 重写全部 tree 对象：weft@main.record 实测 33ms/次，而它挂在**每一次
	// 拉取和每一次推送**的路径上。3060 冷页缓存下同一件事是几十秒
	// （见 gittransport 里 DefaultStallTimeout 的注释）。
	//
	// 键取输入，所以不需要失效逻辑——见 contenttree.go。
	contentTrees contentTreeCache

	// indexProg 是索引构建进度。读者只看完整快照，不阻塞构建。
	indexProg atomic.Pointer[indexProgress]
	// lastSnapFP 是上一次成功落盘的快照指纹。内容没变就不重写——
	// 实测空转时每 13.7 分钟白写 205 MB，一天 6.6 GB。
	lastSnapFP atomic.Pointer[snapshotFingerprint]
	// indexBuildDone 在后台构建结束时关闭；Close 等它，避免关掉仓库后
	// 还有协程在读。
	indexBuildDone chan struct{}
	// indexEnabled 控制本实例是否构建倒排索引、正文缓存和向量索引。
	//
	// 由配置文件的 [index] enabled 控制。
	// 没启用时：不建倒排表、不建向量索引；被 recall/grep 命中时
	// 明确报错出声，禁止静默返回空。
	//
	// **不控制树**。早先 Reload 在它为 false 时直接发布空树，
	// 结果是关掉索引的实例在 WebUI 里一片空白——而 read 照样能读。
	// 树走 reloadTreesOnly()，与索引无关。
	indexEnabled bool
	// branchToks 按 (project@branch) 分段串行化记忆库写者。
	//
	// 早先这里是全库唯一的一把令牌。那把令牌让「写一条记忆」必须排队
	// 等「任何其他分支的索引重建」——正是「容纳更多 agent」的反面。
	// 分段后不同分支完全并行；同分支排队，因为它们改的是同一棵树。
	branchToks sync.Map // "project@branch" -> chan struct{}

	// clock 告诉客户端「记忆库有更新」。
	//
	// 纯内存 atomic，不落盘：真相在仓库里。重启归零没关系，
	// 客户端看到读数变小会自己重新对齐基线。单一计数器即可——
	// 「记忆库更新过」是实例级事实，不需要按身份分裂。
	clock atomic.Int64

	// writeSeq 给写入文件名做同刻去重。
	//
	// 文件名原先只到毫秒（HHMMSS.mmm），并发写入会在同一毫秒算出同一个
	// 路径，后写的静默覆盖先写的——实测 100 条并发唯一内容只剩 88 条，
	// 且没有任何错误返回。时钟精度提高只是把概率压低，不能消除：
	// 真正需要的是「同一时刻的两次写入必须得到不同的名字」。
	// 计数器取的是「这一次写入」而非时间，所以单调且不会撞。
	writeSeq atomic.Uint64

	// semantic 是向量语义检索侧的运行状态。
	//
	// 与 idx（BM25）平行存在：两套索引各自独立重建，检索时融合。
	// 零值即「未启用」，所有方法都要容忍它。
	semantic semanticState
	// semanticMaint 管理语义索引的后台追平协程。
	semanticMaint semanticMaintainer
	// anchorWriter 保证同时只有一次「补锚点」在跑。
	//
	// 它做的事不占维护环：给从没打过锚点的分支补第一个锚点时
	// 要沿父链走完全史算 FileTimes（inbox 实测 44.3 秒），
	// 挂在维护环上会把同一圈的 fsync 与折叠提交一起停住。
	anchorWriter backgroundRunner
	// liveIdx 持有多套同时加载的向量索引（中文模型 + 英文模型并存时各占一套）。
	liveIdx *liveIndexes
	// masterKeys 是主控密钥环：多公钥 + 权限位 + 根钥派生。
	masterKeys *masterKeyring

	// syncState 是后台对等同步的进程内状态（冲突队列、上次同步时间）。
	syncState syncState
	// peerEventHook 仅用于测试观测「订阅确实收到了变更并准备 kickSync」。
	peerEventHook atomic.Pointer[func()]
	// workSync 是工作层同步的水位记录。
	workSync *workSyncState
	// opLogs 是本节点的命令流日志库（跨机器一致性的唯一内部抽象）。
	//
	// 工作层的增量改动与历史层的整树同步都是它里面的命令，
	// 区别只是粒度：单条 set/delete/rename，或一条携带整棵树的批量命令。
	opLogs *opLogStore
	// syncLog 记录同步流水（供 agent 问「记忆体情况」时读出当前与对端状态）。
	syncLog *syncJournal
	// watermarkMu 串行化水位落盘（一槽 channel 令牌，与其它写者同纪律）。
	watermarkMu chan struct{}
	// peerAliases 记录「配置里的对端别名 → 对端自报的日志属主名」。
	// 水位键必须用属主名，否则同一台机器换个别名就从头重拉。
	peerAliases sync.Map
	// patrol 是对象回读巡检状态（见 patrol_loop.go）。
	patrol patrolState

	// resources 是资源变更订阅中心（MCP subscriptions/listen）。
	resources *resourceHub

	// semanticDir 是向量缓存的落盘目录。
	semanticDir string

	// defaultBranch 是默认版本线。所有仓库共用它。
	//
	// 为什么是单一默认值而不是每用户一份：多用户只表示「哪些人能用
	// 哪些仓库」，不表示「每个人有自己的分支」。一台机器上跑的记忆
	// 就是一份，分支名是它的版本线，不是它的身份。
	//
	defaultBranch string

	// weights 记录哪些块真的被读过。只统计 read，不统计 recall——
	// recall 只是列出候选，瞄一眼没读说明它没帮上忙。
	weights *weights.Store

	// projects 管理所有裸仓库（Git 存储模式）。
	projects *ProjectStore

	// tokens 负责 JWT 签发与验签。
	tokens *auth.TokenStore

	// rev 是吊销名单。
	rev *auth.Revocations

	// passwords 是 WebUI 管理口令（argon2id 摘要，落在 system/ui.passwd）。
	passwords *auth.PasswordStore
	// sessions 是 WebUI 登录态。只在内存里：重启即全部失效。
	sessions *auth.SessionStore
	// grants 是临时写授权表（system/grants/<jti>.json）。
	//
	// 它是权限判定的第三个来源：凭证层 ∩ 配置层，再并入有效授权。
	// 只能加不能减——要减用分支锁。
	grants *auth.GrantStore

	// uiLimiter 限制管理面登录失败速率（懒初始化）。
	uiLimiter *uiLoginLimiter

	// claimed 是启动前已经绑定的监听面（Count == len(listens) 时全有）。
	//
	// 它同时是实例互斥的凭据：端口已经被别人占着，本进程就起不来。
	// 这里不接受 nil 与部分绑定两种混合状态——要么全绑住了，要么没起。
	claimed []net.Listener

	// cfgLookup 是配置的运行时索引，用 atomic.Pointer 持有。
	//
	// 为什么不能是普通字段：reload 会在运行中替换它，而它有 11 处
	// 无锁读取（权限判定、项目枚举、用户查询）。普通字段的并发写
	// 会撕出「一半新一半旧」的视图，那种坏死在权限判定上——
	// 一个本该被拒的请求可能读到旧表而放行。
	//
	// 原子替换 + 引用不可变：新表整个构建好才换指针，
	// 读到的永远是某一份完整的表。
	cfgLookup atomic.Pointer[config.Lookup]

	// treeWatch 记录哪些身份关注了哪些树路径。
	//
	// 通知不另存一份消息日志：树的 SHA 变化本身就是事件。
	// 关注关系是派生态，丢了最多重读一次，不写进不可变历史。
	treeWatch *TreeWatchHub

	// acl 是服务端的分支级授权表（<data>/system/acl.json）。
	//
	// 它是运行时数据，不是部署配置：改它不该要重启，更不该重签凭证。
	// nil 表示没启用（例如测试或从命令行启动的单机模式），此时
	// 权限判定退回凭证挂载表 + TOML 的老路子。
	acl *acl.Store
	// fanouts 记录因收到推送而触发的扇出批次及其目标状态。
	fanouts *fanoutHub

	// remotes 是 [[remote]] 的当前快照，随 reload 原子替换。
	remotes atomic.Pointer[[]config.Remote]

	// policies 缓存每个项目的写入策略（从 100755 的 SKILL.md 解析而来）。
	policies sync.Map // project -> manifest.Policy

	// dedup 记录「语义内容指纹 -> 已有地址」，用于写入幂等。
	//
	// 键是 kind + session + 正文 的 SHA-256，不含 created 时间戳——
	// 早先拿整份带时间戳的文件内容算 Git blob hash 做判重，同一段文字
	// 每次写出来的 created 都不同，哈希永远不相等，去重从未生效。
	//
	// 值带分支前缀，避免不同分支上的同一条互相判掉。
	dedup sync.Map // "project@branch:h8" -> path

	// lastCommits 记录上次看到的各分支 HEAD（键见 treeHeadKey），用来发现外部提交。
	lastCommits sync.Map // treeHeadKey(project, branch) -> commit hash

	// done 通知后台维护循环退出。
	done     chan struct{}
	doneOnce sync.Once
	// maintainDone 在维护 goroutine 真正退出后关闭。
	//
	// 为什么必须等它：Close 会关掉各仓库的写者（writerDead），
	// 而 maintain 可能正在 repo.Commit——那条路径不经过写入队列，
	// 会直接写 ref。不等待就关库，等于让提交和关库赛跑。
	maintainDone chan struct{}
	// maintainStarted 用 CAS 表达「只有一个 Start 真正启动维护循环」：
	// 检查并置位合成一次原子操作，不需要配对 Lock/Unlock。
	maintainStarted atomic.Bool

	// netState 是监听器/HTTP 服务器的原子快照。
	// Start 在 goroutine 里写，Addr/Close 在别处读 —— 用原子指针交换，
	// 读者永远看到一份完整的、而非被就地改写的切片。
	netState atomic.Pointer[netSnapshot]
	listens  []ListenBlock
}

// netSnapshot 是一份不可变的网络资源快照。
type netSnapshot struct {
	listener net.Listener
	servers  []*http.Server
}

func (s *Server) loadNet() *netSnapshot {
	if n := s.netState.Load(); n != nil {
		return n
	}
	return &netSnapshot{}
}

// setListener 记录监听器，供 Addr 和 Close 使用。
func (s *Server) setListener(ln net.Listener) {
	cur := s.loadNet()
	s.netState.Store(&netSnapshot{listener: ln, servers: cur.servers})
}

// getListener 读取监听器。
func (s *Server) getListener() net.Listener {
	return s.loadNet().listener
}

// New 构建并校验服务端。校验在启动前完成，不在运行中抛出。
// startupStage 打印启动阶段的进度。
//
// 为什么需要它：启动失败时进程可能既不监听端口也不写任何一行日志，
// 外面看到的是「进程活着、CPU 在烧、端口没开」——只能靠猜。
// 每个可能耗时的阶段都报一行，卡在哪一步就一目了然。
// 这条日志的代价是启动时多几行 stderr，收益是故障现场自带证据。
func startupStage(format string, args ...any) {
	// 带累计耗时：冷启动那几十秒必须能拆开看，否则「启动慢」只能靠猜。
	// 修性能的第一条规矩是先量，而启动路径最缺的就是分段数字。
	if !startupClock.IsZero() {
		fmt.Fprintf(os.Stderr, "zero-memcp: startup: [+%.1fs] "+format+"\n",
			append([]any{time.Since(startupClock).Seconds()}, args...)...)
		return
	}
	fmt.Fprintf(os.Stderr, "zero-memcp: startup: "+format+"\n", args...)
}

// startupClock 是本次启动的起点，给 startupStage 算相对耗时用。
var startupClock time.Time

// StartStartupClock 标记启动开始（main 里尽早调用）。
func StartStartupClock() { startupClock = time.Now() }

func New(cfg Config) (*Server, error) {
	// 配置是权限与网络参数的真相源。
	// 优先读它，没有才 fallback 到 flag 和硬编码默认值。
	var cfgFile *config.File
	var lookup *config.Lookup
	if cfg.ConfigFile != "" && cfg.SetupOnly {
		// 引导模式：配置文件还不存在。不能走 config.Load——它会因为
		// 「至少一个 [[user]]」而失败，而缺用户正是要补的那一步。
		//
		// 用一份纯默认值顶上：索引开、无用户、无项目。数据面整个不启动
		// （见下面的 setupOnly 分支），所以这份占位配置不会被用到——
		// 但有**一个**值会被用到，而且必须是对的：default_branch。
		//
		// 它决定第一批记忆写进哪条版本线。占位值拿错（内置默认是
		// 历史遗留的 "zero"），引导之后写的第一条记忆就落在一条
		// 永远读不到的分支上——而用户是刚填完表、正要开始用的那个人。
		// 占位配置里的分支名只可能是调用方给的：代码不替引导流程
		// 选一个「大概对」的名字。早先这里兜底成 "main"，那是把一个
		// 无依据的猜测藏进了引导路径——而引导之后写的第一条记忆
		// 就落在它上面。
		d := config.Default()
		cfgFile = &d
	} else if cfg.ConfigFile != "" {
		var err error
		cfgFile, err = config.Load(cfg.ConfigFile)
		if err != nil {
			return nil, err
		}
		lookup = cfgFile.Build()
		if cfg.DataDir == "" && cfgFile.Server.Data != "" {
			cfg.DataDir = cfgFile.Server.Data
		}
		// 配置的 enforce_auth 只在调用方没显式给时代入。
		if !cfg.EnforceAuth && cfgFile.Server.EnforceAuth {
			cfg.EnforceAuth = true
		}
		if cfg.Endpoint == "" {
			cfg.Endpoint = cfgFile.Server.Endpoint
		}
		// 配置里的 listen 优先于默认的 1729，但低于命令行显式给的 -listen。
		if cfgFile.Server.Listen != "" && (cfg.Listen == "" || cfg.Listen == fmt.Sprintf("127.0.0.1:%d", DefaultPort)) {
			cfg.Listen = cfgFile.Server.Listen
		}
	}

	// 配置快照必须永远存在——哪怕没有配置文件。
	//
	// 这里曾经留下 nil：只有传了 ConfigFile 才有配置，库用户与测试
	// 构造的实例拿到的是 nil。于是「配置取值」这件事有两条路径，
	// 而两条路径行为不同（有没有分层、建不建某条分支的索引），
	// 调用方却无从知道自己走在哪一条上——测试走一条，生产走另一条。
	//
	// 现在只有一份配置对象：给了路径就读它，没给就是一份空的默认配置。
	// 空配置不是「另一种模式」，它就是「什么都没配」这个事实本身，
	// 走的是同一段代码。
	if cfgFile == nil {
		d := config.Default()
		d.Server.Data = cfg.DataDir
		d.Server.Endpoint = cfg.Endpoint
		d.Server.EnforceAuth = cfg.EnforceAuth
		cfgFile = &d
	}

	if cfg.Listen == "" {
		cfg.Listen = fmt.Sprintf("127.0.0.1:%d", DefaultPort)
	}
	host, _, err := net.SplitHostPort(cfg.Listen)
	if err != nil {
		return nil, fmt.Errorf("invalid address %q: %w", cfg.Listen, err)
	}
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return nil, fmt.Errorf("refusing to bind to a non-loopback address: %q", host)
	}

	if cfg.DataDir == "" {
		return nil, errors.New("data directory required: pass -data or set [server] data in the config file")
	}

	// 安全红线：对外可达的监听面不许开「本机免签当 root」的后门。
	//
	// 放在拿实例锁之前：配置错就是配置错，不该先去动数据目录。
	if err := checkAuthPosture(cfg.Listen, cfg.EnforceAuth, listenBlocks(cfgFile)); err != nil {
		return nil, err
	}

	// 实例互斥由**端口**承担，在碰数据目录之前完成。
	//
	// 早先这里是一把数据目录上的内核文件锁（flock / LockFileEx）。它被拆掉
	// 不是因为它多余，而是因为它修不好：
	//
	//   - Windows 的 LockFileEx 不跨 Docker Desktop 的 bind mount 传染给
	//     容器内的 flock——容器 flock 成功、写文件 EIO，报错指向磁盘，
	//     3060 上就是这么误诊了两天；
	//   - Solaris / AIX / plan9 / js / wasip1 连 syscall.Flock 都没有，
	//     而 build tag 写的是 !windows，交叉编译直接失败；
	//   - 它留下一个需要人理解的产物（instance.lock），每次出事都有人想
	//     去删它，而删它对内核锁毫无作用。
	//
	// 端口不属于文件系统，上面这些分歧一个都不沾：绑定失败就是失败，
	// 进程退出，内核回收，没有残留状态。
	//
	// 代价是它只在「两个实例用同一个端口」时生效。这是刻意的取舍：
	// 单实例是默认路径（systemd、docker、手工启动都读同一份配置）；
	// 「同一份 data 目录 + 两个不同端口」是明确要求抛掉保护的动作，
	// 启动日志会把这个数据目录原原本本打出来。
	//
	// 必须在读 jwt.key / ui.passwd 之前占住：两个实例同时启动会争着生成
	// 签名密钥与管理口令，谁先落盘谁说了算，另一个拿着自己刚生成的密钥
	// 继续跑——同一个数据目录里就存在两套互不相认的身份体系。
	blocks := FromConfig(listenBlocks(cfgFile))
	if len(blocks) == 0 {
		// 单端口模式恒开管理面（理由见 Start）
		blocks = []ListenBlock{{Addr: cfg.Listen, Allow: []string{"*"}, WebUI: true}}
	}
	var claimed []net.Listener
	if cfg.ClaimListeners {
		startupStage("claiming %d listen address(es)", len(blocks))
		for _, blk := range blocks {
			ln, lerr := net.Listen("tcp", blk.Addr)
			if lerr != nil {
				for _, l := range claimed {
					_ = l.Close()
				}
				return nil, portClaimError(cfg.DataDir, blk.Addr, lerr)
			}
			claimed = append(claimed, ln)
		}
		startupStage("listen address(es) claimed")
	}

	w, err := weights.Open(cfg.WeightsDir)
	if err != nil {
		return nil, fmt.Errorf("open weights state: %w", err)
	}
	startupStage("weights state loaded from %s", cfg.WeightsDir)

	// 签名密钥必须落盘。每次启动重新生成会让所有已签发的 token
	// 同时失效，而那种故障的表现是「所有设备一起 401」——
	// 排查的人会先怀疑网络和配置，最后才想到密钥。
	var tokens *auth.TokenStore
	var rev *auth.Revocations
	var pwStore *auth.PasswordStore
	if cfg.DataDir != "" {
		systemDir := filepath.Join(cfg.DataDir, "system")
		secret, err := auth.LoadOrCreateSecret(filepath.Join(systemDir, "jwt.key"))
		if err != nil {
			return nil, fmt.Errorf("load signing key: %w", err)
		}
		tokens = auth.NewTokenStore(secret)
		rev = auth.NewRevocations(filepath.Join(systemDir, "revoked"))

		// The password store is initialized here, but bootstrap is deferred until
		// the very end of New. If index loading fails after generating a random
		// password, the caller cannot print it and the next start cannot recover
		// it. Bootstrap only after all other fallible initialization succeeds.
		pwStore = auth.NewPasswordStore(systemDir)
	} else {
		tokens = auth.NewTokenStore(nil)
	}

	// 默认分支在启动时定一次，而且必须在 Reload 之前：
	//
	// Reload 需要它去决定读哪些分支的树。早先把赋值放在 Reload 之后，
	// 结果首次加载拿到的是空分支，只能靠各处写死的字面量兜底——
	// 那些兜底分支永远不会被走到，却让人以为默认分支是代码里的常量。
	// 分支没有内置值。配了就用配置的，没配就是空——空表示「别处再定」，
	// 而不是「有一条叫某某的分支」。曾经这里退回全局常量 "zero"，
	// 于是所有「没人说分支」的路径都落到一条可能不存在的分支上。
	branch := cfg.DefaultBranch
	if branch == "" && cfgFile != nil {
		branch = cfgFile.Server.DefaultBranch
	}

	s := &Server{
		cfg:     cfg,
		dataDir: cfg.DataDir,
		// 堆剖析落点。只在 dataDir 存在时给，避免引导模式下写不了。
		heapProfilePath: filepath.Join(cfg.DataDir, "system", "heap.pprof"),
		weights:         w,
		projects:        NewProjectStore(cfg.DataDir),
		tokens:          tokens,
		rev:             rev,
		// 默认分支。引导模式下这里拿到的是占位配置的值——
		// 那是**将来会写出**的分支名（见 serve.go），不是随便填的：
		// 写偏了，第一批记忆就会落在一条永远读不到的分支上。
		defaultBranch: branch,

		passwords: pwStore,
		grants:    auth.NewGrantStore(cfg.DataDir),
		uiLimiter: newUILoginLimiter(),

		listens:     blocks,
		claimed:     claimed,
		fanouts:     newFanoutHub(),
		resources:   newResourceHub(),
		workSync:    newWorkSyncState(),
		opLogs:      nil, // 下面在 srv 构造后初始化（seeder 需要引用 srv）
		syncLog:     newSyncJournal(filepath.Join(cfg.DataDir, "system", "synclog.ndjson")),
		watermarkMu: make(chan struct{}, 1),
		liveIdx:     &liveIndexes{},
		masterKeys:  &masterKeyring{},
		done:        make(chan struct{}),
		// 默认视为「没有维护循环」：New 之后没 Start 就 Close 的路径
		// （测试里很常见）不该在这里永久阻塞。
		maintainDone: func() chan struct{} {
			ch := make(chan struct{})
			close(ch)
			return ch
		}(),
	}
	s.opLogs = newOpLogStore(cfg.DataDir, nodeIdentity(cfg), s.flattenTreeToOps)
	s.cfgFilePtr.Store(cfgFile)
	if lookup != nil {
		s.cfgLookup.Store(lookup)
	}

	// 同步水位落盘：重启后不重拉已经同步过的命令。
	//
	// 不落盘的代价不是"多干活"而是"每次重启白烧一遍全量索引"：
	// 位点归零 → 对端整份日志重放 → 每条路径都 refreshPath + 广播。
	// 命令幂等所以数据不会坏，日志里也看不出错，只是慢。
	if serr := s.loadOpSyncState(); serr != nil {
		startupStage("opsync state: %v", serr)
		s.logf("opsync state: %v", serr)
	}

	// 同步流水：读入最近的流水，供 agent 问状态时回答。
	if jerr := s.syncLog.Load(syncJournalKeep); jerr != nil {
		s.logf("synclog load: %v", jerr)
	}

	// 关注表落盘：重启后两个分身仍记得自己关注哪条共享分支。
	if hub, herr := newPersistentTreeWatchHub(filepath.Join(cfg.DataDir, "system", "watches.json")); herr != nil {
		startupStage("watches: %v", herr)
		s.logf("watches: %v", herr)
		s.treeWatch = hub
	} else {
		s.treeWatch = hub
	}

	// 服务端授权表（<data>/system/acl.json）。
	//
	// 读不出来时不阻断启动，但必须出声：静默退回「只看挂载表」会让
	// 权限表现和预期完全不同——本该能读的分支突然读不到，而日志里
	// 一个字都没有，排查的人只会去怀疑凭证。
	if store, aerr := acl.Open(filepath.Join(cfg.DataDir, "system", "acl.json")); aerr != nil {
		startupStage("acl: %v (falling back to credential mounts only)", aerr)
		s.logf("acl: %v — permission decisions fall back to credential mounts + TOML", aerr)
	} else {
		s.acl = store
		startupStage("acl: %d rule(s)", len(store.Rules()))
	}
	// 收窄档案表（<data>/system/roles.json）。
	//
	// 读不出来时不阻断启动，但必须出声：静默退回「没有 role」会让
	// 一个本来受限的子 agent 拿到完整权限——而调用方以为它被收窄了。
	if rs, rerr := acl.OpenRoles(filepath.Join(cfg.DataDir, "system", "roles.json")); rerr != nil {
		startupStage("roles: %v (role narrowing disabled)", rerr)
		s.logf("roles: %v — role narrowing disabled; callers declaring a role will be refused", rerr)
	} else {
		s.roles = rs
		if n := len(rs.Roles()); n > 0 {
			startupStage("roles: %d role(s)", n)
		}
	}
	// 运行时门槛（<data>/system/tune.json）：上次 `tune set` 的结果。
	// 在 roles 之后读：role 的覆盖要叠在服务端默认值上才能算生效值。
	s.loadTuning()
	// 会话表：改口令时清空全部会话，所以它必须能看到口令状态。
	s.setupOnly.Store(cfg.SetupOnly)
	s.indexEnabled = cfg.IndexEnabled
	s.sessions = auth.NewSessionStore(12*time.Hour, s.passwords.MustChange)

	if cfgFile != nil {
		rems := cfgFile.Remotes
		s.remotes.Store(&rems)
		s.indexEnabled = s.indexEnabled || cfgFile.Index.Enabled
	}
	if s.setupOnly.Load() {
		// 引导模式下不建索引，但**必须**挂一个空的不可变快照：
		// 页面已经能接受请求了（要显示引导表单），而并发读
		// idxNow().Docs() 在 nil 上会直接段错误。
		// 冷备路径早就有这一行，引导模式是新加的分支，漏了它。
		s.treesPtr.Store(&treeSet{trees: nil, idx: index.New()})
	} else {
		s.startDataPlane()
	}

	return s, nil
}

// startDataPlane 启动数据面：建索引、预热缓存、装配语义与联想、初始化口令。
//
// # 为什么抽成方法
//
// 它需要被调用两次：一次在 New 里（有配置的常规启动），一次在
// 初始化引导完成之后（那时才第一次有配置文件与用户）。
// 抽出来之前这段逻辑内联在 New 里，引导路径只能复制一遍——
// 而复制之后两条路径的行为迟早会分叉，分叉的表现是
// 「引导出来的实例能写不能搜」这类极难查的差异。
//
// 幂等：dataStarted 保证只跑一次。引导页可能在浏览器里被点两次
// 「完成」，第二次不该再起一套后台协程。
func (s *Server) startDataPlane() {
	if !s.dataStarted.CompareAndSwap(false, true) {
		return
	}
	// 部署级的 mmap 开关：这台机器的文件系统能不能映射大文件。
	//
	// 在数据面启动时设一次，早于任何快照被打开。之所以不把[它]顺着
	// AttachBase → openDiskIndex → openReadOnly 传，是因为它在一个进程
	// 里不会变——而不变的参数往下传，只让每个中间函数多一个自己用不上
	// 的参数。
	if f := s.cfgFilePtr.Load(); f != nil {
		index.SetNoMap(!f.Index.UseMmap())
	}
	if s.indexEnabled {
		// 后台构建：[index] async（默认开启，配置驱动的实例）。
		//
		// 动机是实测的冷启动：扫描 23s + 分词 9s，这段时间里服务不可用。
		// 但其中只有「分词」真正需要等——ls / log / read / grep / put /
		// sync 都不依赖倒排表。于是先发布树、立刻返回，索引在后台一段一段
		// 建起来，status 报进度，recall 明说「只覆盖已建好的部分」。
		//
		// 直接构造 server.Config 且没有配置文件的调用方（库用户、测试）
		// 保持同步：它们期待 New() 返回后立刻能查到东西。
		async := false
		if f := s.cfgFilePtr.Load(); f != nil {
			async = f.Index.AsyncBuild()
		}
		if async {
			startupStage("building initial index in background ([index] async)")
			s.treesPtr.Store(&treeSet{trees: nil, idx: index.New()})
			s.setIndexProgress(indexProgress{Phase: "scanning", StartedAt: time.Now()})
			s.indexBuildDone = make(chan struct{})
			go func() {
				defer close(s.indexBuildDone)
				if err := s.Reload(); err != nil {
					p := s.indexProgressNow()
					p.Phase = "failed"
					p.Err = err.Error()
					p.FinishedAt = time.Now()
					s.setIndexProgress(p)
					s.logf("background index build failed: %v", err)
					return
				}
				// 索引建完了，把语义追平叫起来。
				//
				// catchUpSemantic 在「初始索引还在建」时一律跳过（那是拿
				// 54,630 条向量缓存被覆盖成 6 条换来的规矩），而启动那一轮
				// 恰好总是在建——于是跳过之后没人再叫它，只能等维护周期
				// （默认 60s）。索引几秒就建好的机器上，语义索引白等一分钟，
				// 期间 recall 只有词法一路。
				//
				// 跳过这一轮是对的，但「建完了」这件事必须有人接着往下传。
				s.kickSemantic()
			}()
		} else {
			startupStage("building initial index (reading every branch of every project)")
			if err := s.Reload(); err != nil {
				// 后台/引导路径上不能返回错误（New 已经成功了）。
				// 记进进度状态：status 会显示 failed 与原因，
				// 而服务保持可用——读写在 Git 上，不依赖倒排表。
				p := s.indexProgressNow()
				p.Phase = "failed"
				p.Err = err.Error()
				p.FinishedAt = time.Now()
				s.setIndexProgress(p)
				s.logf("initial index build failed: %v", err)
				return
			}
			startupStage("initial index ready")
		}
	} else {
		// 索引关闭：只建树，不建倒排表。
		//
		// 这里曾经只挂一棵空树。后果是 WebUI 目录树、ls、log、identity
		// 全部空白，而 read 照常能读（它走 git）——两边对不上时，
		// 人会得出「库是空的」这个错误结论。真正需要倒排表的只有
		// recall / grep / search，那三个动词各自明确报错。
		startupStage("index: disabled by configuration (no inverted index; trees are still built)")
		if err := s.reloadTreesOnly(); err != nil {
			// 与开启索引的路径一致：New 已经成功了，不能在这里返回错误。
			// 但也不能静默——树建不起来时 ls/log/WebUI 会空，
			// 而那和「库是空的」看起来一模一样。
			s.logf("tree scan failed with index disabled: %v", err)
			// 挂一个空快照，保证并发读 idxNow() 不会 panic
			s.treesPtr.Store(&treeSet{trees: nil, idx: index.New()})
		}
	}

	// 后台预热正文缓存。
	//
	// 要防的具体故障（3060 hub 实测）：快照恢复出的 Block 只有元数据，
	// Body 为空。重启后第一次全库 grep 必须从磁盘重新解压 38,183 个 Git
	// 对象——在 Windows 上实测 79.8 秒，而第二次只要 232ms。也就是说
	// 用户等的那 79 秒纯粹是「缓存还没热」，不是检索本身贵。
	//
	// 把它挪到后台：服务立刻可用，读盘在后台慢慢做完。期间用户请求
	// 仍能正常工作（只是那一部分要走磁盘），预热完成后全部命中内存。

	// 语义向量侧与 BM25 平行异步启动。
	// 缺失模型配置时静默跳过，不会阻碍服务正常启动。
	s.loadMasterKeys()
	s.initSemantic()
	startupStage("semantic init returned")

	// 词关联图（联想层）。放在语义之后：它的语义边要用向量索引，
	// 而 initSemantic 完成后 vectorIndexNow 才可能拿到东西。
	// 配置驱动实例才装配；库用户直接构造 Config 时保持关闭。
	if f := s.cfgFilePtr.Load(); f != nil && f.Index.WordGraph.Enabled {
		if err := s.EnableWordGraph(f.Index.WordGraph); err != nil {
			// 配错了不该拖垮服务：联想层是增强功能，缺了它 recall
			// 只是不返回邻居词，核心功能不受影响。
			s.logf("wordgraph: disabled: %v", err)
		}
	}

	if s.UIRoutesEnabled() {
		if plain, created, berr := s.passwords.Bootstrap(os.Getenv("ZERO_MEMCP_UI_PASS")); berr != nil {
			s.logf("initialize WebUI password: %v", berr)
			return
		} else if created {
			s.cfg.UIBootstrapPassword = plain
		}
		if !s.passwords.Exists() {
			s.logf("WebUI is enabled but its password could not be initialized")
			return
		}
	}

	// 流式索引的队列与 worker：blob 落盘即可被索引，不必等下一轮全库扫描。
	//
	// 队列有界（投不进去就丢，绝不阻塞 put），worker 单 goroutine 串行消费。
	s.semantic.queue = make(chan string, liveQueueCap)
	s.semantic.closed = make(chan struct{})
	s.semantic.workerWG.Add(1)
	go s.runLiveIndexer()

}

// Reload 读出所有裸仓库的当前分支并重建树（开启索引时兼重建倒排索引）。
//
// 存储层完全是 Git 裸仓库：
//   - 项目 = <data>/repos/<name>.git，配一个就有，想加几个加几个
//   - 树来自每个项目的当前分支 refs/heads/<defaultBranch>
//   - 规则与内容的分野写在 tree entry 的 mode 里（100755 = 规则，100644 = 内容）
//
// 这里没有「身份」这个概念：分支名只是这份记忆的版本线。
func (s *Server) Reload() error {
	if !s.indexEnabled {
		return s.reloadTreesOnly()
	}
	// 优雅热重载：先试着重新解析配置文件。
	//
	// 黄金规则（用户指定的）：reload 语法失败或校验不通过时，
	// 绝对不能覆盖内存里正在生效的旧配置！
	// 不崩溃、不降级，把错误记入警告日志，保留旧表继续工作。
	// 只有当新文件完整解析成功、校验无误之后，才原子替换指针。
	if s.cfg.ConfigFile != "" {
		if newFile, err := config.Load(s.cfg.ConfigFile); err != nil {
			s.logf("warning: reload failed to re-parse config (keeping the existing config): %v", err)
		} else {
			s.cfgFilePtr.Store(newFile)
			s.cfgLookup.Store(newFile.Build())
			rems := newFile.Remotes
			s.remotes.Store(&rems)
		}
	}

	defaultBranch := s.defaultBranch

	// 进度状态：索引是动态过程，调用方要能看见它走到哪一步。
	//
	// 为什么必须可见：半份索引的危险不在结果少，而在结果少得**没有区别**。
	// 用户问「有没有提过 X」拿到空结果，于是得出「没有」这个错误结论——
	// 这类静默失效污染的是结论本身。
	buildStart := time.Now()
	s.setIndexProgress(indexProgress{Phase: "scanning", StartedAt: buildStart})

	startupStage("reload: scanning repositories")

	// 水位必须记「扫描开始时看到的那批 head」，不是扫描结束后重新读一遍的。
	//
	// 差别就是竞态本身：扫描要几十秒，期间一次 put / 外部 push 完全落得
	// 进来。结尾重读会把那个新 head 记成「已看过」——而它的内容是从
	// 旧快照建的树，根本没进内存树。于是下一轮比对看不出差异，那条分支
	// 就一直隐形：read 读得到（走 git），ls / log / grep 看不见（走树），
	// 且不报任何错。
	//
	// 记旧 head 的后果是下一轮 checkExternalUpdates 会看出推进并重刷它，
	// 那正是它该做的事。
	headsAtScanStart := s.treeHeadsSnapshot()
	gensAtScanStart := s.branchGenSnapshot()

	// 快速路径：先试索引快照。
	//
	// 冷启动实测 33 秒（扫描 23s + 分词 9s），而这两件事的结果是确定的：
	// 同一份仓库内容分出来就是同一份倒排表。每次发版都重算，等于让
	// 用户为「我们换了二进制」付 33 秒不可用。
	//
	// 快照的边界必须守住：
	//   - 头部对不上（格式变了 / 写了一半）→ 整份丢弃，全量重建
	//   - 某个分支 head 变了 → 只重建那一条（走已有的增量路径）
	//   - 全部一致 → 直接用
	// 快照是优化，全量重建仍是正确性保底。
	if s.tryLoadIndexSnapshot(defaultBranch) {
		startupStage("reload: loaded index from snapshot")
		docs := int64(s.idxNow().Docs())
		s.setIndexProgress(indexProgress{
			Phase: "ready", Done: docs, Total: docs,
			StartedAt: buildStart, FinishedAt: time.Now(),
		})
		s.recordScannedHeads(headsAtScanStart, nil)
		return nil
	}

	trees, err := s.loadGitTrees(defaultBranch)
	if err != nil {
		return err
	}
	blocks := 0
	for _, t := range trees {
		blocks += len(t.Blocks)
	}
	startupStage("reload: %d trees, %d blocks scanned", len(trees), blocks)

	// 冷建期间索引是空的，但**不能**就这么发布出去：查不到东西与
	// 「库里没有」在调用方看来是同一件事，而后者是错误结论。
	//
	// 所以这里发布的是「树 + 空索引」，而 status 的 phase 明写
	// scanning/building——调用方能区分「还没建完」和「确实没有」。
	// 建完之后一次换成完整的盘上索引。
	idx := index.New()
	s.publishScannedTrees(trees, idx, headsAtScanStart, gensAtScanStart)

	// 待索引的块数：只数参与索引的分支（[index] include/exclude）。
	// 这个数是进度的分母，也是「有多少内容没进检索」的唯一依据。
	var totalBlocks int64
	for _, t := range trees {
		if !s.branchIndexed(t.Project, t.Branch) {
			continue
		}
		totalBlocks += int64(t.CountIndexable())
	}
	s.setIndexProgress(indexProgress{
		Phase: "building", Total: totalBlocks, StartedAt: buildStart,
	})

	// 分段计时：readBlock（读盘/缓存）与 AddWithTime（分词）是两件
	// 完全不同的事，混在一起看就只知道「慢」而不知道慢在哪。
	var readNS, tokenizeNS time.Duration
	var batchDocs []index.BatchDoc
	var indexed int64
	var diskErr error

	// 盘上建索引：分词结果直接写成 zmb2，全程不进 Go 堆。
	//
	// # 为什么冷建不再走内存索引
	//
	// 早先是「边建边搜」：每 1024 篇 AddBatch 一次，读侧立刻能搜到已建
	// 好的部分。代价是建索引期间那份内存索引就是整个语料——实测
	// 140753 篇时 2058 MB（3578 万条倒排 + 5944 万 token），而它存在的
	// 唯一理由是「建到一半也能搜」。
	//
	// 那是一份**过渡态**：建完之后它被写成 zmb2、挂成 mmap 基座，
	// 于是同样这份数据在内存里留 2 GB，在磁盘上只占 344 MB（Windows
	// 上 550 MB）。为了「建索引那几分钟能搜到一部分」付 2 GB 峰值，
	// 在手机上就是不启动。
	//
	// 所以冷建只走盘上：期间索引是空的（status 的 phase 明写
	// building，不是静默返回空结果），建完一次性挂上。
	//
	// 没有数据目录就没有临时目录，也就没有地方放建到一半的段文件。
	//
	// 这不是可以「顺手走内存建」的情形：内存建正是本轮要消除的东西
	// （140753 篇实测 2058 MB），而且它的产物最终还是要写成同一个
	// 快照文件——路径上唯一的区别是要不要先把 2 GB 装进堆。
	// 早先这里留了一个 ZERO_MEMCP_NO_DISK_BUILD 开关，只能得到
	// 两种结果：diskb 为 nil 时 flush 里 nil panic，或者绕过盘上建
	// 之后把空索引标成 ready——后者更糟，查询会把「没建」读成「没有」。
	diskDir := s.indexSnapshotDir()
	if diskDir == "" {
		return errors.New("index build needs a data dir: set [server] data, or -data")
	}
	diskb, dbErr := index.NewDiskBuilder(diskDir)
	if dbErr != nil {
		return fmt.Errorf("index build needs a temp dir in %q: %w", diskDir, dbErr)
	}
	// 边读边建：每攒够一批就当场分词并推进进度。
	//
	// 攒批的作用是让进度可见（1024 篇一次），以及把常驻内存压在
	// 「一批正文」——分词结果本身立刻进溢出文件，不攒在内存里。
	const buildChunk = 1024
	flush := func(force bool) {
		for len(batchDocs) >= buildChunk || (force && len(batchDocs) > 0) {
			n := buildChunk
			if n > len(batchDocs) {
				n = len(batchDocs)
			}
			tk0 := time.Now()
			// 全部进盘上 builder：分词结果直接落溢出文件，不进 Go 堆。
			//
			// 这是「重建峰值 2058 MB」与「约 50 MB」的分界——那 2058 MB
			// 里没有一项会被查询读到，它们只是写盘的中间态。
			for _, bd := range batchDocs[:n] {
				if err := diskb.Add(bd.Addr, bd.Text, bd.ModTime); err != nil {
					// 盘上建失败（磁盘满/权限）就整体失败，不回退内存建：
					// 回退意味着峰值又回到 2 GB，而那正是要消除的东西。
					diskErr = fmt.Errorf("disk build: %w", err)
					diskb.Abort()
					diskb = nil
					return
				}
			}
			tokenizeNS += time.Since(tk0)
			batchDocs = batchDocs[n:]
			indexed += int64(n)
			s.setIndexProgress(indexProgress{
				Phase: "building", Done: indexed, Total: totalBlocks,
				StartedAt: buildStart,
			})
		}
	}

	for _, t := range trees {
		indexThisBranch := s.branchIndexed(t.Project, t.Branch)
		if !indexThisBranch {
			startupStage("reload: %s@%s NOT indexed ([index] include/exclude)", t.Project, t.Branch)
		}
		startupStage("reload: indexing %s@%s (%d blocks)", t.Project, t.Branch, len(t.Blocks))
		for _, b := range t.Indexable() {
			isSkill := isSkillPath(b.Path)
			// 被排除的分支只看 SKILL.md（策略需要），绝不解压它的几万篇正文——
			// 否则一次 Reload 还是把整棵大分支的 Git 对象解压一遍并塞进缓存。
			if !indexThisBranch && !isSkill {
				continue
			}
			tr0 := time.Now()
			data, err := s.readBlock(b)
			readNS += time.Since(tr0)
			if err != nil {
				return fmt.Errorf("read %s: %w", b.Addr(), err)
			}
			if isSkill {
				s.policies.Store(t.Project, manifest.Parse(t.Project, data))
			}
			if !indexThisBranch {
				continue
			}
			stamp := b.Time
			if at := sliceAtTime(string(data), b.Path); at > 0 {
				stamp = at
			}
			batchDocs = append(batchDocs, index.BatchDoc{
				Addr:    b.ID(),
				Text:    string(data),
				ModTime: stamp,
			})
			// 满一批就当场建：这样「索引到一半也能用」是真的——
			// 前 1024 块建完就已经能被 recall 搜到，而不是等全库
			// 扫完再一口气分词。顺带把内存峰值从「全库正文」压到
			// 「最多一批正文」。
			flush(false)
		}
	}
	// 收尾：把最后不满一批的余量也建进去。
	flush(true)
	if diskErr != nil {
		s.setIndexProgress(indexProgress{
			Phase: "failed", Err: diskErr.Error(),
			StartedAt: buildStart, FinishedAt: time.Now(),
		})
		return diskErr
	}

	// 索引建完，Block.Body 这个「扫描期缓存」就该扔掉。
	//
	// 它只在「扫描 → 索引」这段窗口里有价值（省掉一次重复读盘）。
	// 留着它的代价是整库正文常驻内存——24,000 块 × 平均几 KB，
	// 而真正需要正文的时候走 Read() 就行，那是按需的。
	//
	// **必须造副本，不能原地清**：树早就 publishTrees 发布出去了
	// （为了让进程第一秒就能 ls/read），读者此刻正拿着同一批 *Tree
	// 在遍历 Blocks。原地写 Body 就是 data race —— -race 实测抓到
	// 读端在 Tree.Find 里读到正在被写的 Block。
	//
	// 造副本的代价是复制一批 struct（不含正文，正文刚被丢掉），
	// 换来的是「已发布的东西不再变动」这条不变式。
	slim := make([]*memory.Tree, len(trees))
	for i, t := range trees {
		nt := &memory.Tree{Project: t.Project, Branch: t.Branch, Blocks: make([]memory.Block, len(t.Blocks))}
		copy(nt.Blocks, t.Blocks)
		for j := range nt.Blocks {
			nt.Blocks[j].Body = nil
		}
		slim[i] = nt
	}

	// 盘上建的那份成品挂上基座。这是整个冷建里唯一一次「索引可用」。
	//
	// # 失败时为什么返回错误而不是硬撑
	//
	// 冷建全程不进内存索引，所以失败时没有内存索引可以回退。返回错误
	// 让调用方把 phase 标成 failed——服务照常跑（ls/log/read/put 走
	// git，不依赖倒排），而 status 会明写 failed 与原因。
	//
	// **不能**返回成功：那会留下一份空索引，查询拿到空结果就得出
	// 「库里没有」这个错误结论。空与错在调用方看来是同一件事，
	// 而后者污染的是结论本身。
	//
	// 重试由维护环负责：分支推进时 refreshBranches 走增量路径，
	// 或者下一次 Reload（配置变更、分支消失）重新走这条冷建。
	{
		dataName := index.NextDataFileName()
		dataPath := index.SnapshotPathFor(diskDir, dataName)
		dd, dt, dsz, derr := diskb.Finish(dataPath)
		if derr != nil {
			s.setIndexProgress(indexProgress{
				Phase: "failed", Err: derr.Error(),
				StartedAt: buildStart, FinishedAt: time.Now(),
			})
			return fmt.Errorf("disk build: %w", derr)
		}
		if dd != int(indexed) {
			// 数量对不上说明中途丢过文档（磁盘满、权限、临时文件被清）。
			// 用一份少东西的快照顶替，等于让部分记忆静默地永远搜不到。
			os.Remove(dataPath)
			s.setIndexProgress(indexProgress{
				Phase: "failed", Err: fmt.Sprintf("disk build covered %d of %d docs", dd, indexed),
				StartedAt: buildStart, FinishedAt: time.Now(),
			})
			return fmt.Errorf("disk build covered %d of %d docs", dd, indexed)
		}
		{
			// 盘上建的情况下 idx 的 mem 层只有「建索引期间并发写进来的
			// 那几篇」——历史全量在 dataPath 里。所以直接把 dataPath
			// 挂成基座，mem 层原样保留：那几篇正是还没进快照的新内容，
			// 丢了就查不到。
			bd, bt, aerr := idx.AttachBase(dataPath)
			if aerr != nil {
				os.Remove(dataPath)
				s.setIndexProgress(indexProgress{
					Phase: "failed", Err: aerr.Error(),
					StartedAt: buildStart, FinishedAt: time.Now(),
				})
				return fmt.Errorf("disk build: attach: %w", aerr)
			}
			{
				// 头部必须跟着写：它是「这份快照可用」的唯一凭据。
				// 不写的话下次启动找不到快照，又把整库重建一遍——
				// 冷建省下的 2 GB 就白省了。
				//
				// heads 从仓库现读，不用内存里那份：内存里的 head 是
				// 「上次刷新时」的，而快照必须精确记录它对应哪个 commit。
				heads := make(map[string]string, 16)
				for _, t := range slim {
					key := treeHeadKey(t.Project, t.Branch)
					repo, rerr := s.projects.Get(t.Project)
					if rerr != nil {
						continue
					}
					if sha, rerr := repo.Resolve(t.Branch); rerr == nil && sha != "" {
						heads[key] = sha
					}
				}
				treeSnaps := make([]index.TreeSnapshot, 0, len(slim))
				for _, t := range slim {
					bs := make([]index.BlockSnapshot, len(t.Blocks))
					for i, b := range t.Blocks {
						bs[i] = index.BlockSnapshot{
							Path: b.Path, Size: b.Size, Time: b.Time,
							Rule: b.Rule, Hidden: b.Hidden, Hash: b.Hash, Layer: b.Layer,
						}
					}
					treeSnaps = append(treeSnaps, index.TreeSnapshot{
						Project: t.Project, Branch: t.Branch, Blocks: bs,
					})
				}
				if terr := index.SaveTrees(diskDir, treeSnaps); terr != nil {
					s.logf("disk build: tree snapshot failed (%v)", terr)
				}
				hdr := &index.SnapshotHeader{
					Heads: heads, Docs: dd, Terms: dt,
					TreeFile:   "index-trees.gob",
					DataFile:   dataName,
					IndexScope: s.indexScopeFingerprint(),
				}
				if herr := index.SaveSnapshot(diskDir, hdr, nil); herr != nil {
					s.logf("disk build: header save failed (%v); next start will rebuild", herr)
				} else {
					fp := fingerprintOf(hdr, treeSnaps).withMem(0)
					s.lastSnapFP.Store(&fp)
				}
				startupStage("reload: disk build wrote %d docs / %d terms (%d MB), in-memory index dropped (base %d/%d)",
					dd, dt, dsz>>20, bd, bt)
			}
		}
	}

	s.publishScannedTrees(slim, idx, headsAtScanStart, gensAtScanStart)
	s.setIndexProgress(indexProgress{
		Phase: "ready", Done: indexed, Total: totalBlocks,
		StartedAt: buildStart, FinishedAt: time.Now(),
	})
	startupStage("reload: index built (read %.1fs, tokenize %.1fs, %d blocks indexed)",
		readNS.Seconds(), tokenizeNS.Seconds(), indexed)

	// 更新观察水位：让下一次 checkExternalUpdates 有比对基准。
	//
	// 用的是扫描开始那一刻的 head（见上），所以扫描期间推进的分支会
	// 在下一轮被看成「动过」并重刷——那是正确的补偿，不是多余的工作。
	s.recordScannedHeads(headsAtScanStart, nil)

	// 扫描期间的写入必须在这里补一遍：上面发布的树是 t0 的快照，
	// 而 t0 之后写进来的内容已经发布过树、也被这行覆盖掉了。
	s.reconcileAfterScan()
	return nil
}

// reloadTreesOnly 在索引关闭时只建树，不建倒排表。
//
// 树回答的是「库里有哪些文件」——来自 Git 的 List，ls / log / WebUI
// 目录树 / identity 注入全读它，与倒排表无关。早先 Reload 在
// !indexEnabled 时直接发布一棵空树，于是关掉索引的实例在 WebUI 里
// 什么都看不见；而 read 照样能读（它走 git）——两件事对不上时，
// 人会得出「库是空的」这个错误结论。真正需要倒排表的只有
// recall / grep / search，那三个动词已经各自明确报错。
//
// 为什么连内存树都建：树里只有元数据（路径、大小、时间、blob OID）
// 与每块一份 Read 闭包，不装正文、不建倒排。51k 路径的实测代价是
// 启动时多几十秒，而不是 backup-node 那种 1.5 GiB。
func (s *Server) reloadTreesOnly() error {
	startupStage("reload: index disabled, building trees only")
	headsAtScanStart := s.treeHeadsSnapshot()
	gensAtScanStart := s.branchGenSnapshot()
	trees, err := s.loadGitTrees(s.defaultBranch)
	if err != nil {
		return err
	}
	s.loadPoliciesFromTrees(trees)
	s.publishScannedTrees(trees, index.New(), headsAtScanStart, gensAtScanStart)
	s.recordScannedHeads(headsAtScanStart, nil)
	s.reconcileAfterScan()
	startupStage("reload: %d tree(s) built (no index)", len(trees))
	return nil
}

// loadPoliciesFromTrees 从树里的 SKILL.md 装载策略。
//
// 策略决定「写到哪里」「注入哪些规则」，与倒排表无关：索引关闭的实例
// 照样要它，否则 put 找不到流水归宿、identity 也拿不到 inject 声明。
func (s *Server) loadPoliciesFromTrees(trees []*memory.Tree) {
	for _, t := range trees {
		s.reloadPoliciesFromTree(t)
	}
}

// publishScannedTrees 发布一份「全量扫描的结果」，但**不动扫描期间被写过的分支**。
//
// 为什么需要：扫描要几十秒（96k 路径），而服务从第一秒就在接请求。
// 期间的每一次 put 都已经由写路径发布过正确的树；扫描结果是 t0 的快照，
// 直接整体替换等于把那些写入从树里抹掉——内容还在 git 里（read 读得到），
// 但 ls / log / grep 看不见，且不报错。
//
// 判据是「扫描期间动过」，两份：
//   - 写入侧发布代数变了（写路径每发布一次 +1）——这是**直接**判据，
//     不依赖 git 状态在某一瞬间长什么样；
//   - head 与扫描起点不同（外部 push）。
//
// 动过的分支保留已发布的那份，交给紧随其后的 reconcileAfterScan 重扫
// 对齐；没动过的分支用扫描结果（它比内存里那份更权威）。
//
// 扫描结果里没有、但搞扫描期间新建的分支同样要留住——它只存在于写入侧
// 发布的那份树里。
func (s *Server) publishScannedTrees(scanned []*memory.Tree, idx *index.Index, headsAtStart map[string]branchHead, gensAtStart map[string]uint64) {
	// 「判断谁被动过」与「替换树列表」必须原子：中间插进一次写入的发布，
	// 这次替换就会带着旧基线把它盖掉——那正是要防的那种丢失。
	s.mutateTrees("", "", func(cur *treeSet) *treeSet {
		var curTrees []*memory.Tree
		if cur != nil {
			curTrees = cur.trees
		}
		touched := s.branchesTouchedSince(headsAtStart, gensAtStart)
		if len(touched) == 0 {
			return &treeSet{trees: scanned, idx: idx}
		}
		kept := make(map[string]*memory.Tree, len(curTrees))
		for _, t := range curTrees {
			kept[treeHeadKey(t.Project, t.Branch)] = t
		}
		out := make([]*memory.Tree, 0, len(scanned)+len(touched))
		seen := make(map[string]bool, len(scanned))
		for _, t := range scanned {
			key := treeHeadKey(t.Project, t.Branch)
			seen[key] = true
			if touched[key] {
				if live, ok := kept[key]; ok {
					out = append(out, live)
					continue
				}
			}
			out = append(out, t)
		}
		for key, t := range kept {
			if !seen[key] && touched[key] {
				out = append(out, t)
			}
		}
		return &treeSet{trees: out, idx: idx}
	})
}

// branchesTouchedSince 列出「扫描期间被动过」的分支。
func (s *Server) branchesTouchedSince(start map[string]branchHead, gensAtStart map[string]uint64) map[string]bool {
	out := map[string]bool{}
	for key, g := range s.branchGenSnapshot() {
		if old, ok := gensAtStart[key]; !ok || old != g {
			out[key] = true
		}
	}
	for key, head := range s.treeHeadsSnapshot() {
		if old, ok := start[key]; !ok || old.Commit != head.Commit {
			out[key] = true
		}
	}
	return out
}

// branchGen 是「写入侧发布过多少次这一条分支的树」的计数器。
//
// 存在的理由：全量扫描与写入并发，判断「扫描结果还能不能用」不能靠
// 某一瞬间的 git 状态（待折叠改动的可见时机、head 的读取时机都在变），
// 只能靠一个写入侧自己维护的事实。扫描开始记一次，发布前再记一次，
// 变了就说明这条分支的树已经被写入侧改过——扫描结果对它已经过时。
func (s *Server) bumpBranchGen(project, branch string) {
	v, _ := s.branchGen.LoadOrStore(treeHeadKey(project, branch), new(atomic.Uint64))
	v.(*atomic.Uint64).Add(1)
}

// branchGenSnapshot 取每条分支当前代数的副本。
func (s *Server) branchGenSnapshot() map[string]uint64 {
	out := map[string]uint64{}
	s.branchGen.Range(func(k, v any) bool {
		if key, ok := k.(string); ok {
			out[key] = v.(*atomic.Uint64).Load()
		}
		return true
	})
	return out
}

// reconcileAfterScan 补偿「扫描期间发生的写入」。
//
// 后台构建有个新窗口：扫描从 t0 开始，而服务从 t0 就在接请求。若这期间
// 有 put / sync 落到某条分支，发布出去的树是 t0 之前的快照——新内容会
// 出现在索引里（写路径自己 AddWithTime）但不在树里，ls / log 就看不到它。
//
// 判据用工作层：有未折叠改动的分支才可能有这个偏差，重扫它一次即可。
// 它适用于每一条全量路径（同步与异步都是同一个 Reload），不只是启动。
// 已折叠的写入必然已经进了 git 头，而扫描读的就是 git 头——
// 那种情况最多差一个 commit 的时间窗，且下一次 checkExternalUpdates
// 会按 head movement 自动追平。
func (s *Server) reconcileAfterScan() {
	// 判据取「仓库里哪条分支有待折叠改动」，而不是「已经发布的树里有
	// 哪条分支」。早先遍历树列表，漏掉的是最该补的那种：
	// 扫描期间**新建**的分支——比如扫描开始时那条分支还不存在，期间的
	// 一次 put 建出了它，于是扫描快照里没有它的树，publishTrees 一并
	// 把它盖掉，而这里又只看得见已发布的树，谁都不会再看它一眼。
	// 症状是写成功、搜得到（写路径自己加过索引），但 ls / log / 树里
	// 永远没有它，直到下一次整库重扫——静默，且只丢一部分内容。
	for _, proj := range s.projects.Names() {
		repo, err := s.projects.Get(proj)
		if err != nil {
			continue
		}
		for _, br := range repo.PendingRefs() {
			if err := s.refreshBranch(proj, br); err != nil {
				s.logf("post-scan reconcile %s@%s: %v", proj, br, err)
			}
		}
	}
}

// DescribeProjects 返回一句话的项目概览，供启动日志用。
//
// 用配置声明的集合，不用磁盘扫描：启动瞬间仓库可能一个都还没建，
// 但配置里已经声明了项目——打印「无项目」会让人以为配置没生效。
func (s *Server) DescribeProjects() string {
	projs := s.declaredProjects()
	if len(projs) == 0 {
		return "(no projects)"
	}
	return fmt.Sprintf("projects %s (%s)", strings.Join(projs, " "), s.defaultBranch)
}

// Start 按配置里的每个 [[listen]] 块分别起一个监听器。
//
// 每个端口有自己的策略（允许哪些动词、是否强制 token、端口级挂载表）。
// 权限边界落在端口上而不是代码里的 if：
// 一个端口没配写动词，它的路由里就没有写代码可走。
func (s *Server) Start() error {
	// Start 只在真正启动维护循环时重建这个通道。
	// 用 mutex 保护：Start 可能在 goroutine 里跑，Close 同时在等它。
	if s.maintainStarted.CompareAndSwap(false, true) {
		s.maintainDone = make(chan struct{})
		go s.maintain(s.maintainDone)
		// 后台对等同步与 maintain 同生命周期：它依赖提交先发生
		//（工作层未折叠时 syncOnce 会跳过），两者必须一起跑。
		cf := s.cfgFilePtr.Load()
		disabled := cf != nil && cf.Sync.Disabled
		if !disabled {
			s.startSyncLoop()
		}
		s.startPatrol(3 * time.Minute)
	}

	blocks := s.listens
	if len(blocks) == 0 {
		// 单端口模式恒开管理面。
		//
		// 这是唯一一个不需要「用户去改配置」的入口：容器里、npm-wrapper 后面
		// 都拿不到命令行，配置写错一行就永久锁死。所以默认必须有管理面，
		// 想隔离它的人可以显式写 [[listen]] 把 webui 放到专用回环端口。
		blocks = []ListenBlock{{Addr: s.cfg.Listen, Allow: []string{"*"}, WebUI: true}}
	}

	var servers []*http.Server
	for i, blk := range blocks {
		var ln net.Listener
		if i < len(s.claimed) {
			// 已经占住了（New 里绑的）。不再绑一次：那会失败。
			ln = s.claimed[i]
		} else {
			var err error
			ln, err = net.Listen("tcp", blk.Addr)
			if err != nil {
				// 先关掉已经起来的，避免半个服务在跑
				for _, srv := range servers {
					_ = srv.Close()
				}
				return portClaimError(s.cfg.DataDir, blk.Addr, err)
			}
		}
		if len(servers) == 0 {
			s.setListener(ln)
		}
		srv := &http.Server{Handler: s.muxFor(blk)}
		servers = append(servers, srv)
		go func(srv *http.Server, ln net.Listener, blk ListenBlock) {
			var err error
			if blk.TLSCert != "" && blk.TLSKey != "" {
				err = srv.ServeTLS(ln, blk.TLSCert, blk.TLSKey)
			} else {
				err = srv.Serve(ln)
			}
			if err != nil && err != http.ErrServerClosed {
				s.logf("server on port %s stopped: %v", blk.Addr, err)
			}
		}(srv, ln, blk)
	}

	cur := s.loadNet()
	s.netState.Store(&netSnapshot{listener: cur.listener, servers: servers})
	// 阻塞直到 Close
	<-s.done
	return nil
}

// muxFor 为一个监听端口构建路由。
func (s *Server) muxFor(blk ListenBlock) http.Handler {
	mux := http.NewServeMux()
	// 管理面只在显式声明 webui 的端口上注册。
	//
	// 没开的端口上这些路径根本不存在（404），而不是「存在但拒绝」。
	// 结构性不存在比判断更可靠：它连「这里有个管理台」都不告诉人。
	if blk.WebUI {
		s.uiMux(mux)
		mux.HandleFunc("/", s.handleIndex)
		mux.HandleFunc("/api", s.handleUIAPICompat)
	}
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/identity", s.handleIdentity)
	mux.HandleFunc("/projects", s.handleProjects)
	mux.HandleFunc("/recall", s.handleRecall)
	mux.HandleFunc("/mcp", s.handleMCP)
	mux.HandleFunc("/repos/", s.handleGitHTTP)
	// 命令流同步端点：跨机器一致性的主通道。
	mux.HandleFunc("/sync/ops/pull", s.handleOpPull)
	mux.HandleFunc("/sync/ops/push", s.handleOpPush)
	// 旧的工作层快照端点保留：blob 按需取/推仍然用它，
	// 命令流只搬「树的事实」，对象搬运复用同一套验真规则。
	mux.HandleFunc("/sync/work/pull", s.handleWorkPull)
	mux.HandleFunc("/sync/work/blob", s.handleWorkBlob)
	mux.HandleFunc("/sync/work/blob/put", s.handleWorkPutBlob)
	mux.HandleFunc("/sync/work/push", s.handleWorkPush)
	return &portPolicy{blk: blk, next: mux}
}

// handleUIAPICompat 让旧面板的 /api?action=... 走管理面鉴权。
//
// 为什么必须换掉：早先 /api 用的是通用 authenticate()，
// 而那条路径在本机且未强制鉴权时会降级成 root——
// 于是同机任何进程不带凭证就能通过 /api?action=read 读走全部正文。
// 面板属于管理面，判据只能是会话。
func (s *Server) handleUIAPICompat(w http.ResponseWriter, r *http.Request) {
	if !s.uiAuthGuard(w, r, false) {
		return
	}
	s.handleAPIAsUI(w, r)
}

// portPolicy 是端口级策略中间件。
type portPolicy struct {
	blk  ListenBlock
	next http.Handler
}

func (p *portPolicy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// HTTP Git 端点：读与写分别要 allow 里显式声明。
	// 推送入口默认关闭——多一个能写东西的入口就是多一处要守的边界。
	if strings.HasPrefix(r.URL.Path, "/repos/") {
		readOK := p.allows("git-upload-pack")
		pushOK := p.allows("git-receive-pack")
		if !readOK && !pushOK {
			http.Error(w, "HTTP Git is not enabled on this port", http.StatusForbidden)
			return
		}
		if strings.Contains(r.URL.Path, "git-receive-pack") || r.URL.Query().Get("service") == "git-receive-pack" {
			if !pushOK {
				http.Error(w, "git-receive-pack is not enabled on this port (push is disabled by default)", http.StatusForbidden)
				return
			}
		} else if !readOK {
			http.Error(w, "fetch is not enabled on this port", http.StatusForbidden)
			return
		}
		p.next.ServeHTTP(w, r.WithContext(withPortPolicy(r.Context(), p.blk)))
		return
	}
	// 其余路径（含 MCP）：把端口策略挂进 context，供动词层读取
	p.next.ServeHTTP(w, r.WithContext(withPortPolicy(r.Context(), p.blk)))
}

// allows 报告本端口是否允许某个能力。
func (p *portPolicy) allows(name string) bool {
	return allowedOnPort(p.blk, name)
}

// Close 停止全部监听器。
//
// 幂等：第二次及以后的调用直接返回。
//
// 为什么必须幂等（实测于 2026-11-21）：第一版只把「关闭 done 频道」
// 包在 sync.Once 里，其余步骤每次都跑。于是第二次 Close 会**再存一次
// 索引快照**，而此时树集已因首次 Close 拆过，存下去的是陈旧/不完整的
// 快照——它随后覆盖掉第一次存的那份正确快照，下次启动就吃旧的。
// 触发条件在生产上真实存在：信号处理与 defer 会各调一次。
func (s *Server) Close() error {
	first := false
	s.doneOnce.Do(func() {
		close(s.done)
		first = true
	})
	if !first {
		return nil
	}
	// 先停流式索引 worker：它还会读仓库，必须赶在仓库关闭之前收尾。
	s.stopLiveIndexer()
	// 同步水位先落盘：后面会停同步循环与仓库，那时位点已经不再变化。
	if err := s.saveOpSyncState(); err != nil {
		s.logf("opsync state save on shutdown failed: %v", err)
	}
	// 退出前把索引快照落盘。正常发版（停旧进程 → 启新进程）就靠它
	// 把「下次启动 33 秒」变成「下次启动读一个文件」。
	//
	// 放在最前面：后面的步骤会关维护循环和仓库，那时索引可能
	// 已经在拆，来不及做完一次 40MB 的写。
	//
	// 强制写：维护环靠指纹跳过「内容没变」的快照，而发版恰好
	// 是「停旧进程 → 启新进程」——那一次写入才是快照的主路径。
	if err := s.saveIndexSnapshotForced(true); err != nil {
		s.logf("index snapshot save on shutdown failed: %v", err)
	}
	// 邻居表刷盘。它记的是「算过的词的邻居」，丢了只是下次重算，
	// 但正常发版走的就是这条路径——不刷就等于每次发版都归零。
	if g := s.wordGraphNow(); g != nil {
		if err := g.CloseStore(); err != nil {
			s.logf("wordgraph store close failed: %v", err)
		}
	}
	// 停后台索引构建：它正在读仓库，必须在关仓库之前等它退出。
	//
	// 不等的话，Close 关掉仓库后它还会去 repo.Read，轻则报错重则 panic，
	// 而测试里表现为 TempDir 清理失败（"directory not empty"）。
	if s.indexBuildDone != nil {
		<-s.indexBuildDone
	}
	// 停语义索引的后台追平：它会读仓库，必须在关仓库之前停。
	s.stopSemanticMaintainer()
	// 停后台同步：它会 fetch/push，必须在关仓库之前停。
	s.syncState.runner.stopNow()
	srvs := s.loadNet().servers
	var lastErr error
	for _, srv := range srvs {
		if err := srv.Close(); err != nil {
			lastErr = err
		}
	}
	// 先等维护循环退出，再关仓库。
	//
	// 反过来的顺序（先关仓库）会让正在跑的 repo.Commit 撞上
	// 已关闭的写者：提交本身写的是 ref 和对象，不经过写队列，
	// 于是它会在一个逻辑上已关闭的仓库上继续写。
	// maintainDone 只在 CAS 成功的那一次 Start 里被赋值，
	// 且赋值发生在 Start 返回之前；Close 与 Start 的先后由 Done 频道协调，
	// 这里直接读即可（读不到就说明维护循环从没启动）。
	if done := s.maintainDone; done != nil {
		<-done
	}
	if s.projects != nil {
		if err := s.projects.Close(); err != nil && lastErr == nil {
			lastErr = err
		}
	}
	// Flush read-frequency state before releasing the listen port.
	//
	// weights writes lazily (500ms after the last read). Closing without
	// draining that timer drops the most recent reads, so a restart quietly
	// loses ranking signal that was already paid for by real reads.
	if s.weights != nil {
		if err := s.weights.Close(); err != nil && lastErr == nil {
			lastErr = err
		}
	}
	// 释放监听面要放在最后：仓库写者还没关完时放开端口，
	// 下一个进程就能在旧进程还在收尾时进来。
	// 已经在 Serve 的监听器由 srv.Close() 关；这里重复关一次是幂等的（错误忽略）。
	for _, ln := range s.claimed {
		_ = ln.Close()
	}
	return lastErr
}

// portClaimError 是「端口已被占」的报错。
//
// 这现在是实例互斥**唯一**的手段，所以报错必须回答两件事：
// 是不是另一个 zero-memcp（而不是机器上随便一个程序），以及我到底应该
// 停一个还是换一个数据目录。
func portClaimError(dataDir, addr string, err error) error {
	return fmt.Errorf("cannot listen on %s: %w\n"+
		"  another zero-memcp is most likely already running on this machine.\n"+
		"  if it serves %s, stop it first: two instances must not write one data directory.\n"+
		"  if you meant to run a second instance, give it its own data directory and its own port.",
		addr, err, dataDir)
}

// Addr 返回实际监听的地址。
//
// 用随机端口（:0）启动时，真实端口只有监听之后才知道，
// 所以要读 listener 而不是配置。
func (s *Server) Addr() string {
	if ln := s.getListener(); ln != nil {
		return ln.Addr().String()
	}
	return s.cfg.Listen
}

// handleIdentity 返回每轮要注入的身份块全文。
//
// 这是唯一一个"内容会进入系统提示"的接口，所以它只吐 inject: every_turn
// 且 x 位为真的块——没有 x 的内容是资料，不该变成规则。
func (s *Server) handleIdentity(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	caller, authErr := s.authenticate(r)
	if authErr != nil {
		w.Header().Set("WWW-Authenticate", `Bearer realm="zero-memcp"`)
		http.Error(w, authErr.Error(), http.StatusUnauthorized)
		return
	}

	// 注入哪些块完全由这张凭证决定：能力位 x 决定给不给规则，
	// 挂载表决定看得见哪些项目与分支。没有任何 query 参数能改变它。
	//
	// 这里曾经有过 ?profile=，它算出一个值再也没被用过——承诺在那儿，
	// 实现不在。身份是签发时的事，不是请求里的一件事。
	type block struct {
		Addr string `json:"addr"`
		Text string `json:"text"`
	}
	var blocks []block

	// 注入哪些块由 role 的 inject 列表决定。
	//
	// 早先它是凭证的 x 能力位。x 现在是「自动落盘」，两者已经无关：
	// 能不能让服务端替你选落点，跟能不能看见宪法是两件事。
	//
	// 没声明 role 的凭证（管理身份）不注入：它管实例，不干活，
	// 宪法是给干活的分身看的。
	// 落点：role 里写的那一条，调用方读回去当自己的簿记（"这一轮的记录
	// 落到哪棵树"）。服务端不替任何人选落点，也不认任何默认值——
	// 没写就是空，调用方自己决定（显式给目标，或者不落）。
	land := ""
	if r, ok := s.activeRole(caller); ok {
		land = r.Land
	}
	// 这个身份能声明哪些 role。`role ls` 是 root 的管理动词，受限凭证调不动
	// （实测：zero-chat 调它得到「global administration verbs require ...」），
	// 于是「我有哪些档案可用」在客户端就无从知道。放在这里是因为它本来就
	// 属于「这个身份是什么」——与 land、inject 同一件事。
	//
	// 只列**绑给这个身份**的：没绑的 role 声明了也会被拒，列出来等于骗人。
	usable := []string{}
	if s.roles != nil {
		for _, r := range s.roles.Roles() {
			for _, id := range r.BoundTo {
				if id == caller.Identity {
					usable = append(usable, r.Name)
					break
				}
			}
		}
	}
	// inject 在两条路径上都要有，形状一致。
	//
	// 早先只有「不给」那条分支带 inject，成功路径只有 blocks。于是
	// 「拿不到」有两种意思：inject=false（没 role）和「字段不存在」
	// （有 role 但一个文件夹都没匹配上）。调用方没法把它们区分开，
	// 只能靠看 blocks 是否为空来猜。
	//
	// 两个出口共用一份 map 构造：分开写就会像上次那样一边多一个字段。
	send := func(inject bool, blocks []block) {
		if blocks == nil {
			blocks = []block{}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"blocks": blocks, "inject": inject, "land": land, "roles": usable,
		})
	}

	if !s.callMayInject(caller) {
		send(false, nil)
		return
	}

	// 注入哪些块，只由 role 的 inject 列表决定。
	//
	// 判据是 role 里写下的 `proj[@branch[:sub]]`——那是人明确点名的
	// 文件夹。这里只做两件事：按它筛，然后读出正文。
	//
	// 早先这里多了一步「先替这个项目选一条分支」，并且选法是
	// 「有 main 就取 main，否则服务端默认分支，否则字典序第一个」。
	// 那是猜：仓库的分支如果叫 trunk / me / main.record，人格就永远
	// 注不进去，而且不报错——只是系统提示里少了那一段，模型于是
	// 不知道自己是谁，而没有任何一处日志说得清为什么。
	//
	// 分支是版本线，不是身份标签。要注入哪条分支上的哪个文件夹，
	// 只有配置的人知道，所以它写在 role 里，不由代码推。
	//
	// 同一个项目命中多条分支时不特殊处理：那是声明者自己写下的两条，
	// 不是代码替他放宽的。真要「一次只归属一个身份」，就在 role 里
	// 只写一条分支。
	for _, t := range s.treeList() {
		// 挂载表之外的仓库连「存在」都不该被看到
		if !caller.Mount.Visible(t.Project, t.Branch) {
			continue
		}
		for _, b := range t.Blocks {
			if !s.injectBlock(caller, b) {
				continue
			}
			if caller.Mount.ToVirtual(b.Project, b.Branch, b.Path) == "" {
				continue
			}
			data, err := s.readBlock(b)
			if err != nil {
				continue
			}
			// 地址翻成虚拟路径：chroot 之内看到的是自己的世界
			blocks = append(blocks, block{Addr: caller.Mount.ToVirtual(b.Project, b.Branch, b.Path), Text: string(data)})
		}
	}

	send(true, blocks)
}

// serverInfo 是 MCP 的 serverInfo 块。
//
// name 一定有；version 只有说得清时才带——「0.1.0」这种写死的占位符
// 和「0.1.0-dev」一样有害：客户端把它当事实记下来，而它不对应任何构建。
func serverInfo() map[string]any {
	m := map[string]any{"name": "zero-memcp", "local": true}
	if v := EffectiveVersion(); v != "" {
		m["version"] = v
	}
	return m
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	resp := map[string]any{
		"ok":      true,
		"service": "zero-memcp",
		"listen":  s.Addr(),
		// 鉴权姿态必须一眼可见，而且不带凭证也要看得见。
		//
		// 为什么放在探活里：这是唯一一个不需要凭证就能问的入口。
		// 排查「为什么本机能免证写」时，人应该在这儿看到答案，
		// 而不是去翻配置文件猜 enforce_auth 到底是什么。
		"auth": authPosture(s.Addr(), s.cfg.EnforceAuth),
	}
	// 版本只有说得清时才写。
	//
	// 早先这里无条件塞 Version，而它的默认值是 "0.1.0-dev"——源码构建
	// 出来的二进制于是对外自称 0.1.0-dev：既不是版本号，也不是「不知道」，
	// 排障时只会把人带偏。要求是「要么不写，要么写对」。
	if v := EffectiveVersion(); v != "" {
		resp["version"] = v
	}

	// 健康检查是未鉴权入口（探活要用它），所以它只说「我活着」。
	// 索引规模是跨项目的信息，只有携带凭证时才给。
	caller, authErr := s.authenticate(r)
	if authErr == nil {
		totalBlocks, injectBlocks, docs := 0, 0, 0
		for _, t := range s.treeList() {
			if !s.allowed(caller, t.Project, t.Branch, configBitRead) {
				continue
			}
			totalBlocks += len(t.Blocks)
			// 注入口径与 /identity 一致：按本次调用声明的 role 的 inject 列表算。
			for _, b := range t.Blocks {
				if s.injectBlock(caller, b) {
					injectBlocks++
				}
			}
			docs += t.CountIndexable()
		}
		resp["docs_indexed"] = docs
		// 词表规模是全局的：它不按项目切分，所以只给全命名空间的调用者。
		if caller.Mount.Empty() {
			resp["terms_indexed"] = s.idxNow().Terms()
		}
		resp["total_blocks"] = totalBlocks
		resp["inject_blocks"] = injectBlocks
	}

	// clock 是通知计数器，不是文档数。
	// 重启归零没关系——客户端看到读数比基线小，自己重新对齐。
	resp["clock"] = s.Clock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleProjects(w http.ResponseWriter, r *http.Request) {
	caller, authErr := s.authenticate(r)
	if authErr != nil {
		w.Header().Set("WWW-Authenticate", `Bearer realm="zero-memcp"`)
		http.Error(w, authErr.Error(), http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")

	type projItem struct {
		Name   string `json:"name"`
		Blocks int    `json:"blocks"`
		Rules  int    `json:"rules"`
	}
	var list []projItem
	for _, t := range s.treeList() {
		if !s.allowed(caller, t.Project, t.Branch, configBitRead) {
			continue
		}
		st := t.Stats()
		name := caller.Mount.ToVirtual(t.Project, t.Branch, "")
		if name == "" {
			name = t.Project
		}
		list = append(list, projItem{
			Name:   name,
			Blocks: st.Blocks,
			Rules:  st.Rules,
		})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"projects": list,
		"clock":    s.Clock(),
	})
}

// handleRecall 给插件热路径使用：POST 纯 JSON，毫秒级返回，不走 MCP 协议开销。
func (s *Server) handleRecall(w http.ResponseWriter, r *http.Request) {
	caller, authErr := s.authenticate(r)
	if authErr != nil {
		w.Header().Set("WWW-Authenticate", `Bearer realm="zero-memcp"`)
		http.Error(w, authErr.Error(), http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Text  string  `json:"text"`
		Limit int     `json:"limit"`
		Floor float64 `json:"floor"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if req.Limit <= 0 {
		req.Limit = 3
	}

	// 召回分两条路，每条路再按配置的 scope 拆成多张榜单。
	//
	// 词法路：一次全量打分拿到候选池，再按 scope 分派到各张榜单。
	// 池子要够大，否则名额在分派前就被文档最多的那一条吃光了——
	// 而那正是要解决的问题。
	lanes := s.recallLanesNow()
	// 每条 lane 自己的候选名额：4 倍 limit 是给权限过滤留余量
	// （受限凭证的 limit=3 会因前几条被过滤而返回空，看起来像「搜不到」）。
	perLane := req.Limit * 4
	pool := perLane * max(1, len(lanes))
	hits := s.idxNow().SearchCovered(req.Text, pool, req.Floor, config.DefaultMinCoverage, s.weightCount, nil)

	// 语义路：只走词法会让「说同一件事但用词不同」的内容检索不到。
	//
	// 实测（2026-12-10，8 问验证）：查一个专有名词，词法路只回命中该 token
	// 的三条，而真正在讲这件事的四十多条记录一条都不在——那批用的是同义
	// 说法，没有这个名字的 token。于是回答问题的人只看到零星几条，漏掉了
	// 最关键的整段事实。
	//
	// 融合用 RRF 按名次，不用分数：两路的尺度不可比（词法分数随语料规模漂，
	// 语义是余弦相似度）。双路命中自动叠加，这正是想要的形状。
	//
	// 分层用 rrf.Fuser.AddLayeredWeighted：名次在每条 scope 内部各自从 1 起，
	// 所以几十篇的知识层不必跟十几万篇的会话记录比名次。
	fuse := rrf.New[string]()
	quota := laneQuota(lanes, perLane)
	lexAddrs := make([]string, 0, len(hits))
	for _, h := range hits {
		lexAddrs = append(lexAddrs, h.Addr)
	}
	for i, addrs := range assignLanes(lanes, lexAddrs, quota) {
		fuse.AddWeighted(lanes[i].name, addrs, lanes[i].weight)
	}

	// 语义路也按 scope 分榜：同一套规则，否则两条路的分层形状不一样，
	// 融合出来的名次没法解释。
	semHits := s.semanticSearchAll(req.Text, s.tuningNow(caller).SemanticMinScore)
	semAddrs := make([]string, 0, len(semHits))
	for _, vh := range semHits {
		semAddrs = append(semAddrs, vh.ID)
	}
	semQuota := laneQuota(lanes, perLane)
	for i, addrs := range assignLanes(lanes, semAddrs, semQuota) {
		fuse.AddWeighted(lanes[i].name+"+semantic", addrs, lanes[i].weight)
	}

	// 词法命中保留原来的 Matched 供调用方审计。
	matchedOf := map[string][]index.Token{}
	for _, h := range hits {
		matchedOf[h.Addr] = h.Matched
	}
	ranked := fuse.Result(func(a, b string) bool { return a < b })

	type HitView struct {
		Addr    string   `json:"addr"`
		Score   float64  `json:"score"`
		Matched []string `json:"matched"`
		Lanes   []string `json:"lanes"`
	}
	view := make([]HitView, 0, req.Limit)
	for _, h := range ranked {
		if len(view) >= req.Limit {
			break
		}
		// 用命中那条自己的分支判权限，不能用 s.defaultBranch。
		//
		// 索引键是 project@branch/path，分支就在地址里。早先一律拿
		// s.defaultBranch（服务端默认分支）去判，后果是所有「不是默认分支」
		// 的命中在权限层被静默丢弃：受限身份把内容写进自己的分支，
		// read 读得到、log 看得到，recall 却永远无命中——不报错，
		// 只是搜不到，像一个不会说话的记忆库。
		proj, br, _, _ := memory.SplitID(h.Key)
		if proj == "" {
			proj = s.projectOfAddr(h.Key)
			br = s.defaultBranch
		}
		if !s.allowed(caller, proj, br, configBitRead) {
			continue
		}
		virt := s.addrToVirtual(h.Key, br, caller)
		if virt == "" {
			continue
		}
		matched := make([]string, len(matchedOf[h.Key]))
		for j, m := range matchedOf[h.Key] {
			matched[j] = string(m)
		}
		view = append(view, HitView{Addr: virt, Score: h.Score, Matched: matched, Lanes: fuse.Routes(h.Key)})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"hits": view})
}

var mcpIntegerID = regexp.MustCompile(`^-?[0-9]+$`)
var errUnknownMCPMethod = errors.New("unknown method")

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	// Reject admin sessions before authenticating.
	//
	// This has to run first, not only on the failure path: with a valid Bearer
	// present, authenticate() succeeds and a request carrying both credentials
	// would be served. The two channels are meant to be mutually exclusive, and
	// "Bearer wins" would make it impossible to tell whether a call came from
	// the agent credential or the human admin session.
	if uiForbiddenIfBearer(w, r) {
		return
	}
	caller, authErr := s.authenticate(r)
	if authErr != nil {
		w.Header().Set("WWW-Authenticate", `Bearer realm="zero-memcp"`)
		http.Error(w, authErr.Error(), http.StatusUnauthorized)
		return
	}

	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}

	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	// 用原始 JSON 回显 ID，避免大整数经 float64 舍入后无法关联请求。
	err = json.Unmarshal(body, &req)
	if err != nil || req.JSONRPC != "2.0" || req.Method == "" ||
		(len(req.ID) > 0 && req.ID[0] != '"' && !mcpIntegerID.Match(req.ID)) {
		code, message := -32600, "invalid request"
		var syntaxErr *json.SyntaxError
		if errors.As(err, &syntaxErr) {
			code, message = -32700, "parse error"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      nil,
			"error":   map[string]any{"code": code, "message": message},
		})
		return
	}
	// 当前没有需要处理的客户端通知。无 ID 的消息不能开启响应流。
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	// subscriptions/listen 是长请求：响应不是一条 JSON 而是一个事件流，
	// 必须在 dispatchMCP 之前分流（后者只会编码一个对象）。
	if req.Method == "subscriptions/listen" {
		s.serveSubscription(w, r, req.ID, req.Params, caller)
		return
	}

	result, err := s.dispatchMCP(r.Context(), req.Method, req.Params, caller)
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		// 失败的**种类**必须进协议，不能只进文案（issue #12）。
		//
		// 早先这里一律 -32603，于是「地址不存在」「这张凭证看不到这个分支」
		// 「参数写错了」「对端连不上」在协议层是同一种东西，调用方只能去
		// 解析 message。带种类的拒绝给出 -3200x 与 data.reason，措辞怎么改
		// 都不影响判断。
		code := -32603
		if errors.Is(err, errUnknownMCPMethod) {
			code = -32601
		}
		payload := map[string]any{"message": err.Error()}
		if ref := asRefusal(err); ref != nil {
			code = mcpCodeOf(ref.Kind)
			payload["message"] = ref.Detail
			data := map[string]any{"reason": string(ref.Kind)}
			for k, v := range ref.Data {
				data[k] = v
			}
			payload["data"] = data
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"error":   payloadWithCode(code, payload),
		})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      req.ID,
		"result":  result,
	})
}

// supportedProtocolVersions 是服务端真能接的协议版本。列的是 MCP 已发布的
// 修订版；客户端报的版本在里面就原样回显，不在就回落到 defaultProtocolVersion。
var supportedProtocolVersions = map[string]bool{
	"2025-11-25": true,
	"2025-06-18": true,
	"2025-03-26": true,
	"2024-11-05": true,
	"2024-10-07": true,
}

const defaultProtocolVersion = "2025-11-25"

// negotiateProtocolVersion 从 initialize 的 params 里读 protocolVersion，
// 在白名单内就回显，否则回落。params 为空或解析失败同样回落 —— 宁可用最稳的
// 版本连上，也不要因为客户端没传参就拒掉。
func negotiateProtocolVersion(params json.RawMessage) string {
	if len(params) == 0 {
		return defaultProtocolVersion
	}
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return defaultProtocolVersion
	}
	if supportedProtocolVersions[p.ProtocolVersion] {
		return p.ProtocolVersion
	}
	return defaultProtocolVersion
}

func (s *Server) dispatchMCP(ctx context.Context, method string, params json.RawMessage, c Caller) (any, error) {
	switch method {
	case "initialize":
		// 协议版本必须协商，不能硬写。
		//
		// 2026-12-12 实测：ZCode 客户端只认 2025-11-25 / 2025-06-18 /
		// 2025-03-26 / 2024-11-05 / 2024-10-07，收到硬写的 2026-07-28
		// 直接判连接失败（event=mcp.server.failed，23ms 内断），工具因此
		// 不出现在会话里 —— 而且是从「连接层」断的，客户端里看不到报错详情。
		//
		// 所以：客户端要的版本在白名单里就原样回，否则回落到我们支持的最稳版本。
		// 每次重构建都要验一遍（12-11 打过的补丁 12-12 重构建时被冲掉了）。
		return map[string]any{
			"protocolVersion": negotiateProtocolVersion(params),
			"capabilities": map[string]any{
				"tools": map[string]any{},
				// resources 让客户端知道可以订阅资源变更。
				"resources": map[string]any{
					"subscribe":   true,
					"listChanged": false,
				},
			},
			"serverInfo": serverInfo(),
		}, nil

	case "ping", "notifications/initialized":
		return map[string]any{}, nil

	case "resources/list":
		// 资源 = 关注的记忆树。没有关注时返回空列表——不枚举全部项目，
		// 那会把「我关心什么」变成「这里有什么」，在受限凭证下还会泄露规模。
		watches := s.treeWatch.List(c.Identity)
		return map[string]any{"resources": resourcesListFor(watches)}, nil

	case "resources/read":
		var p struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, fmt.Errorf("invalid params: %w", err)
		}
		project, branch, treePath, err := parseTreeURI(p.URI)
		if err != nil {
			return nil, err
		}
		if !s.projectVisibleFor(c, project) {
			return nil, fmt.Errorf("resource %q is outside this credential's visible scope", p.URI)
		}
		if !s.allowed(c, project, branch, configBitRead) {
			return nil, fmt.Errorf("%s", s.denyReason(c, project, branch, configBitRead))
		}
		repo, err := s.projects.Get(project)
		if err != nil {
			return nil, err
		}
		head, err := repo.Resolve(branch)
		if err != nil {
			return nil, fmt.Errorf("resolve resource branch: %w", err)
		}
		if head == "" {
			return nil, fmt.Errorf("branch %s@%s has no commits yet", project, branch)
		}
		// 资源内容是**状态摘要**，不是正文。
		//
		// 正文必须经 term 工具读回，才会落在 tool_result 的沙盒里；
		// 从这里塞正文等于绕过了那条约束。摘要只回答「现在是什么状态」。
		entries, err := repo.List(branch)
		if err != nil {
			return nil, fmt.Errorf("list resource entries: %w", err)
		}
		matched := 0
		var paths []string
		for _, e := range entries {
			if treePath != "" && e.Path != treePath && !strings.HasPrefix(e.Path, treePath+"/") {
				continue
			}
			matched++
			if len(paths) < 200 {
				paths = append(paths, e.Path)
			}
		}
		summary := fmt.Sprintf("branch: %s@%s\nhead: %s\nentries: %d\n", project, branch, head, len(entries))
		if treePath != "" {
			summary += fmt.Sprintf("subtree: %s\nmatched: %d\n", treePath, matched)
		}
		if len(paths) > 0 {
			summary += "\npaths:\n  " + strings.Join(paths, "\n  ") + "\n"
		}
		return map[string]any{
			"contents": []map[string]any{
				{"uri": p.URI, "mimeType": "text/plain", "text": summary},
			},
		}, nil

	case "tools/list":
		// 只暴露 mem，声明来自 memTool()。
		//
		// 工具名是 mem，不是 term：它是这个 agent 的持久记忆入口，
		// 而 term 是底层协议（termcp）的名字。用人看到的名字命名工具，
		// 模型读到的第一句才是「这是你的记忆」而不是「这是某协议入口」。
		//
		// 单工具 mem({cmd})，动词在命令空间里分发。
		// 逐个暴露动词等于给每个动词开一个口子，工具表变长、每轮都进提示词，
		// 而能力一点没多。
		//
		// schema 本身由 internal/server/mcp_tool.go 用 termcp 的 mcp.Tool 声明，
		// 不再手写 map：协议层（字段名、required 的位置、default 的写法）
		// 归 termcp，这里只回答"有哪些工具"。
		return map[string]any{"tools": []any{memTool()}}, nil

	case "tools/call":
		var call struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(params, &call); err != nil {
			return nil, fmt.Errorf("parse call arguments: %w", err)
		}
		return s.callTool(ctx, call.Name, call.Arguments, c)

	default:
		return nil, fmt.Errorf("%w: %s", errUnknownMCPMethod, method)
	}
}

func (s *Server) callTool(ctx context.Context, name string, args json.RawMessage, c Caller) (any, error) {
	// 只接受 mem。
	//
	// tools/list 只声明了 mem，这里也必须只接受 mem——声明面和能力面
	// 不一致是这类服务最容易出的事：清单上看不到的东西还能调用，
	// 而调用方不会知道自己用了一个没被声明的接口。
	if name != "mem" {
		return nil, fmt.Errorf("unknown tool: %s (this service exposes only mem)", name)
	}
	var a struct {
		Cmd string `json:"cmd"`

		// Args / Vars 是参数表：DSL 只写引用，正文从这两张表进来。
		//
		// 为什么不在服务端做「智能转义」：一旦允许正文和语法拼在同一行，
		// 切分器迟早会把数据当成命令。分开之后，值里有什么字符都不影响语法。
		Args json.RawMessage `json:"args"`
		// Vars 的值可以是任意 JSON：字符串按字节原样，其它值取紧凑 JSON。
		//
		// 只收 string 会让 `vars: {ROUND: {"q.md":"问"}}` 直接
		// unmarshal 失败——而一张表正是多片写入的形状。规则与 args 的
		// 值同一条（argValueText），两处不能有两套。
		Vars map[string]any `json:"vars"`

		// Role 是本次调用声明的收窄档案（见 role.go）。
		//
		// 它与 HTTP 头 X-Memcp-Role 等价，两者取「显式参数优先」——
		// 但都只能收窄，所以谁赢都不影响安全性，只影响可预期性。
		// 提供两条入口是因为 vmcp 转发时加头最省事，而直连 MCP 的
		// 客户端只能走参数。
		Role string `json:"role"`

		// Branch 是本行 DSL 的默认写入分支（project 或 project@branch）。
		//
		// 调用方（扩展）知道自己这条线是哪个分身，让它每行都写
		// `put --branch …` 是把部署事实抄进每条命令。
		// 给了它，put 的位置参数就只剩**路径**一个含义——
		// 不再需要在 `put daily` 里猜 daily 是项目还是目录。
		Branch string `json:"branch"`
		// Content 控制是否返回文本投影。默认 true。
		//
		// 关掉它是给程序消费者用的：它读 structuredContent，不读排版好的
		// 自然语言，那份文本对它是纯浪费的 token 和带宽。
		Content *bool `json:"content"`
		// StructuredContent 控制是否返回结构化投影。默认 false。
		//
		// 默认关，理由跟 termcp 一样：两份投影承载同样的信息，
		// 都发等于每次回复收两份钱，而人类看到的是同一答案的两种方言。
		StructuredContent bool `json:"structured_content"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return nil, fmt.Errorf("parse term arguments: %w", err)
	}

	cmd := a.Cmd

	// vars / args 的读法住在 termcp（term.ReadBag）：两种形状、值的文本规则、
	// 以及「重编码时不能从文本读回类型」都是它的，这里只是调用它。
	// 手写一遍的代价不是多几行，而是同一条规则有了两份实现——两份就会漂。
	bag, posArgs, vars, err := readBag(a.Args, a.Vars)
	if err != nil {
		return nil, err
	}

	// 短路 payload：这一行一个引用都没写，而表里就是那份文档。
	//
	// termcp 的规则（term/bag.go:135 `Bag.TakeFrame`）：verb 声明了
	// TableIsPayload 时，不引用任何变量的调用把表本身当作 payload。
	// 为一份只用一次的值现编名字（$ROUND）是「忘了引用」的高发步骤，
	// 而漏掉的那个名字会被当成正文存进库。
	//
	// 两个前提是这里加的，termcp 没有：
	//   - 只对**单条 put** 生效。TakeFrame 把 $__frame 追加到整行末尾，
	//     多语句的行里那等于把表交给了最后一句——它在单语句的 `call` 上
	//     没有这个问题，是因为 `call` 的行永远只有一句。
	//   - 调用方没给 vars。给了 vars 就是选择了命名引用那条路，
	//     这时不引用它的值必须报错（「传了没人用」），不能被表覆盖掉。
	if len(a.Vars) == 0 && singlePutStatement(cmd) {
		cmd = bag.TakeFrame(cmd, zeroGrammar)
		posArgs, vars = bag.Pos, bag.Named
	}

	// 变量替换现在只发生在一处：termcp 的 Subst（execTermVars 内）。
	//
	// 早先这里先跑 expandArgs 把 $BODY 换成 base64 原子，再交给解析器；
	// 换到 termcp 之后这一步必须删掉——否则引用在到达解析器之前就被
	// 消费掉了，termcp 只看到一个 base64 原子，于是把原子当内联正文
	// 提升为 $1，调用方传的 vars 成了「传了但没人引用」，报
	// "cmd never references $BODY"。两套替换机制并存必然打架，只留一套。

	// 空 cmd 就是「给我指南」。
	//
	// 工具声明里写着「an empty command shows the overview」，而实测
	// 返回的是一段空文本（_meta.memcp/found=false, reason=not_found）：
	// 没有语句可执行，于是没有输出，也不报错。
	//
	// 症状（2026-12-10 会话实录）：模型第一步就调 mem {"cmd":""}，
	// 拿到空，只能改试 status、再试 recall——两步白花，而它本来要的
	// 就是那张动词表。
	//
	// 声明与行为不一致时改行为：这里把空命令换成 help。
	if strings.TrimSpace(cmd) == "" {
		cmd = "help"
	}

	wantText := true
	if a.Content != nil {
		wantText = *a.Content
	}

	// 两个投影都不要 = 空的碗。
	//
	// 不替调用方猜意图：content:false 的合理含义是"我要 JSON"，
	// 但如果它连 structuredContent 也不要，这条命令就一个字节都不需要返回。
	// 那不是宽容，那是参数写错了——直接报错让它知道。
	if !wantText && !a.StructuredContent {
		return nil, errors.New("content:false and structured_content:false leave no projection to return; enable at least one")
	}

	// 端口级动词白名单：这个端口没开这个动词，就在这里拒绝。
	//
	// 检查放在 execTerm 之前而不是里面：execTerm 拿不到 request context，
	// 而端口策略是跟着请求走的。放在这里也保证「拒绝」发生在任何
	// 副作用之前——动词自己都还没开始跑。
	// Check EVERY statement's verb, not just the first.
	//
	// A line of several statements is several capabilities. Reading only the
	// leading verb would let "recall x; put y" through a read-only port: the
	// write would run while the policy only ever looked at "recall".
	// 用**同一个**解析器检查，与实际执行同源。
	//
	// 早先这里调 splitStatements（自有切分器），而 execTerm 内部用的是
	// 它自己那套；两套解析器对同一行的理解可以不同，于是策略看的语句
	// 与真正执行的语句可能不是同一组——这类不一致只在被利用时才显形。
	// 现在检查与执行都走 termcp 的 Parse。
	probe, _ := s.newTerm(Viewer{Channel: "mcp"}, c)
	// 预检必须看到「真正会执行的那条语句」。
	//
	// 带轻量管道（`put x $T | head`）时 termcp.Parse 不认识 `|`，perr 非空
	// 会让下面的端口策略整个被跳过——于是一条写命令从只读端口的检查里漏过去，
	// 而它随后真会被执行。先剥掉管道再预检，两处看法才一致。
	plan, perr := probe.Parse(stripCommandPipes(cmd), term.Subst{})

	// 端口策略：termcp 解析成功时按语句逐个查；解析失败时**不能跳过**。
	//
	// # 解析失败为什么要兜底
	//
	// zero-memcp 的动词（put / recall / round / rule …）termcp 一个都不
	// 认识——Parse 对 `put x $T` 直接返回 "unknown directive: put"，
	// plan 为 nil。如果这时放弃检查，只读端口白名单对**所有** zero
	// 动词形同虚设：配了 allow=["read","grep"] 的端口，一条 `put` 照样
	// 执行成功。这不是理论风险，是 2026-12-09 实测跑出来的：
	// TestIssue6LightweightOutputPipes 里带管道的写命令从只读端口
	// 漏了过去。
	//
	// 兜底取每个语句的首词就够了：能改变状态的永远是动词，而动词
	// 一定是语句的第一个词（zero 的语法里没有前置修饰）。
	// 这不是「更精确的解析」，而是「宁可多拒，不可漏放」——端口
	// 白名单是安全边界，边界上宁可错杀。
	blk, hasBlk := portPolicyFrom(ctx)
	if hasBlk {
		for _, op := range statementOps(stripCommandPipes(cmd), plan) {
			if !allowedOnPort(blk, op) {
				return nil, portError(blk, op)
			}
		}
	}
	_ = perr

	// 本次调用的收窄档案：参数优先于头，但两者都只能减不能加。
	if a.Branch != "" {
		c.Branch = a.Branch
	}
	if a.Role != "" {
		c.Role = a.Role
	}
	// 声明了 role 就必须可用：不存在、未绑定给这张凭证、或 role 表
	// 不可用时当场拒绝。静默忽略是最坏的选择——调用方以为自己收窄了。
	if err := s.roleError(c); err != nil {
		return nil, err
	}

	viewer := Viewer{Channel: "mcp"}
	out, err := s.execTermVars(cmd, vars, posArgs, viewer, c)
	if err != nil {
		return nil, err
	}
	return buildToolResult(out, wantText, a.StructuredContent), nil
}

// payloadWithCode 把数值码并进 error 对象。
//
// 单独一个函数是为了让「错误信封长什么样」只有一处定义：早先手写
// map[string]any{"code": ..., "message": ...} 散在两处，加一个字段
// 就得记得改两遍。
func payloadWithCode(code int, payload map[string]any) map[string]any {
	out := map[string]any{"code": code}
	for k, v := range payload {
		out[k] = v
	}
	return out
}

// buildToolResult 按调用方要的投影组装工具结果。
//
// MCP 规范允许 content 为空数组，所以「只要 JSON」是一个合法的结果，
// 而不是缺字段。
func buildToolResult(r TermResult, wantText, wantStructured bool) map[string]any {
	res := map[string]any{}

	// _meta 回答「这次查到了没有、没查到是因为什么」，与要不要第二投影无关。
	//
	// 它是机器可判的那一份：调用方（程序或模型）据此分支，不必去比对
	// "no matches" 这类排版文本——而排版是会变的，比对它的代码不会被告知。
	res["_meta"] = metaFor(r)

	if wantText {
		res["content"] = []map[string]any{
			{"type": "text", "text": r.Text},
		}
	} else {
		res["content"] = []map[string]any{}
	}

	if wantStructured {
		if r.Structured != nil {
			res["structuredContent"] = r.Structured
		} else {
			// 没有专用结构化投影的动词（help 之类）退回一个退化形态：
			// 把文本塞进 text 字段。它不漂亮，但保持了「要 structuredContent
			// 就一定有 structuredContent」这个承诺，不会让调用方拿到空。
			res["structuredContent"] = map[string]any{"text": r.Text}
		}
	}

	return res
}

// TermResult 是一条命令的两种投影。
//
// Text 给智能体读：自然语言、带摘要、排版友好。
// Structured 给程序读：字段固定、可直接解析、没有客套话。
//
// 为什么一个命令要产出两份而不是一份：
//
//	它们服务两个不同的消费者。模型读 JSON 会浪费 token 还要自己拼语义；
//	程序读自然语言要写正则，而且一旦措辞改了它就崩。
//	分开发，两边都不用为对方那份付钱——由调用方用 content /
//	structured_content 两个开关各取所需。
type TermResult struct {
	Text       string
	Structured any
	// Empty reports "ran fine, found nothing" - the state a caller branches on.
	//
	// A query with no hits is not an error, and treating it as one would be
	// wrong twice over: the reply is still a valid answer, and a credential that
	// may legitimately see nothing must not look like a broken request. So
	// conditionals need a flag rather than an error, and they cannot infer it
	// from the text either - "no matches" is a rendering, and rewording it would
	// silently invert every "fall back to the next layer" rule built on it.
	Empty bool
	// EmptyReason 说清「为什么没查到」，取值是 RefusalKind 的词面
	// （not_found 等）。它进 MCP 的 _meta，让调用方不必从正文里猜。
	//
	// 与 Empty 分开的理由：Empty 回答“有没有”，EmptyReason 回答“为什么没有”。
	// 「这个地址不存在」与「这张凭证看不见它」都可能是 Empty，而调用方
	// 对它们该做的事完全不同。
	EmptyReason string
}

// execTerm runs a DSL line, which may hold several statements.
//
// One statement is the common case and behaves exactly as before. Several -
// separated by ';' or newline - are executed in order in a single request, so a
// caller that wants "the same query in three layers" spends one round trip
// instead of three. That matters more here than elsewhere: recall returns three
// hits, and a layered memory means asking fact, record and thought separately.
//
// "&&" and "||" make the next question answerable, which is "should I ask the
// cheaper layer at all?". A layered memory is mostly queried at the top:
//
//	recall q --scope proj@fact || recall q --scope proj@record || recall q --scope proj@thought
//
// runs one query most of the time and descends only when the layer above came
// back empty. Compare the unconditional ';' form, which always pays three
// searches and always returns three blocks of mostly-redundant text into the
// prompt.
//
// WHAT COUNTS AS SUCCESS: a statement that ran without error AND found
// something. This is deliberately not shell's rule. In shell, `no matches`
// would be exit 1; here a query that legitimately finds nothing is a valid
// answer, not a failure, and if the fallback keyed on errors it would never
// fire - every recall succeeds, so `||` would always be skipped. TermResult.Empty
// carries the distinction.
//
// Chains are left-associative like shell: "a && b || c" runs b only if a
// succeeded, and c only if the result of "a && b" was a miss. A skipped
// statement does not run and contributes no text.
//
// Execution stops at the first error, whatever the operator was. A later
// statement may depend on an earlier one (write then commit), so continuing past
// a failure would produce a result that looks half-applied and reports success.
// "||" is for "found nothing", not for "this credential cannot ask here" - those
// stay fatal, because silently falling through a permission error would report
// memory from a layer the caller was never allowed to reach as if it were a
// normal answer.
//
// The empty command still returns the overview: with nothing to split, the
// single-statement path is what answers it.
// execTerm 执行一条 TERM/1 命令行。
//
// 协议层（语法解析、`;`/`&&`/`||` 切分与短路、208 已报告标记、slot 对齐、
// 变量注入、payload 边界防护）全部由 open-mcp-ai/termcp/term 提供。
// 这里只做两件事：把整行交给 Term，再把回复渲染成两种投影。
//
// 早先这里是自己实现的（statements.go 的切分器 + 本函数的短路循环）。
// 换掉的理由不是「自己的不好」，而是那部分逻辑就是协议本身：每种语言
// 都该只有一个解析器，否则 slot 对齐、跳过分枝的状态码、`&&` 的门槛
// 迟早会在两处实现里长成两种含义。
func (s *Server) execTerm(line string, v Viewer, c Caller) (TermResult, error) {
	return s.execTermVars(line, nil, nil, v, c)
}

// execTermVars 是带 vars/args 注入的执行入口。
func (s *Server) execTermVars(line string, vars map[string]string, args []string, v Viewer, c Caller) (TermResult, error) {
	// 轻量输出管道（issue #6）：`grep x | head -40`、`recall q | tail 5`、`ls | less`。
	//
	// 没有管道时一个字节都不改地走原来的路径（原封不动交给 termcp），
	// 所以这条兼容层对绝大多数调用是零影响。
	if piped, err := s.execTermWithPipes(line, vars, args, v, c); piped != nil || err != nil {
		if err != nil {
			return TermResult{}, err
		}
		return *piped, nil
	}
	// 变量注入：vars/args 的值进 Subst，DSL 里只留引用。
	//
	// 注入发生在解析之前，所以值里有什么字符都不会变成语法——
	// 这是「正文永不参与解析」的实现方式，由协议层的 PayloadVar
	// 声明强制（payload 必须恰好是一个引用）。
	// 复合凭据动词的 list / delete 走直通：它们不带正文、不需要变量展开，
	// 且子动词不是单独的 Op（remote-key put 需要 payload，而 list/delete 不需要，
	// 放在同一个 Op 里会被 PayloadVar 规则要求提供变量）。
	trimmed := strings.TrimSpace(line)
	// 凭据动词的 list / delete 子命令直送执行层。
	//
	// 原因：`remote-key` 是一个 Op，但它的三个子命令形态不同——put 带正文
	// （PayloadVar 要求必须有 payload），list / delete 没有正文。一个 Op
	// 声明不了两种形态，所以无正文的那两个绕开语法层。
	// 它们不带正文、不含变量、不需要链式，直送是安全的。
	// put 的探针形态（put --where [<tree>]）同样没有正文，走同一条通道。
	//
	// 它不写任何东西：只回答「无前缀 put 会落到哪」。落点解析与真实写入
	// 共用 planWrite，所以探测结果与实际落点不会漂移。
	if tgt, ok := putWhereTarget(trimmed); ok {
		res, err := s.execPutWhere(tgt, c.Branch, c)
		if err != nil {
			return TermResult{}, err
		}
		return res, nil
	}
	for _, pfx := range []string{"remote-key list", "remote-key delete", "remote-secret list", "remote-secret delete"} {
		if strings.HasPrefix(trimmed, pfx) {
			res, err := s.execStatement(trimmed, v, c)
			if err != nil {
				return TermResult{}, err
			}
			return res, nil
		}
	}

	t, h := s.newTerm(v, c)

	// 旧语法（put <tree> -- 正文）在这里规整成 termcp 标准的变量引用，
	// 同时把 vars/args 装配成 Subst。参见 term_compat.go。
	normalized, sub, err := normalizeTermInput(line, vars, args)
	if err != nil {
		return TermResult{}, invalidf(nil, "%s", err.Error())
	}

	// 语法错误必须在任何动词执行之前返回。
	//
	// Parse 拿到整行并给出全部语句（含被跳过的分支），因此校验发生在
	// 副作用之前；这是协议的分层，不是这里的顺序约定。
	file, err := t.Parse(normalized, sub)
	if err != nil {
		// 语法错是**调用方的错**，不是服务端内部错误。
		// -32602 是 JSON-RPC 给 invalid params 的标准码（issue #12）。
		return TermResult{}, invalidf(map[string]any{"line": line}, "%s", err.Error())
	}

	reply := t.Run(context.Background(), file)

	// 动词失败仍以 error 形式返回，保持调用方契约不变。
	//
	// TERM/1 把失败表达为信封里的 4xx/5xx slot（那是协议的正确形态），
	// 但 zero-memcp 的调用方（MCP 客户端、扩展、CLI）一直靠 error 判断
	// 「这条命令没成功」。两者不必二选一：信封给协议，error 给 Go 侧。
	// 早先只返回 slot 时，二十多个「应被拒绝」的权限测试全部翻红——
	// 拒绝确实发生了，只是从 error 变成了 400，而调用方看不见。
	// 只把「真错误」转成 error。404 是 zero-memcp 的未命中信号
	// （`||` 靠它触发回退），它是正常答案，不是错误——保留在
	// TermResult.Empty 里给调用方分支。
	for _, sl := range reply.Slots {
		if sl.Code >= 400 && sl.Code != 404 {
			// 类型优先于正文：信封只剩 Code+Body，种类由 handler 记着。
			// 正文比对是兜底，只在类型缺失时用（多语句链里失败的可能是
			// 别的语句）。
			if ref := h.lastRefusal; ref != nil && strings.TrimSpace(sl.Body) == ref.Detail {
				return TermResult{}, ref
			}
			return TermResult{}, errors.New(strings.TrimSpace(sl.Body))
		}
	}
	return renderReply(reply, h), nil
}

// execTermWithPipes 处理带轻量输出管道的命令行。
//
// 返回 nil, nil 表示「这一行没有管道」，调用方继续走原来的 termcp 路径。
//
// 为什么要在这里接管而不是改 termcp：`|` 在 termcp 里是 `read <h> | write <h>`
// 专用（跨设备搬字节），zero-memcp 根本没有那个构造。让调用方按 shell 习惯
// 写 `grep x | head -40` 是合理的期待，而它现在的报错把使用者引向一个
// 不存在的语法糖（issue #6）。
//
// 安全边界不变：每条语句剥掉管道之后仍然完整交给 termcp 解析与执行，
// 变量引用校验、PayloadVar 隔离、端口白名单一个不少。
func (s *Server) execTermWithPipes(line string, vars map[string]string, args []string, v Viewer, c Caller) (*TermResult, error) {
	stmts, ops, hasPipe, err := parseCommandPipes(line)
	if err != nil {
		return nil, err
	}
	if !hasPipe {
		return nil, nil
	}

	// 逐句执行，并按 `&&` / `||` 短路——语义与 termcp 的单语句链一致：
	// 「找到了」才算成功（Empty 为假），未命中触发 `||` 的下一层。
	var texts []string
	last := TermResult{Empty: true}
	for i, st := range stmts {
		if i > 0 {
			op := ";"
			if i-1 < len(ops) {
				op = ops[i-1]
			}
			switch op {
			case "&&":
				if last.Empty {
					continue
				}
			case "||":
				if !last.Empty {
					continue
				}
			}
		}
		res, rerr := s.execTermVars(st.left, vars, args, v, c)
		if rerr != nil {
			return nil, rerr
		}
		text := applyPipeStages(res.Text, res.Empty, st.stages)
		last = res
		last.Text = text
		texts = append(texts, text)
	}
	last.Text = strings.Join(texts, "\n")
	return &last, nil
}

// putWhereTarget 识别 `put [<tree>] --where` / `--dry-run` 的探针形态，
// 并返回其中的目标树（可为空）。
//
// 为什么绕开语法层：put 声明了 PayloadType=PayloadVar（正文只能是一个
// 变量引用），而探针形态没有正文——一个 Op 装不下两种形态，这与
// remote-key 的 list/delete 是同一类问题，用同一条既有通道解决。
func putWhereTarget(line string) (string, bool) {
	fields := strings.Fields(line)
	if len(fields) < 2 || fields[0] != "put" {
		return "", false
	}
	// 只有单语句才直送：带 `;` / `&&` / `||` 的链要交给语法层处理链语义。
	if strings.ContainsAny(line, ";\n") || strings.Contains(line, "&&") || strings.Contains(line, "||") {
		return "", false
	}
	found := false
	var tgt []string
	for i := 1; i < len(fields); i++ {
		f := fields[i]
		switch {
		case f == "--where" || f == "--dry-run":
			found = true
		case strings.HasPrefix(f, "-"):
			// flag 不影响落点。
		default:
			tgt = append(tgt, f)
		}
	}
	if !found {
		return "", false
	}
	return strings.Join(tgt, " "), true
}

// execStatement runs exactly one statement.
func (s *Server) execStatement(line string, v Viewer, c Caller) (TermResult, error) {
	line = strings.TrimSpace(line)
	if line == "" {
		// 空命令返回总览。跟 termcp 一样：不知道该问什么的时候，
		// 空调用就是「我现在能做什么」这个问题的答案。
		return TermResult{Text: helpOverview()}, nil
	}
	// 动词与其余部分按**第一个空白**切，不按 strings.Fields 重建。
	//
	// Fields + TrimPrefix 会把中间的连续空白压成一个空格，于是
	// 引号里的数据也跟着被改写——而下游 splitScopes/unknownFlag 正是
	// 靠引号判断「这是数据」。切一次原串就够了：动词是第一个词，
	// 剩下的原样交下去。
	verb := line
	rest := ""
	if i := strings.IndexAny(line, " \t\n"); i >= 0 {
		verb, rest = line[:i], strings.TrimSpace(line[i+1:])
	}

	// defaultBranch 是写入与 branch/tag 类动词的目标分支线。
	//
	// 唯一来源是服务端的 s.defaultBranch（启动参数或配置里的默认值）。
	// 没有逐请求覆盖身份的路：
	// 它让「这条记忆属于谁」看起来是请求属性，而真相是分支。
	defaultBranch := s.defaultBranch

	switch verb {
	case "help":
		// help [<verb>] [--all]
		//
		// 为什么需要它：工具描述是静态声明，写在 tools/list 里，
		// 每轮都占提示词预算；而「这个动词怎么用」是一个按需问题，
		// 只在使用者真的要用的时候才值得花一次往返。
		//
		// 声明面放能做什么，help 放怎么做。两者分开，预算才不浪费。
		arg := strings.TrimSpace(rest)
		if arg == "" || arg == "--all" {
			if arg == "--all" {
				return TermResult{Text: helpAll()}, nil
			}
			return TermResult{Text: helpOverview()}, nil
		}
		if detail, ok := helpVerb(strings.Fields(arg)[0]); ok {
			return TermResult{Text: detail}, nil
		}
		return TermResult{}, invalidf(map[string]any{"verb": strings.Fields(arg)[0]},
			"unknown verb %q\n\n%s", strings.Fields(arg)[0], helpOverview())

	case "recall":
		if !s.indexEnabled {
			return TermResult{}, fmt.Errorf("index is disabled on this instance (no inverted index); " +
				"configure [index] enabled = true in zero-memcp.toml to enable search; " +
				"ls / log / read still work")
		}
		// recall <text>
		//
		// 计时起点放在最前面：tookMs 要覆盖解析、检索、取摘要的全过程，
		// 而不是只算检索那一段——调用方拿它做审计，缺的那几毫秒正是
		// 「为什么这次慢」的线索。
		tRecall := time.Now()
		rest = restorePayload(rest)
		// --role 是「哪一层」，与 --scope（哪棵树）、时间窗（哪一段）并列。
		// 必须在 splitScopes 之前摘掉：否则 `q,a` 会被当成搜索词进索引。
		var roleFilter map[string]bool
		if rv, ok := takeFlagValue(rest, "--role"); ok {
			var rerr error
			if roleFilter, rerr = parseRoleFilter(rv.val); rerr != nil {
				return TermResult{}, rerr
			}
			rest = rv.rest
		}
		//
		// 返回地址 + 摘要片段，不是光秃秃的地址。
		//
		// 踩过的坑：只回 "addr (score)" 时，模型看不出这篇讲什么，必须逐个 read，
		// 读三四篇之后它就换 rg 去翻目录了——不是它不想用记忆工具，是记忆工具
		// 每回答一个问题都要它做 N 次额外往返。给摘要能把 N 次 read 压成 0 次。
		// 先按「这张凭证看得见什么」收窄候选集合，再打分排序。
		//
		// 顺序不能反：索引是所有分支的合集，先取全局 top-N 再按权限
		// 抛弃，等于让其他凭证的内容占掉名额——最终结果可能是
		// 「明明有 360 篇相关记录，recall 返回无命中」。
		// 在这张凭证的可见范围内算出 top-N，才是它该看到的最佳答案。
		allowedHit := func(addr string) bool {
			proj, br, path, ok := memory.SplitID(addr)
			if !ok {
				proj = s.projectOfAddr(addr)
				br = s.defaultBranch
				path = ""
			}
			if !s.branchVisible(c, proj, br) {
				return false
			}
			// 分支级之外还要过子树级：role 可能写着 `p@main.record:record/贴吧`，
			// 而 recall 返回的是整条分支里的命中，不做这一层就等于把
			// 兄弟子树的内容送出去了。
			if !s.roleAllowsPath(c, proj, br, path, configBitRead) {
				return false
			}
			// --role 过滤放在权限之后：先排除「看不见的」，再排除
			// 「不是这一层的」。反过来的话，一次越权读取会表现为
			// 「这一层没有内容」。
			if roleFilter != nil && !roleFilter[roleOfAddr(addr)] {
				return false
			}
			return s.allowed(c, proj, br, configBitRead)
		}
		// --scope 支持分层写法：`--scope A||B||C` 表示「任一命中即可」。
		//
		// 这条以前根本没有：splitScope 拿到 scope 却没人用，`--scope`
		// 里的词被当成搜索词一起送进索引。症状是「召回结果莫名其妙」，
		// 而不是报错——静默走偏比报错贵得多。
		// --json 是「怎么返回」，不是「查什么」：必须在 splitScopes 之前摘掉。
		//
		// 给程序消费者用（例如唤醒前闸门要按分数阈值决定要不要叫醒 agent）。
		// 文本投影里分数是排版的一部分（`addr (73.79)`），解析它要靠正则，
		// 而正则对排版变化毫无抵抗力——改一下缩进或小数位就静默取不到分。
		rest, wantJSON := stripJSONFlag(rest)
		// --no-graph 与 --json 同属「怎么返回」，必须在 splitScopes
		// 之前摘掉，否则它会被当成搜索词送进索引。
		rest, noGraph := stripNoGraphFlag(rest)
		// 时间窗：`--before` / `--after` / `--older-than`。
		//
		// 先摘掉再 splitScopes：否则 `--older-than 2h` 的 `2h` 会被当成
		// 搜索词进索引（和当年 --scope 的词被当搜索词是同一个坑）。
		rest, window, werr := parseTimeWindow(rest, tRecall)
		if werr != nil {
			return TermResult{}, werr
		}
		// --has <字面量>：只保留正文里真的含这段字面量的命中。
		//
		// 用户 2026-12-10 提的形状：「recall 可以在后面添加是否有这个词
		// 在里面，也可以参与排序，这样省一个 grep」。
		//
		// 为什么它必须存在：recall 是按**相关度**排的，稀有精确串会被
		// 常见词淡掉——实测 `recall GOMEMLIMIT` 首条是一篇根本不含这个词
		// 的对话。而单独跑 grep 在 14 万篇上要 26 秒到超时。
		// 两步合一：recall 选候选（有索引、便宜），逐篇核对字面量（精确）。
		//
		// 必须在 splitScopes 之前摘掉，否则字面量会被当成查询词。
		var hasLiteral string
		if rv, ok := takeFlagValue(rest, "--has"); ok {
			hasLiteral, rest = rv.val, rv.rest
		}
		query, scopes := splitScopes(rest)
		// 显式点名一条未建索引的分支时，必须报错而不是回「没有命中」。
		//
		// 这是本功能最重要的一条护栏：`recall X --scope p@main.chat` 回空，
		// 调用方会得出「聊天记录里没提过 X」——而真相是这条分支没进索引。
		// 错误结论会一路被引用下去，比慢和报错都贵。
		for _, sc := range scopes {
			if err := s.excludedScopeError(sc, c); err != nil {
				return TermResult{}, err
			}
			// 名字写错了（分支根本不存在）同样必须报错。回「没有命中」的
			// 后果是调用方得出「记忆里没有这件事」——而它其实问错了地方。
			if err := s.unknownScopeError(sc, c); err != nil {
				return TermResult{}, err
			}
		}
		scopeMatch := func(addr string) bool { return matchAnyScope(addr, scopes) }
		// 时间窗与权限、scope 同在一条过滤链上，而且都在**排序之后**
		// 按分数降序执行（见 index.SearchCovered 末尾的注释）：被时间
		// 筛掉的条目不会占掉 limit 名额，所以「限定范围」不会变成
		// 「结果变少」。
		idxNow := s.idxNow()
		windowMatch := func(addr string) bool {
			if !window.set() {
				return true
			}
			return window.keep(idxNow.DocTime(addr))
		}
		// 本次调用的门槛：出厂 → 配置 [search] → 调用方 role 上的覆盖。
		// 一次取到底（tuningNow 返回值），后续循环里不再读共享状态——
		// 中途被 `tune` 改掉会让同一个响应用两套门槛，读者无法解释。
		tn := s.tuningNow(c)
		// --has 时把候选池放大。
		//
		// RecallPool 默认 12，是给「按意思找」用的：相关度排前 12 条就够。
		// 而核对字面量需要更多候选才有机会命中——12 条里没有那篇写着
		// 这个字面量的文件，`--has` 就会回空，调用方据此得出「记忆里没有」。
		//
		// 200 是「读起来还便宜」与「够宽」的交点：200 篇 × 1.6 ms ≈ 0.3 秒。
		pool := tn.RecallPool
		if hasLiteral != "" && pool < hasLiteralPool {
			pool = hasLiteralPool
		}
		// 候选池按 lane 数放大：每条 lane 要有机会填满自己的名额，
		// 否则文档最多的 catch-all 会在分派前就把池子吃光。
		recallLanes := s.recallLanesNow()
		pool *= max(1, len(recallLanes))
		hits := idxNow.SearchCoveredReal(query, pool, 0, tn.MinCoverage, s.weightCount, func(addr string) bool {
			return allowedHit(addr) && scopeMatch(addr) && windowMatch(addr)
		}, s.realWordFuncFor(tn.Frag))
		// fusedScores 记录分数是否已换成 RRF 量纲（见 previewN 处）。
		fusedScores := false
		// 两路融合：词法路只认 token，「说同一件事但用词不同」的内容会整个漏掉。
		//
		// 实测（2026-12-10，8 问验证）：同一个查询回三条命中该 token 的文件，
		// 首条还是「不知道」；而库里真正在讲这件事的那条一条都不在——它写
		// 的是同义描述，没有那个 token。于是回答问题的人只看到零星几条。
		//
		// 融合方式与 srecall 一致：按名次 RRF，不按分数。两路的分数尺度
		// 不可比（BM25 随语料规模漂，向量是余弦），而名次总是可比的。
		//
		// 全列表统一用 RRF 分（不是只给语义那几条）：previewCut 拿首条分数
		// 做相对阈值，混两种量纲会让阈值失效——全同量纲时相对比较仍然成立。
		permHits := make([]index.Hit, 0, len(hits))
		for _, h := range hits {
			// 命中项的地址形如 project@branch/path——
			// 必须用它自己的分支判权限，不能用 s.defaultBranch。
			//
			// 踩过的坑：早先一律按 s.defaultBranch（服务端默认分支）判定，
			// 于是受限身份写进自己分支的内容虽然进了索引，
			// 却因为「它的挂载表里没有那条分支」被全部过滤掉——
			// 症状是 recall 永远「无命中」，而内容明明写成功了。
			proj, br, _, ok := memory.SplitID(h.Addr)
			if !ok {
				proj = s.projectOfAddr(h.Addr)
				br = s.defaultBranch
			}
			if s.allowed(c, proj, br, configBitRead) {
				permHits = append(permHits, h)
			}
		}
		hits = permHits
		{
			// 与 handleRecall 同一套：按配置的 scope 拆榜，统一 RRF 融合。
			//
			// 此前这里是另一份手写实现（两路、无分层），而 HTTP 热路径
			// 是第三份（三路、main 硬编码）。同一个「recall」在两个入口
			// 给出不同的名次，而调用方无从知道该信哪个。
			lanes := recallLanes
			fuse := rrf.New[string]()
			byAddr := make(map[string]index.Hit, len(hits))
			for _, h := range hits {
				byAddr[h.Addr] = h
			}
			lexAddrs := make([]string, 0, len(hits))
			for _, h := range hits {
				lexAddrs = append(lexAddrs, h.Addr)
			}
			perLane := max(tn.RecallPool, len(lexAddrs)/max(1, len(lanes)))
			quota := laneQuota(lanes, perLane)
			for i, addrs := range assignLanes(lanes, lexAddrs, quota) {
				fuse.AddWeighted(lanes[i].name, addrs, lanes[i].weight)
			}
			vHits := s.semanticSearchAll(query, tn.SemanticMinScore)
			// 语义路先过一遍权限/scope/时间窗，再分榜：没放行的条目
			// 不能占掉某条 lane 的名额，否则受限凭证看到的是「榜单
			// 被看不见的东西占满」——看起来像搜不到。
			vAddrs := make([]string, 0, len(vHits))
			for _, vh := range vHits {
				if !scopeMatch(vh.ID) || !windowMatch(vh.ID) {
					continue
				}
				proj, br, _, okP := memory.SplitID(vh.ID)
				if !okP {
					proj = s.projectOfAddr(vh.ID)
					br = s.defaultBranch
				}
				if !s.allowed(c, proj, br, configBitRead) {
					continue
				}
				if _, seen := byAddr[vh.ID]; !seen {
					byAddr[vh.ID] = index.Hit{Addr: vh.ID}
				}
				vAddrs = append(vAddrs, vh.ID)
			}
			vQuota := laneQuota(lanes, perLane)
			for i, addrs := range assignLanes(lanes, vAddrs, vQuota) {
				fuse.AddWeighted(lanes[i].name+"+semantic", addrs, lanes[i].weight)
			}
			fused := make([]index.Hit, 0, fuse.Len())
			for _, res := range fuse.Result(func(a, b string) bool { return a < b }) {
				h := byAddr[res.Key]
				h.Addr = res.Key
				h.Score = res.Score
				fused = append(fused, h)
			}
			hits = fused
			fusedScores = true
		}
		// --has：逐篇核对字面量，只留下真的含它的命中。
		//
		// 放在融合之后：顺序已经是 RRF 名次，过滤不改变相对次序，
		// 所以留下的仍然是「相关度最高的那几篇里真写了这个字的」。
		if hasLiteral != "" {
			// 先并上倒排那一路。
			//
			// 为什么不能只靠相关度候选：BM25 是相关性排序，一个稀有精确串
			// 可能一篇都排不进前 200。实测（2026-12-10）：
			// `recall GOMEMLIMIT --has GOMEMLIMIT` 回「no matches」——
			// 而库里确实写着它。调用方据此得出「记忆里没有」，是错的。
			//
			// 倒排给的是**超集**（词元包含子串即可，见 TermsContaining），
			// 不漏；相关度那一路负责排序。两路并起来才既能找到、又排得好。
			if idx := idxNow; idx != nil {
				if toks, union, ok := grepNarrow(idx, hasLiteral); ok {
					seen := make(map[string]bool, len(hits)+8)
					for _, h := range hits {
						seen[h.Addr] = true
					}
					add := func(addr string) {
						if addr == "" || seen[addr] {
							return
						}
						// 权限、scope、时间窗与词法路同一套判定。
						// 少了这一层，--has 就成了绕开 chroot 的读取通道。
						if !allowedHit(addr) || !scopeMatch(addr) || !windowMatch(addr) {
							return
						}
						seen[addr] = true
						hits = append(hits, index.Hit{Addr: addr})
					}
					if union {
						for _, tk := range toks {
							for _, ps := range idx.PostingsOf(tk) {
								add(ps.Addr)
							}
						}
					} else {
						// 中文：取最小的一张倒排（与 grep 同一套做法）。
						// 取交集是错的：正文核对那一步已经保证了精确性，
						// 这里只需要一个「一定包含全部命中」的超集。
						var smallest []index.Posting
						for i, tk := range toks {
							ps := idx.PostingsOf(tk)
							if len(ps) == 0 {
								smallest = nil
								break
							}
							if i == 0 || len(ps) < len(smallest) {
								smallest = ps
							}
						}
						for _, ps := range smallest {
							add(ps.Addr)
						}
					}
				}
			}
			filtered, ferr := s.filterByLiteral(hits, hasLiteral)
			if ferr != nil {
				return TermResult{}, ferr
			}
			hits = filtered
		}
		// 摘要必须在锁内取完：snippet 读的是 s.treeList()，而 Reload 会在
		// s.mu.Lock() 里把它整体换掉。在锁外调用等于读一份随时会
		// 被替换的切片——-race 能稳定复现（TestRecallConcurrentWithReload）。
		var (
			kept     []index.Hit
			groups   [][]index.Hit
			turnGrps [][]index.Hit
			snips    []string
			provs    = map[string]string{} // 地址 -> 出处一行（正文之外的独立字段）
		)
		kept, snips, groups, turnGrps = foldHits(hits, tn.RecallTop, roleFilter != nil, func(h index.Hit) (string, string) {
			body, prov, key := s.snippetWithProvenance(h.Addr, query, 240)
			if prov != "" {
				provs[h.Addr] = prov
			}
			return body, key
		})
		hits = kept
		// 分级预览：分数远低于首条的不再占屏。
		//
		// 用户要的是「够得上的显示 preview，够不上的降低显示区域」。
		// 实测同内容家族的分数挤在首条的 0.93~1.00，而真正的断崖在 0.62
		// （下一条换了个话题）。取 0.8 两边都有余量。
		//
		// 注意：这里**不丢**任何条目，只收回预览。地址与分数照给——
		// 调用方仍然可以 read 它，只是不再被 240 字正文分走注意力。
		//
		// 融合之后不能再用这个相对阈值：RRF 分只有两档（双路命中 ≈2/61、
		// 单路命中 ≈1/61），比值恒为 2:1，任何 ratio>0.5 都只会留下第一条。
		// 实测（2026-12-10）：首条正是正确答案，第二条同样正确的兄弟文件
		// 却被判成「low relevance - address only」。
		// 所以融合路径下按**名次**分档：前 tn.PreviewSeats 条给正文。
		// 这个数走 tune 体系（`tune set preview_seats=N`），不写死在代码里——
		// 「几条够用」只能读真实输出定。
		previewN := previewCut(hits, tn.PreviewRatio)
		if fusedScores {
			previewN = tn.PreviewSeats
			if previewN > len(hits) {
				previewN = len(hits)
			}
		}
		// 「范围外有」的判定也必须在锁内做完。
		//
		// 2026-11-16 线上事故：这一句原本写在 s.mu.RUnlock() 之后，
		// SearchCovered 遍历 idx.docLen / idx.postings 的同时，
		// 并发写入在 refreshPath → AddWithTime 改同一批 map，于是
		//
		//     fatal error: concurrent map iteration and map write
		//
		// 这不是 error，是 runtime 直接杀进程——hub 整个挂了，没有 recover。
		// 而这条路径只在「带 scope 且一条都没命中」时才走，所以它躲了很久：
		// 直到 dev 的 agent 开始大量做带 scope 的 recall 且频繁落空才被撞出来。
		//
		// Index 自身没有互斥（并发保护在 Server.mu 这一层），
		// 所以**每一次碰 idx 都必须在锁内**——这是纪律，而纪律会漏。
		// 真正的解法见 docs：把索引读路径改成不可变快照 + atomic.Pointer。
		var outsideAddr string
		if len(hits) == 0 && len(scopes) > 0 {
			if outside := s.idxNow().SearchCovered(query, 1, 0, tn.MinCoverage, s.weightCount, allowedHit); len(outside) > 0 {
				outsideAddr = outside[0].Addr
			}
		}
		if len(hits) == 0 {
			text := "no matches"
			// 索引还在建的时候，「没有命中」只意味着**已建好的那部分**里没有。
			// 这两句话的差别决定了调用方是「去写一份新的」还是「等一会儿再查」。
			if prog := s.indexProgressNow(); prog.Building() {
				text = fmt.Sprintf("no matches in the indexed portion yet - %s", prog.Line())
			}
			// 带 scope 却没命中时，多跑一次不带 scope 的判定：
			// 「这个范围外有」比「记忆里没有」有用得多——前者说明
			// 换个范围就找得到，后者会让人以为要重新写一遍。
			if outsideAddr != "" {
				text = fmt.Sprintf("no matches under scope %s, but the same query matches %s elsewhere in your visible range",
					strings.Join(scopes, "||"), s.projectOfAddr(outsideAddr))
			}
			empty := map[string]any{
				"hits": []any{}, "results": []any{}, "count": 0, "scopes": scopes,
				"query": query, "tookMs": time.Since(tRecall).Milliseconds(),
			}
			// 「零命中」也必须给联想词。
			//
			// 实测触发场景：`recall 装鱼` 在这条分支里确实没有命中
			// （那批记忆不在可检索的分支上），但「装鱼跟什么有关」
			// 是另一个问题——而答案恰好最有用：它会告诉你
			// 「装鱼」牵着 违规/骂人/吧务/fish，于是你可以换个词再查。
			//
			// 早先这里直接 return，联想层根本走不到。症状是
			// 「没命中＝什么都没有」，而调用方据此得出「记忆里没有这件事」，
			// 实际上只是「这个词没有原样命中」。
			noHitRelated := map[string][]wordgraph.Neighbor(nil)
			var noHitSkipped map[string]string
			if !noGraph {
				if g := s.wordGraphNow(); g != nil {
					var toks []string
					toks, noHitSkipped = s.queryTokensFor(query, 5, tn.Frag)
					noHitRelated = s.RelatedWordsFor(toks, tn.RelatedPerWord, tn.Frag)
				}
			}
			if len(noHitRelated) > 0 {
				empty["related"] = noHitRelated
				var lines []string
				for _, k := range relatedKeys(noHitRelated) {
					lines = append(lines, fmt.Sprintf("[related to %s] %s", k, relatedLine(noHitRelated[k])))
				}
				text = text + "\n" + strings.Join(lines, "\n")
			}
			if len(noHitSkipped) > 0 {
				empty["related_skipped"] = noHitSkipped
				if line := relatedSkippedLine(noHitSkipped); line != "" {
					text = text + "\n" + line
				}
			}
			if wantJSON {
				// --json 时空结果也是合法 JSON，不是 "no matches" 这句人话。
				// 程序消费者据此判空，不需要认识我们的排版。
				return TermResult{Text: jsonText(empty), Structured: empty, Empty: true, EmptyReason: string(RefusalNotFound)}, nil
			}
			return TermResult{Text: text, Structured: empty, Empty: true, EmptyReason: string(RefusalNotFound)}, nil
		}
		var sb strings.Builder
		structHits := make([]any, 0, len(hits))
		// structKeyMiss：这次命中里到底有没有一条含有关键词。
		// 全都没含时，在末尾把「库里可能没有这件事」说出来。
		structKeyMiss := ""
		for i, h := range hits {
			_, hbr, _, okBr := memory.SplitID(h.Addr)
			if !okBr {
				hbr = s.defaultBranch
			}
			virt := s.addrToVirtual(h.Addr, hbr, c)
			if virt == "" {
				continue
			}
			snip := snips[i]
			// 预览分级：够得上的给正文，够不上的只给地址。两种都不丢条目。
			brief := i >= previewN
			// 覆盖率不够的，同样只给地址——**并且要说清为什么**。
			//
			// 这一条比「相对分数低」更硬：相对分数只说明「它不如第一名」，
			// 覆盖率说明的是「它压根没答上这个问题」。
			//
			// 实测（2026-12-07，weft 库）：库里没有 kubernetes，查
			// 「kubernetes 集群部署」返回 3 条关于命名的记录，覆盖率全是
			// 0.25（4 个查询词只中 1 个），而它们照样带着整段正文。调用方
			// 看到的就是「我有三条关于 k8s 的记忆」——然后据此回答。
			//
			// 分数在这里不能当判据：真命中「记忆体」只有 14.84 分，垃圾
			// 命中却有 8.36，两者重叠。BM25 的绝对分数随语料规模与文档
			// 长度漂，覆盖率是有界比例。所以判据取覆盖率，不取分数。
			weak := h.Coverage > 0 && h.Coverage < tn.MinCoverage
			// 「没答上」比「覆盖率低」硬：查询里最能分辨的那个词
			// 在这条正文里根本没出现，那就是被常见词拉进来的。
			//
			// 实测（2026-12-07）：库里的 `日期优先` 一字不存，而
			// `recall 目录结构 日期优先` 仍然回三条、覆盖率 0.8、带整段正文——
			// 读的人会以为「这就是那条设计记录」。真相是只命中了 目录/结构。
			missKey := h.KeyTerm != "" && !h.KeyMatched
			// 首条永远给正文。
			//
			// previewCut 已经这么承诺了（「否则一次查询可能一条正文都没有，
			// 那等于没回答」），但 weak / missKey 绕过了它：实测 20 条真实
			// 查询里有 5 条首条只给地址，调用方拿到的是一串路径加一句
			// 「不肯定」，反而比没搜到更难用。
			//
			// 为什么警告仍然保留：它们说的不是「这一条没用」，是「小心，
			// 它可能没答上」。警告就在头一行，正文不会再变成误导。
			shareBody := i == 0 || (!brief && !weak && !missKey)
			sb.WriteString(fmt.Sprintf("%s (%.2f)", virt, h.Score))
			switch {
			case missKey:
				// 「只命中了到处都有的词」是一句容易说错的话。
				//
				// 它想表达的是「查询里最能分辨的那个词没出现」，而实测
				// 被命中的常常是 折叠 这类真词，只是不那么稀——把它们
				// 叫 everywhere 就是假话，而假话会让读的人去怀疑自己，
				// 而不是怀疑这条命中。
				sb.WriteString(fmt.Sprintf(
					" [no %q - the most distinctive query word is absent: matched %d of %d]",
					h.KeyTerm, h.MatchedN, h.QueryN))
			case weak:
				sb.WriteString(fmt.Sprintf(
					" [weak match: %d of %d query words, below %.0f%%]",
					h.MatchedN, h.QueryN, tn.MinCoverage*100))
			case brief:
				sb.WriteString(" [low relevance - address only]")
			}
			sb.WriteString("\n")
			// 出处紧跟地址，不管这一席给不给预览。
			//
			// 为什么是独立一行而不是拼进摘要：foldKey 拿摘要当同内容指纹，
			// 拼进去会让三份副本因 created/session 不同而不再折叠。
			//
			// 为什么低分席也要给：收到「服务端 3060 写的」与收到「某个分会话
			// 随手记的」是两回事。地址只说了在哪，出处才说了是谁、哪天的——
			// 而「敢不敢用这一条」恰恰卡在后一个问题上。
			if prov := provs[h.Addr]; prov != "" {
				sb.WriteString("    " + prov + "\n")
			}
			// 命中一片思维链时把它的轮次目录也给出。
			//
			// recall 是最常用的动词，而按部件命中丢的是上下文：搜到第 10 片
			// 推理，不知道问的是什么、最后结论是什么。而不补这一行，调用方
			// 根本意识不到自己只拿到了一片——它会拿这片当依据直接回答。
			//
			// 这一步不读树，纯地址算术（roundDirOf）：在召回循环里
			// 多做 N 次树读会把每次 recall 变成 O(N) 次 I/O。
			//
			// 只对思维链片加：问答自己就是结论，再指向自己的目录是噪声。
			if hproj, hbr2, hpath, okP := memory.SplitID(h.Addr); okP && isThoughtPiece(hpath) {
				if rd := roundDirOf(hpath); rd != "" {
					sb.WriteString(fmt.Sprintf("    ↳ 同轮：%s\n",
						s.addrToVirtual(memory.MakeID(hproj, hbr2, rd), hbr2, c)))
					// 光给目录名，读的人不知道那轮在聊什么——只能盲跟指针，
					// 或者 read 整轮。补一行问句：它才是「要不要读整轮」的依据。
					//
					// --role 过滤时不补：调用方点名「只要思维链」，而问句是另一层
					// 的正文，拿它当标签就是把刚过滤掉的东西又漏回去了。
					if roleFilter == nil {
						if q := s.roundQuestion(hproj, hbr2, rd); q != "" {
							sb.WriteString("    ↳ 问：" + q + "\n")
						}
					}
				}
			}
			if shareBody && snip != "" {
				for _, line := range strings.Split(snip, "\n") {
					sb.WriteString("    " + line + "\n")
				}
			}
			// preview 必须与文本的判据一致。
			//
			// 早先它是 !brief——只看分数线。而文本在 weak / missKey 时也
			// 收正文，于是 --json 的消费者读到 preview:true、snippet 有值，
			// 人读的文本却没有那一段。两句话指向两个事实。
			entry := map[string]any{
				"addr":     virt,
				"score":    h.Score,
				"snippet":  snip,
				"preview":  shareBody,
				"coverage": h.Coverage,
				"matched":  h.MatchedN,
				"queryN":   h.QueryN,
			}
			if h.KeyTerm != "" {
				entry["keyTerm"] = h.KeyTerm
				entry["keyMatched"] = h.KeyMatched
			}
			if prov := provs[h.Addr]; prov != "" {
				entry["provenance"] = prov
			}
			// 同内容副本：正文只给一份，其余只给地址。数据没丢，只是折起来了。
			if len(groups[i]) > 0 {
				copies := s.virtualAddrs(groups[i], c)
				if len(copies) > 0 {
					sb.WriteString(fmt.Sprintf("    ↳ same content x%d: %s\n", len(copies), strings.Join(copies, ", ")))
					entry["duplicates"] = copies
				}
			}
			// 同一轮的其他部件：**内容不同**，折它们不是因为重复，
			// 而是因为一轮只该占一席。标成「same content」就是假话——
			// t/108 和 t/059 是两片不同的推理。
			if len(turnGrps[i]) > 0 {
				parts := s.virtualAddrs(turnGrps[i], c)
				if len(parts) > 0 {
					sb.WriteString(fmt.Sprintf("    ↳ same turn x%d: %s\n", len(parts), strings.Join(parts, ", ")))
					entry["same_turn"] = parts
				}
			}
			sb.WriteString("\n")
			structHits = append(structHits, entry)
		}
		// 联想层：把命中词的邻居词一并带出。
		//
		// 为什么要从**查询词**取而不是从命中文档里挑词：调用方问的是
		// 「装鱼是什么」，它想知道的是「装鱼还牵着谁」——从命中文档里
		// 挑词只会挑出高频词，而高频词哪篇都有，没有信息量。
		//
		// 关闭时（未配置 [wordgraph] 或 --no-graph）整段跳过，
		// 输出与引入本功能之前逐字节一致。
		// 一条命中都没含有关键词时，把这件事说出来。
		//
		// 不说的话，三条带正文的命中看起来就是三个答案，
		// 而它们只是被 目录/结构 这类到处都有的词拉进来的。
		// 「库里可能根本没这件事」是调用方最需要的结论——
		// 它决定了是去找别的词，还是承认要重新写一份。
		// 一条命中都没含有关键词时，把这件事说出来。
		//
		// 不说的话，三条带正文的命中看起来就是三个答案，而它们只是被
		// 目录/结构 这类到处都有的词拉进来的。「库里可能根本没这件事」
		// 是调用方最需要的结论——它决定了是换个词再查，还是承认要重新写一份。
		for _, h := range hits {
			if h.KeyTerm == "" {
				continue
			}
			if h.KeyMatched {
				structKeyMiss = ""
				break
			}
			structKeyMiss = h.KeyTerm
		}
		if structKeyMiss != "" {
			sb.WriteString(fmt.Sprintf("\n[none of these contain %q - the rarest word in your query; these results may be incidental (grep it to be sure)]\n",
				structKeyMiss))
		}
		var related map[string][]wordgraph.Neighbor
		var skippedTopics map[string]string
		if !noGraph {
			if g := s.wordGraphNow(); g != nil {
				// 取查询里的实词（去掉虚词与单字），最多 5 个。
				// 5 是个折中：再多就是整句话都去查，联想行会变成噪音。
				var toks []string
				toks, skippedTopics = s.queryTokens(query, 5)
				related = s.RelatedWordsFor(toks, tn.RelatedPerWord, tn.Frag)
			}
		}
		// 联想层判掉的词必须明说：藏了不说，调用方就分不清「没联想」与「没查」。
		// 其余两种「藏」就在各自的行上：折叠写 ↳，低分写 [low relevance]——
		// 同一件事不在两处各说一遍，否则减噪的改动自己又制造噪音。
		skippedLine := relatedSkippedLine(skippedTopics)

		structured := map[string]any{
			"hits": structHits,
			// keyMiss 非空：这次的命中里一个都没含查询的关键词，
			// 程序消费者据此把「没答上」与「分数不够高」分开。
			"keyMiss": structKeyMiss,
			// results 是 hits 的别名：不同调用方对「命中列表」的叫法不一样，
			// 而两份投影指向同一份数据，多一个键不增加成本。
			"results": structHits,
			"count":   len(structHits),
			"scopes":  scopes,
			// query 回显与 tookMs 是给审计日志用的：调用方要能把
			// 「哪条消息、分值多少、判定放行还是拒绝」串起来。
			// 不回显查询，调用方只能在外面拼字符串对账，而对不上的时候
			// 分不清是「这条消息没查」还是「查了但改写了查询词」。
			"query":  query,
			"tookMs": time.Since(tRecall).Milliseconds(),
		}
		if len(related) > 0 {
			// related 的形状是 {查询词: [{word,weight,kind}]}。
			// 保留 kind 让调用方能区分「一起出现过」与「意思相近」——
			// 这两种证据的强度不同，混在一起报等于丢掉信息。
			structured["related"] = related
		}
		if len(skippedTopics) > 0 {
			// 判掉的查询词与原因也要进结构化输出：调用方要能区分
			// 「没联想」与「我们没查」，否则它会把两者当成同一件事。
			structured["related_skipped"] = skippedTopics
		}
		if n := foldedCount(groups, turnGrps); n > 0 {
			structured["folded"] = n
		}
		if n := len(hits) - previewN; n > 0 {
			structured["preview_hidden"] = n
		}
		// 构建中必须标注：这次命中的是「已建好的那部分索引」。
		// 不标的话，调用方无法判断「只有这几条」还是「还有更多没索引到」。
		if prog := s.indexProgressNow(); prog.Building() {
			structured["index_building"] = true
			structured["index_progress"] = map[string]any{
				"phase": prog.Phase, "done": prog.Done, "total": prog.Total, "percent": prog.Percent(),
			}
			if wantJSON {
				return TermResult{Text: jsonText(structured), Structured: structured}, nil
			}
			sb.WriteString("[note: " + prog.Line() + "]\n")
		}
		if len(related) > 0 {
			// 排版：每个查询词一行，邻居用空格分隔并带权重。
			//
			// 权重放在括号里而不是省略：调用方靠它判断「这条联想有多硬」。
			// 共现权重无上界（idf 加权和），语义权重是 0..1 的归一化分，
			// 所以两者都保留两位小数，让读者自己看量级。
			for _, k := range relatedKeys(related) {
				sb.WriteString(fmt.Sprintf("[related to %s] %s\n", k, relatedLine(related[k])))
			}
		}
		if wantJSON {
			return TermResult{Text: jsonText(structured), Structured: structured}, nil
		}
		if skippedLine != "" {
			sb.WriteString(skippedLine + "\n")
		}
		return TermResult{
			Text:       strings.TrimRight(sb.String(), "\n"),
			Structured: structured,
		}, nil

	case "srecall":
		// srecall <text> [--scope <tree>]
		//
		// 语义增强召回：向量（跨语言、摸「为什么」）+ BM25（精确字面）
		// 两路融合。命中 thought 时自动带出同轮 record。
		return s.execSRecall(rest, c)

	case "read":
		// read <addr>
		//
		// recall: off 的目录读不出来。之前只解析不执行——声明写着"不许被翻到"，
		// read 照样给全文，等于那句声明是装饰。
		// read <addr> [<addr> ...]
		//
		// 支持一次读多篇：模型经常需要同时看几篇才能回答一个问题，
		// 一篇一次往返会让它转向 rg。
		//
		// 怎么吐出来：缺省是「正文 + 溯源一行」，--raw 原样整份文件，
		// --bare 只给正文。见 noterender.go：frontmatter 实测 95 字符，
		// 而 agent 侧取工具返回值的前 120 个字符做摘要——原样吐整份文件
		// 时，摘要里一个字正文都没有。
		wantRaw := hasFlag(rest, "--raw")
		wantBare := hasFlag(rest, "--bare")
		if wantRaw && wantBare {
			// 两个都要：没说清想要什么。猜一个比报错贵。
			return TermResult{}, forbiddenf(nil, "read: --raw and --bare contradict each other (--raw gives the whole file, --bare gives only the body)")
		}
		rest = stripFlags(rest, "--raw", "--bare")
		// --around N：从这一轮出发，前后各看 N 轮。
		//
		// 命中一条记忆之后人问的下一个问题几乎总是「然后呢」或「这是
		// 怎么来的」。早先只能拿到一个 ↳ 同轮 指针，往前往后要靠自己
		// 猜地址——而地址里的轮次 id 是时间戳，猜不出来。
		//
		// 与 --raw/--bare 互斥：那两个是「这一篇的字节」，这个是
		// 「这一片区域有哪几轮」，两种问题不该混在一个输出里。
		around := -1
		if rv, ok := takeFlagValue(rest, "--around"); ok {
			rest = rv.rest
			n, err := strconv.Atoi(strings.TrimSpace(rv.val))
			if err != nil || n < 0 {
				return TermResult{}, invalidf(nil, "read: --around needs a non-negative number, got %q", rv.val)
			}
			around = n
			if wantRaw || wantBare {
				return TermResult{}, invalidf(nil,
					"read: --around lists neighbouring turns; it cannot be combined with --raw/--bare")
			}
		}
		fields := splitWords(rest)
		for i := range fields {
			fields[i] = restorePayload(fields[i])
		}
		if len(fields) == 0 {
			return TermResult{}, invalidf(nil, "read syntax: read <addr> [<addr> ...]")
		}

		if around >= 0 {
			if len(fields) != 1 {
				return TermResult{}, invalidf(nil, "read --around: expected exactly one address, got %d", len(fields))
			}
			proj, br, path, err := s.resolveAddr(fields[0], c)
			if err != nil {
				if ref := asRefusal(err); ref != nil {
					return TermResult{}, ref
				}
				return TermResult{}, err
			}
			if !s.allowed(c, proj, br, configBitRead) {
				return TermResult{}, forbiddenf(
					map[string]any{"addr": fields[0], "project": proj, "branch": br},
					"read %s: %s", fields[0], s.denyReason(c, proj, br, configBitRead))
			}
			// 锚点从地址本身算：给的是部件就用它的轮次目录，
			// 给的已经是目录就用它自己。都不沾轮次就没有「附近」可言。
			dir := path
			if !isRoundDirName(pathBase(dir)) {
				dir = roundDirOf(path)
			}
			if dir == "" {
				return TermResult{}, invalidf(nil,
					"read --around: %s is not part of a turn (its path has no turn directory)",
					fields[0])
			}
			anchor := &turn{dir: dir, rep: memory.Block{Project: proj, Branch: br, Path: dir}}
			// 锚点的代表块换成真正的 q.md（如果这一轮有），标签才是问句。
			if repo, gerr := s.projects.Get(proj); gerr == nil {
				if files, lerr := s.roundFiles(repo, br, dir); lerr == nil {
					for _, f := range files {
						if f == dir+"/q.md" {
							anchor.rep.Path = f
							break
						}
					}
				}
			}
			txt, werr := s.execWindow(c, anchor, around, around)
			if werr != nil {
				return TermResult{}, werr
			}
			if txt == "" {
				return TermResult{Text: "no turns around " + fields[0], Empty: true, EmptyReason: string(RefusalNotFound)}, nil
			}
			return TermResult{Text: txt}, nil
		}

		var out strings.Builder
		missing := []string{}
		for _, addr := range fields {
			proj, br, path, err := s.resolveAddr(addr, c)
			if err == nil && !s.allowed(c, proj, br, configBitRead) {
				// 「看不见」不是「没有」：把它写进正文继续跑，调用方会以为
				// 这条记忆不存在，而真相是这张凭证不该看它。
				//
				// issue #12 把它归为 forbidden：协议层必须能分开这两种情况，
				// 否则一次越权读取的表现与「读到空」完全一致。
				return TermResult{}, forbiddenf(
					map[string]any{"addr": addr, "project": proj, "branch": br},
					"read %s: %s", addr, s.denyReason(c, proj, br, configBitRead))
			}
			if err != nil {
				// 带种类的拒绝（越界 / 无权 / 地址形态错）是**结论**，
				// 不是「这次没取到」：并进 missing 会让一次越权读取看起来
				// 像一次普通的空结果（issue #12）。
				if ref := asRefusal(err); ref != nil {
					return TermResult{}, ref
				}
				missing = append(missing, addr+"("+err.Error()+")")
				continue
			}
			repo, err := s.projects.Get(proj)
			if err != nil {
				missing = append(missing, addr+"(project does not exist)")
				continue
			}
			d, err := repo.Read(br, path)
			// 目录地址 = 整轮（或列目录）。
			//
			// 按部件读的代价不是「多几次往返」，是上下文断裂：搜到第 3 片
			// 思维链，只读第 3 片就回答，前提是什么、结论是什么全不知道。
			// 存储上分开是为了内容寻址与跨轮去重；读的时候必须拼回来。
			if err != nil {
				if files, derr := s.dirEntries(repo, br, path); derr == nil && len(files) > 0 {
					if wantRaw || wantBare {
						// 目录没有「唯一正文」可给：--raw 是字节精确契约，
						// 悄悄退回整轮渲染等于撕毁它。
						return TermResult{}, invalidf(nil,
							"read %s: --raw/--bare need a single file, and this is a directory (read it without flags to get the whole turn)", addr)
					}
					var view string
					if roundDirOf(path+"/x") != "" {
						view, derr = s.renderRound(repo, br, path, files)
					} else {
						view = renderDirList(path, files)
					}
					if derr == nil {
						s.weights.Bump(memory.MakeID(proj, br, path), time.Now().Unix())
						if len(fields) > 1 {
							out.WriteString("==== " + addr + " ====" + "\n")
						}
						out.WriteString(view)
						if !strings.HasSuffix(view, "\n") {
							out.WriteString("\n")
						}
						continue
					}
					err = derr
				}
			}
			if err != nil {
				// 没写 @branch 时跨分支兜一次。
				//
				// 为什么需要：地址写成 zero-agi/2026-10-28/x.md 时，默认分支通常
				// 是零号分支（没内容），而文件其实在 record 或 thought 上。
				// 用户不知道「默认分支」是哪个，也不该知道——他手里只有路径。
				// 唯一命中就直接给；多分支都有就列出来消歧；都没有才报 not found。
				if strings.Contains(addr, "@") {
					missing = append(missing, fmt.Sprintf("%s(not found on %s@%s)", addr, proj, br))
					continue
				}
				cands := s.branchCandidates(repo, path, c, proj)
				switch len(cands) {
				case 0:
					// 找过哪条分支必须写出来。
					//
					// 「not found」不说是哪条分支，就会被读成「记忆丢了」：
					// 同一个文件 ls 里有、换个写法就 not found，而真相是
					// 不带 @branch 的地址落到默认分支。默认分支是服务端的
					// 概念，调用方手里只有路径，没义务知道它。
					missing = append(missing, fmt.Sprintf("%s(not found on %s@%s)", addr, proj, br))
					continue
				case 1:
					found, ferr := repo.Read(cands[0], path)
					if ferr != nil {
						missing = append(missing, addr+"(not found)")
						continue
					}
					br, d = cands[0], found
				default:
					// 多分支同路径：不猜，把选择权交回去。
					missing = append(missing, fmt.Sprintf("%s(found on %s; add @branch)", addr, strings.Join(cands, ", ")))
					continue
				}
			}
			// 权重键必须与索引键一致（带分支），否则 read 强化对
			// 不带分支的地址记账、索引却按带分支的键查，永远对不上。
			//
			// 只 bump 一个键。旧版同时 bump MakeID 键和 proj/path 旧键，
			// 同一份记忆的计数被劈成两半，权重按一半算。
			nowUnix := time.Now().Unix()
			s.weights.Bump(memory.MakeID(proj, br, path), nowUnix)
			if len(fields) > 1 {
				// --bare 连这个分隔也不给：它要的就是「只有正文」。
				if !wantBare {
					out.WriteString("==== " + addr + " ====\n")
				}
			}
			if wantBare {
				// 只要正文：frontmatter 与溯源行都不给。
				//
				// splitFrontmatter 会连续剥掉所有前导 frontmatter 层
				// （外层信封 + 内层 layer/session/at/part），所以这里拿到的
				// 是真的正文。早先它只剥一层，--bare 的输出开头还留着
				// `layer: thought / session: … / at: … / part: 3/6` 四行。
				_, body, _ := splitFrontmatter(string(d))
				out.WriteString(strings.TrimSpace(body))
				out.WriteString("\n")
			} else {
				prov, _ := s.provFor(repo, br, path)
				out.WriteString(renderNote(string(d), prov, wantRaw))
				// --raw 是「字节精确」契约，而给每篇补的这一个换行会破坏它：
				// 文件末尾本来就带 \n，再补一个就成了两个，用 --raw 做
				// sha256 比对或写回时对不上。已有的测试为此写了
				// 「比较时忽略末尾空白」——那是把契约放松了去迁就实现。
				//
				// 所以这里按内容自己的结尾决定：已经有了就不再补。
				if !wantRaw || !strings.HasSuffix(string(d), "\n") {
					out.WriteString("\n")
				}
			}
		}
		if out.Len() == 0 {
			// 全部没取到 = **未命中**，不是失败。
			//
			// issue #12：这里早先返回 error，于是 `read A || read B` 的分层
			// 回落对 read 不成立——而 read 恰恰最需要它（先读 fact，没有就
			// 读 record）。未命中走 404，与 grep / recall / ls 同一口径。
			//
			// 「不可见」不在此列：它是凭证边界，已在上面按 forbidden 拒绝，
			// 不会被降级成「没有」。
			return TermResult{
				Text:        strings.Join(missing, ", "),
				Empty:       true,
				EmptyReason: string(RefusalNotFound),
			}, nil
		}
		if len(missing) > 0 {
			out.WriteString("\n[not retrieved] " + strings.Join(missing, ", ") + "\n")
		}
		return TermResult{Text: out.String()}, nil

	case "put":
		return s.execPut(rest, c)

	case "remind":
		return s.execRemind(rest, c)

	case "rule":
		// rule [<project>[@<branch>]]
		//
		// 规则块（100755）的全文。服务端只交出内容，什么时候注入
		// 是插件的事——push 与淡忘都在那一侧。
		return s.execRule(rest, c)

	case "trees":
		return s.execTrees(rest, c)

	case "since":
		return s.execSince(rest, c)

	case "remote-key":
		return s.execRemoteKey(rest, c)

	case "remote-secret":
		return s.execRemoteSecret(rest, c)

	case "remote":
		return s.execRemote(rest, c)

	case "fetch":
		return s.execRemoteFetch(rest, c)

	case "merge":
		if !c.canWrite() {
			return TermResult{}, forbiddenf(map[string]any{"verb": "merge", "missing": "w"},
				"merge requires w capability")
		}
		return s.execMerge(rest, c)

	case "push":
		if !c.canWrite() {
			return TermResult{}, forbiddenf(map[string]any{"verb": "push", "missing": "w"},
				"push requires w capability")
		}
		// push 的地址不是 <project>@<branch>，而是 <project> [<remote>] <branch>。
		// 直接把 rest 交给 requireBranchWide 会把 "<project>" 当地址解析，
		// 分支回落到默认分支——凭证没挂那条分支时就被判成「子树受限」，
		// 报错与实际原因完全无关。
		if err := s.requireBranchWideForPush(rest, c); err != nil {
			return TermResult{}, err
		}
		return s.execPush(rest, c)

	case "sync":
		return s.execSync(rest, c)

	case "branch":
		if err := s.requireBranchWide(rest, c); err != nil {
			return TermResult{}, err
		}
		// branch [<project> [<new> [from <src>]]]
		out, err := s.execBranch(rest, c, defaultBranch)
		return TermResult{Text: out}, err

	case "tag":
		if err := s.requireBranchWide(rest, c); err != nil {
			return TermResult{}, err
		}
		// tag [-d] <project> [<name> [<ref>]]
		out, err := s.execTag(rest, c, defaultBranch)
		return TermResult{Text: out}, err

	case "cp":
		if err := s.requireBranchWide(rest, c); err != nil {
			return TermResult{}, err
		}
		// cp <src>@<br>/<path> ... -> <dst>@<br>/[<path>]
		out, err := s.execCrossBranch(rest, c, false)
		return TermResult{Text: out}, err

	case "mv":
		if err := s.requireBranchWide(rest, c); err != nil {
			return TermResult{}, err
		}
		// mv <src>@<br>/<path> ... -> <dst>@<br>/[<path>]
		out, err := s.execCrossBranch(rest, c, true)
		return TermResult{Text: out}, err

	case "chmod":
		if err := s.requireBranchWide(rest, c); err != nil {
			return TermResult{}, err
		}
		// chmod <project>[@<branch>]/<path> rule|content
		out, err := s.execChmod(rest, c, defaultBranch)
		return TermResult{Text: out}, err

	case "role":
		// 收窄档案：命名的一组「只能更窄」的权限边界。
		//
		//	role ls
		//	role put <name> <spec> <perm> [...]
		//	role bind <name> <identity>...
		return s.execRole(rest, c)

	case "tune":
		// 运行时数值门槛：碎片判据、覆盖率、席位数……
		//
		//	tune                          看当前生效值
		//	tune set <key>=<value> ...    改服务端默认（root）
		//	tune role <name> set ...      改某个 role 的门槛（root）
		return s.execTune(rest, c)

	case "ledger":
		// 对外写动作的 provenance 账本（issue #11）。
		//
		//	ledger check <external_id>   查重：做过没有（明确二元答案）
		//	ledger put <external_id> ... 写回执（失败也要写）
		//	ledger list [--identity I] [--since T]
		return s.execLedger(rest, c)

	case "delete":
		if err := s.requireBranchWide(rest, c); err != nil {
			return TermResult{}, err
		}
		// delete <project>@<branch>/<path> [...]
		out, err := s.execDelete(rest, c, defaultBranch)
		return TermResult{Text: out}, err

	case "erase":
		// erase <project>@<branch>/<path> (世界树改写：blob 级彻底抹除)
		return s.execErase(rest, c, defaultBranch, false)

	case "replace":
		// replace <project>@<branch>/<path> -- <content> (世界树改写：全链替换为占位文本)
		return s.execErase(rest, c, defaultBranch, true)

	case "lock":
		// lock <project>@<branch>
		out, err := s.execLock(rest, c)
		return TermResult{Text: out}, err

	case "unlock":
		// unlock <project>@<branch>
		out, err := s.execUnlock(rest, c)
		return TermResult{Text: out}, err

	case "archive":
		if err := s.requireBranchWide(rest, c); err != nil {
			return TermResult{}, err
		}
		// archive <project>@<branch> [-> <project>@<as>]
		out, err := s.execArchive(rest, c)
		return TermResult{Text: out}, err

	case "reset":
		if err := s.requireBranchWide(rest, c); err != nil {
			return TermResult{}, err
		}
		// reset <project>@<branch> from <project>@<src>
		out, err := s.execReset(rest, c)
		return TermResult{Text: out}, err

	case "ref":
		// ref <tree> <addr>：在树里追加一条指向已有切片的引用（不复制正文）。
		out, err := s.execRef(rest, c)
		return TermResult{Text: out.Text, Structured: out.Structured}, err

	case "diff":
		// diff <project>@<branch>  或  diff a@br --to b@br
		out, err := s.execDiff(rest, c, defaultBranch)
		return TermResult{Text: out}, err

	case "commit":
		if err := s.requireBranchWide(rest, c); err != nil {
			return TermResult{}, err
		}
		// commit [<project>[@<branch>]] [-m <msg>]
		out, err := s.execCommit(rest, c, defaultBranch)
		return TermResult{Text: out}, err

	case "pending":
		out, err := s.execPending(rest, c, defaultBranch)
		return TermResult{Text: out}, err

	case "apply":
		out, err := s.execApply(rest, c, defaultBranch)
		return TermResult{Text: out}, err
	case "write":
		if err := s.requireBranchWide(rest, c); err != nil {
			return TermResult{}, err
		}
		// write <project>[@<branch>]/<path> -- <内容>
		out, err := s.execWrite(rest, c, defaultBranch)
		return TermResult{Text: out}, err

	case "acl":
		// acl list | acl put <user> <project>[@<branch>] <perm> | acl rm <user> <target>
		return s.execACL(rest, c)

	case "config":
		// config show | config path | config put <TOML>
		out, err := s.execConfig(rest, c)
		return TermResult{Text: out}, err

	case "reload":
		if err := s.requireRootGlobal(c, 'w'); err != nil {
			return TermResult{}, err
		}
		if err := s.Reload(); err != nil {
			return TermResult{}, err
		}
		return TermResult{Text: "index rebuilt"}, nil

	case "whoami":
		return TermResult{Text: s.execWhoami(c)}, nil

	case "users":
		if err := s.requireRootGlobal(c, 'r'); err != nil {
			return TermResult{}, err
		}
		return TermResult{Text: s.execUsers().Text}, nil

	case "status":
		// 全局索引量对不同凭证来说也是信息：受限身份只该看到
		// 自己可见范围内的切片数，否则它能数出别人的记忆规模。
		//
		// 词表规模是**全局**事实（它不按项目切分），所以与 /health
		// 同一口径：只给全命名空间的调用者。早先这里无条件返回，
		// 于是 health 刻意隐藏的东西在 status 里一读就到。
		docs := 0
		for _, t := range s.treeList() {
			if !s.allowed(c, t.Project, t.Branch, configBitRead) {
				continue
			}
			docs += t.CountIndexable()
		}
		// Terms 必须在锁内读：Reload 会在 s.mu.Lock() 里整体替换 s.idxNow()，
		// 锁外调用就是和写方赛跑（-race 可复现）。
		terms := 0
		if c.Mount.Empty() {
			terms = s.idxNow().Terms()
		}

		// 语义侧与同步侧必须进 status。
		//
		// 这两个子系统都会「悄悄降级」：嵌入后端连不上时召回静默退回 BM25，
		// 同步失败时记忆只是没到另一台机器。没有状态输出，用户唯一能观察到的
		// 现象是「好像搜得不准」「好像没同步」——而这两件事本来都有明确原因。
		//
		// semanticStatus 早先写了却全仓无人调用，等于没写。
		sem := s.semanticStatus()

		// 索引关掉时第一行必须直说。
		//
		// 不说的后果：docs 恒为 0，读的人会以为「库是空的」而不是
		// 「这台机器不建索引」——两件事的处置完全不同。
		var text string
		if !s.indexEnabled {
			text = "index: disabled ([index] enabled = false; ls / log / read still work, recall / grep do not)"
		} else {
			// 进度必须第一眼可见：索引是动态过程，而半份索引的表现是
			// 「搜不到」——不写清楚，读的人会把「还没索引到」当成「没有」。
			text = s.indexProgressNow().Line()
			if c.Mount.Empty() {
				text += fmt.Sprintf("\ndocs: %d, terms: %d", docs, terms)
			} else {
				text += fmt.Sprintf("\ndocs: %d", docs)
			}
			if note := s.indexScopeNote(); note != "" {
				text += "\n" + note
			}
		}
		text += "\nsemantic: " + sem
		if c.Mount.Empty() {
			text += "\n" + embed.CapabilityLine()
			// 堆的分项占用。
			//
			// 为什么必须在一行里全给出来：ver 实测 14.18 GB 常驻，而估算只有
			// 3.4 GB（140048 篇 × 495 token 的 docTokens 切片 + 3578 万条倒排
			// + 547 MB 向量）。差四倍，而仓库里一处内存诊断都没有——只能猜。
			// 现在用 HeapAlloc 对各子系统前后做差，直接看出是谁在吃，
			// 不必再改写代码重跑一次。
			text += "\n" + s.memBreakdown()
		}

		// 关注的树：回答「有没有该看的新东西」。
		//
		// 这是原先 SSE 推送的位置。推送通道已移除——它自造了一套协议，
		// 而本服务的对外契约只有 MCP。这里给出的信息量足够调用方决定
		// 要不要真的去取：哪棵树往前跑了、从哪个 commit 开始跑的，
		// 以及该用哪条命令取差量。
		watchLines := formatWatchReport(s.watchReport(c))
		if len(watchLines) > 0 {
			text += "\nwatched:\n  " + strings.Join(watchLines, "\n  ")
		}

		// 同步状态只对全命名空间可见：远端列表与冲突路径属于跨项目信息。
		syncLines := s.syncStatusLines(c)
		if len(syncLines) > 0 {
			text += "\nsync:\n  " + strings.Join(syncLines, "\n  ")
		}
		if wl := s.workSyncLines(c); len(wl) > 0 {
			text += "\nwork-sync:\n  " + strings.Join(wl, "\n  ")
		}
		// 命令流水位：每条分支的日志长度与最新位点。
		//
		// 这是同步是否健康的直接证据——位点不涨而内容在变，说明
		// 有写入没进命令流（我们曾经因此漏掉了整个 write 动词）。
		if ol := s.opSyncLines(c); len(ol) > 0 {
			text += "\noplog:\n  " + strings.Join(ol, "\n  ")
		}
		if cl := s.workConflictLines(c); len(cl) > 0 {
			text += "\n" + strings.Join(cl, "\n")
		}
		if pl := s.patrolLines(); len(pl) > 0 {
			text += "\n" + strings.Join(pl, "\n")
		}
		if bl := ""; bl != "" && c.Mount.Empty() {
			text += "\n" + bl
		}
		if s.fanouts != nil && c.Mount.Empty() {
			if fanLines := s.fanouts.describeLines(); len(fanLines) > 0 {
				text += "\n" + strings.Join(fanLines, "\n")
			}
		}

		prog := s.indexProgressNow()
		return TermResult{
			Text: text,
			Structured: map[string]any{
				"docs":     docs,
				"terms":    terms,
				"clock":    s.Clock(),
				"semantic": sem,
				"sync":     syncLines,
				"index_progress": map[string]any{
					"phase":    prog.Phase,
					"done":     prog.Done,
					"total":    prog.Total,
					"percent":  prog.Percent(),
					"building": prog.Building(),
					"err":      prog.Err,
				},
			},
		}, nil

	case "grep":
		// grep 不靠倒排表：它扫内存树里的候选块、读盘做正则匹配。
		// 倒排只在「中文二字组」时用于收窄候选，而那一支自带
		// idx.Docs() >= len(cands) 的守卫，索引关闭时自然跳过。
		//
		// 早先这里报错拒收，那是同一个 bug 的另一面：把「不建倒排表」
		// 错当成「没有树」。
		// grep [-i] [-c|-l] <pattern> --in <addr>[,<addr>...]
		//
		// 正则匹配全文，带上下文。
		// 模型换 bash 的头号原因就是想搜精确串（比如 "254203716" 或 "BlackEgg"）
		// 而 BM25 不擅长这类纯符号/专有名词。给它原生的 grep，它就不用换工具。
		//
		// # 只接受具体文件，不接受树（2026-12-10 用户定下）
		//
		// 早先这里是 `--scope <tree>`。但树能大到什么程度不由调用方控制：
		// `--scope BlackEggAI/zero@main.chat` 是 59041 篇正文，按实测
		// 1.6 ms/篇算是 94 秒——仍然超时。所以「给了范围」在 grep 上是个
		// 假的安全感：它只是把超时从「全库」挪到「一大棵树」。
		//
		// 唯一可控的输入是**具体文件**：一篇的正文就那么多，几篇加起来
		// 仍然是几篇。而调用方手里通常已经有这些地址——上一句 recall 的输出。
		//
		// 需要「在一棵树里找」时两步走：先 `recall ... --scope <树>` 拿候选
		// 地址（走索引，快），再 `grep ... --in <那些地址>`。
		//
		// 未知选项必须报错：`grep -c . zero-agi` 早先会把 "-c" 编进正则，
		// 最后返回 "no matches"——调用方据此得出「库里没有」，而事实只是参数错了。
		// 大小写语义与 shell 的 grep 对齐：**默认敏感，-i 不敏感**。
		//
		// 早先这里无条件编成 (?i)（永远不敏感），于是 "ADB" 与 "adb"
		// 分不开：想只找大写的那批命中，做不到。而调用方的直觉来自
		// shell grep——默认敏感、加 -i 才不敏感。语义与直觉不一致时，
		// 模型会写出 `grep -i x`，然后被当成未知 flag 拒掉，白跑一趟。
		//
		// 这里接受 -i / --ignore-case；其余未知选项仍然报错——
		// `grep -c . zero-agi` 早先会被编进正则，最后返回 "no matches"，
		// 调用方据此得出「库里没有」，而事实只是参数错了。
		ignoreCase := false
		if hasFlag(rest, "-i", "--ignore-case") {
			ignoreCase = true
			rest = stripFlags(rest, "-i", "--ignore-case")
		}
		// -c：只报数量，不返回上下文（与 shell grep -c 同义）。
		//
		// 为什么值得做一个真开关而不是容忍它：模型判断「这条记忆到底存在多少处」
		// 时只需要数字，返回几十行上下文纯属浪费；而装作接受却不实现，
		// 会让它以为拿到了计数。
		countOnly := false
		if hasFlag(rest, "-c", "--count") {
			countOnly = true
			rest = stripFlags(rest, "-c", "--count")
		}
		// -l / --files-only：只列命中的条目地址（issue #9 的第二件事）。
		//
		// 为什么必须有：语义召回（recall）对纯符号/数字/端口不灵，grep 是
		// 唯一替代路径；而「哪些条目提到过 X」这种巡检既不需要上下文行，
		// 也不该被行级截断砍掉后半截清单。
		filesOnly := false
		if hasFlag(rest, "-l", "--files-only") {
			filesOnly = true
			rest = stripFlags(rest, "-l", "--files-only")
		}
		if countOnly && filesOnly {
			return TermResult{}, invalidf(nil, "grep: -c and -l cannot be combined (choose count or filenames)")
		}
		// --in <addr>[,<addr>...]：只在给定的这几篇里搜。
		//
		// 这是 grep 唯一接受的输入形状：grep 的定位是「这个字面在**这几篇**
		// 里的哪一行」，而不是「哪儿有这个字」。而 --in 的值通常就是上一步
		// recall 的输出地址。
		//
		// 可重复、可逗号分隔：一次给多篇不用写一串 --in。
		// 必须在 splitScopes 之前摘掉，否则地址会被当成 pattern 的一部分
		// （splitScopes 把所有非开关词拼成 query）。
		var inAddrs []string
		for {
			rv, ok := takeFlagValue(rest, "--in")
			if !ok {
				break
			}
			rest = rv.rest
			for _, part := range strings.Split(rv.val, ",") {
				if p := strings.Trim(strings.TrimSpace(part), "/"); p != "" {
					inAddrs = append(inAddrs, p)
				}
			}
		}
		if bad, ok := unknownFlag(rest); ok {
			// 以 - 开头的搜索词：必须当搜索词，不能当开关。
			//
			// 这个库的内容大半是命令行开关（--at / --as / --role / --around），
			// 而 `grep --at` 早先直接报 unknown flag——于是「搜库里有没有
			// 提过 --at」这件最自然的事做不到，而报错信息说它是「未知开关」。
			//
			// 判据：不在白名单里的、看起来像开关的 token，**第一个**就是搜索词。
			// 不靠白名单反过来列（开关只会越来越多），而是默认它是字面量。
			// 真要搜的东西正好叫 -i / -c / -l 时，用 vars 传：`grep $P --in <addr>`。
			return TermResult{}, invalidf(nil,
				"grep: unknown flag %q (supported: --in, -i, -c, -l, --files-only). "+
					"To search for a literal that starts with '-', pass it through vars: `grep $P --in <addr>`",
				bad)
		}
		// --scope 不再是合法输入：树的大小不受调用方控制，而「一大棵树」
		// 与「全库」在代价上没有区别（实测 @main.chat = 59041 篇 ≈ 94 秒）。
		// 报错要说清替代做法，否则调用方会以为只是写法问题，换棵树再试一次。
		if hasFlag(rest, "--scope") {
			return TermResult{}, invalidf(nil,
				"grep: 不接受 --scope（一棵树可能大到超时：正文篇数不受调用方控制）。\n"+
					"grep 只接受具体文件，两步走：\n"+
					"  1) recall <词> --scope <树>     先拿到候选地址\n"+
					"  2) grep <pattern> --in <地址>   只在那几篇里找")
		}
		pattern, scopes := splitScopes(rest)
		if pattern == "" {
			return TermResult{}, invalidf(nil, "grep syntax: grep [-i] [-c | -l] <pattern> --in <addr>[,<addr>...]")
		}
		// 范围必填，且只能是具体文件。
		//
		// 2026-12-10 实测（140762 篇）：`grep 身份`（无范围，命中 6520 篇）
		// 26.1 秒；`grep zero` / `grep 我` / `grep a|b` 直接 90 秒超时。
		// 而 706 篇是 1.2 秒——所以代价完全由**篇数**决定，而篇数只有
		// 「具体文件」这个形状才受调用方控制。
		//
		// 直接拒绝比跑到超时好：至少能告诉它该怎么改。
		if len(inAddrs) == 0 {
			return TermResult{}, invalidf(nil,
				"grep: 必须给具体文件。全库扫描的代价与正文篇数成正比，会慢到超时。\n"+
					"  grep <pattern> --in <addr>[,<addr>...]   只在这几篇里找（recall 的结果就是地址）\n"+
					"要在一棵树里找：先 recall <词> --scope <树>，再把它的地址喂给 --in。\n"+
					"找「跟这个意思相关的有哪些」用 recall，不要用 grep。")
		}
		grepText, grepFound, grepErr := s.execGrepWith(pattern, scopes, c,
			grepOpts{ignoreCase: ignoreCase, countOnly: countOnly, filesOnly: filesOnly, addrs: inAddrs})
		if grepErr != nil {
			return TermResult{}, grepErr
		}
		if !grepFound {
			return TermResult{Text: grepText, Empty: true, EmptyReason: string(RefusalNotFound)}, nil
		}
		return TermResult{Text: grepText}, nil

	case "log":
		// log [<project>[@<branch>][:<path>]] [N]
		//
		// 类似 git log：按时间倒序看最近 N 篇（缺省 5 篇）。
		// 给了地址就只看那一棵——早先这个参数被整个忽略，
		// log @main.chat 与 log @main.shared 返回同一批内容。
		n := 5
		scope := ""
		// 未知开关必须当场报错，不能当 scope 吞掉。
		//
		// 踩过的坑（实机）：`log BlackEggAI/weft -n 4` 里 `-n` 不是数字，
		// 就成了 scope="-n"，查不到任何树，于是返回一个空字符串加
		// found=true——「开关写错了」和「这里没有记忆」长得一模一样，
		// 而调用方会照着空结果继续往下做判断。
		if bad, ok := unknownFlag(rest); ok {
			return TermResult{}, invalidf(map[string]any{"flag": bad},
				"unknown flag for log: %s\nlog [<project>[@<branch>][:<path>]] [N]", bad)
		}
		for _, f := range splitWords(rest) {
			if parsed, err := strconv.Atoi(strings.TrimPrefix(f, "-")); err == nil && parsed > 0 {
				n = parsed
				continue
			}
			if strings.HasPrefix(f, "-") {
				// 带 - 又不是计数：上面 unknownFlag 已经拦下，这里只是兜底。
				continue
			}
			scope = f
		}
		logText, logErr := s.execLog(n, scope, c)
		if logErr != nil {
			return TermResult{}, logErr
		}
		if logText == "" {
			// 「没有」在四个动词上必须是同一种形状（issue #12）。
			//
			// 尤其要把「这个 scope 根本没有」说出来：空字符串加 found=true
			// 让调用方以为查过了、只是库里空，而实际上是名字打错了。
			msg := "no entries"
			if scope != "" {
				msg = "no memory under " + scope + " (no such tree, or nothing in it yet)"
			}
			return TermResult{Text: msg, Empty: true, EmptyReason: string(RefusalNotFound)}, nil
		}
		return TermResult{Text: logText}, nil

	case "ls":
		// ls [date]
		//
		// 列出某天（缺省今天/最新一天）的全部切片。
		lsText, lsFound, lsErr := s.execLs(rest, c)
		if lsErr != nil {
			return TermResult{}, lsErr
		}
		if !lsFound {
			// 「没有」在四个动词上必须是同一种形状。
			//
			// 实测（issue #12）：同样的空结果，grep 走 404、ls 走 200，
			// 于是 `ls <空日期> || ...` 从不回落，而调用方也无从判断
			// 「没有这一天」与「这一天真的是空的」。
			return TermResult{Text: lsText, Empty: true, EmptyReason: string(RefusalNotFound)}, nil
		}
		return TermResult{Text: lsText}, nil

	default:
		if suggestion := suggestVerb(verb); suggestion != "" {
			return TermResult{}, invalidf(map[string]any{"verb": verb, "suggestion": suggestion},
				"unknown verb %q; did you mean %q?", verb, suggestion)
		}
		return TermResult{}, invalidf(map[string]any{"verb": verb},
			"unknown verb %q (if connected to a downstream MCP, this should be passed through)\n\n%s", verb, helpOverview())
	}
}

// Report 打印扫描结果，用于验证目录结构与声明是否符合预期。
//
// 这一屏输出比读文档快：它直接告诉你哪些块会被注入、哪些进索引、哪些被跳过。
func (s *Server) Report(w io.Writer, c Caller) {

	for _, t := range s.treeList() {
		if !s.branchVisible(c, t.Project, t.Branch) {
			continue
		}
		fmt.Fprintf(w, "\n=== %s ===\n", t.Project)
		for _, b := range t.Blocks {
			// 注入判据是本次调用声明的 role 的 inject 列表（见 injectBlock）：
			// 同一个块，对这个 role 是 inject，对另一个只是 index。
			// 没声明 role 时这里一个 inject 都不会有——那就是真实情况。
			tag := "index"
			if s.injectBlock(c, b) {
				tag = "inject"
			}
			if v := c.Mount.ToVirtual(b.Project, b.Branch, b.Path); v != "" {
				fmt.Fprintf(w, "  [%s] %7d  %s\n", tag, b.Size, v)
			}
		}
		st := t.Stats()
		fmt.Fprintf(w, "  --- %d blocks / %d rules / %d index bytes\n",
			st.Blocks, st.Rules, st.IndexBytes)
	}
	fmt.Fprintf(w, "\nIndex: %d blocks / %d terms\n", s.idxNow().Docs(), s.idxNow().Terms())
}

// snippet 取一块内容的摘要：优先返回命中词附近的那段，取不到就返回开头。
//
// 只读文件，不改任何状态——摘要预览不该被算作"读过"（那样 recall 会把权重也改了）。
// sentenceEnd 判断一个字符是不是句子终止符，用来把摘要窗口对齐到句首。
//
// 只认强终止符与换行：逗号、分号只是句内停顿，在那里切还是半句。
// 不认 ASCII 的 '.'——它出现在版本号、路径、文件名里的概率
// 远高于当句号用，按它对齐只会把窗口切在 v0.2.25 中间。
func sentenceEnd(r rune) bool {
	switch r {
	case '\n', '。', '！', '？':
		return true
	}
	return false
}

func (s *Server) snippet(addr, query string, limit int) string {
	body, _, _ := s.snippetWithProvenance(addr, query, limit)
	return body
}

// snippetWithProvenance 一次读取同时给出「正文摘要」「出处一行」「内容指纹」。
//
// 为什么拆成三个返回值而不是拼成一个字符串：recall 拿指纹判**同内容副本**
// （foldKey），而同一段内容被不同会话写过多份时，出处字段各不相同。
// 拼在一起会让三份副本的指纹互不相同，折叠当场失效——席位又被副本吃满。
// 所以正文归正文、出处归出处，只有展示层把它们摆在一起。
//
// 指纹必须按**整篇正文**算，不能按返回的那 240 字摘要算：
// 摘要相同的两份正文未必相同（模板开头、复制粘贴的上半段），
// 按摘要折会把不同的记忆当成副本折掉（实测 2026-12-14）。
//
// 为什么一次读而不是分别读：block 要经 treeList 遍历 + blob 解压，
// 两次读就是两次查找（解压有 bodyCache 托底，但树查找没有）。
// bodyOfAddr 按索引地址取正文。取不到返回 ok=false。
//
// 为什么不用 resolveAddr：recall 手里的地址已经带了 project@branch
// （索引就是这么存的），不需要再走一遍挂载表解析；而且那条路会按
// 调用方的默认分支改写地址，等于把「这条命中在哪个分支」丢掉。
func (s *Server) bodyOfAddr(addr string) (string, bool) {
	project, branch, path, ok := memory.SplitID(addr)
	if !ok {
		return "", false
	}
	for _, t := range s.treeList() {
		if t.Project != project || t.Branch != branch {
			continue
		}
		b, found := t.Find(path)
		if !found {
			return "", false
		}
		raw, err := s.readBlock(b)
		if err != nil {
			return "", false
		}
		return string(raw), true
	}
	return "", false
}

// filterByLiteral 只留下正文里**真的含**这段字面量的命中。
//
// 这是「精确串查找」与「按意思找」的合流点（2026-12-10 用户提议）：
// recall 先按相关度排出候选，再逐篇核对字面量。一次调用同时回答
// 「哪条在讲这件事」与「哪条真的写了这个字」——不必再单独跑一趟 grep。
//
// 为什么不直接用 BM25 查这个字面量：BM25 是相关性排序，常见词会把
// 稀有精确串淡掉。实测 `recall GOMEMLIMIT` 的首条是「你 zeromem
// 权限是 root？」——那个词根本不在文里。核对这一步是精确的。
//
// 代价与 grep 同源：读一篇正文约 1.6 ms（见 maxGrepCands 处的实测）。
// 候选来自 recall 已经排好序的命中，而 `--has` 会把候选池放大到
// hasLiteralPool，所以这个数是有界的。
func (s *Server) filterByLiteral(hits []index.Hit, literal string) ([]index.Hit, error) {
	if len(hits) > maxGrepCands {
		return nil, invalidf(nil,
			"recall --has: 候选有 %d 篇，超过上限 %d（逐篇核对正文约 1.6 ms/篇）。\n"+
				"把查询写得更具体，或用 --scope 把范围收到一棵树。",
			len(hits), maxGrepCands)
	}
	keep := make([]index.Hit, 0, len(hits))
	for _, h := range hits {
		body, ok := s.bodyOfAddr(h.Addr)
		if !ok {
			continue
		}
		if strings.Contains(body, literal) {
			keep = append(keep, h)
		}
	}
	return keep, nil
}

func (s *Server) snippetWithProvenance(addr, query string, limit int) (string, string, string) {
	var block *memory.Block
	// 索引地址是 project@branch/path；Tree.Find 接受的是仓库内路径。
	// 以前把整个 ID 直接交给 Find，分支前缀永远匹配不上，
	// recall 有命中却永远不给摘要。先拆 ID，按项目+分支找树，再传 path。
	if project, branch, path, ok := memory.SplitID(addr); ok {
		for _, t := range s.treeList() {
			if t.Project == project && t.Branch == branch {
				if b, found := t.Find(path); found {
					bb := b
					block = &bb
				}
				break
			}
		}
	} else {
		for _, t := range s.treeList() {
			if b, ok := t.Find(addr); ok {
				bb := b
				block = &bb
				break
			}
		}
	}
	if block == nil {
		return "", "", ""
	}
	data, err := s.readBlock(*block)
	if err != nil {
		return "", "", ""
	}
	text := string(data)

	// 剥掉 frontmatter：模型要看的是内容，不是元数据。
	//
	// 这里曾经自己写了一份剥法（找第一个 "\n---" 就切），只剥得掉**一层**。
	// 而真实记忆常有两层——外层是服务端信封，内层是内容自己声明的
	// layer/session/at/part。后者于是原样留在摘要窗口最前面：
	//
	//	log    → 预览第一屏是 "layer: thought / session: … / part: 3/6"
	//	recall → 命中片段同样以这四行开头
	//
	// 用户问的正是这个：「搜索的时候为啥这一段还在前面」。
	// read 那边已经改成连续剥（renderNote），这里必须走**同一个**函数——
	// 两份剥法必然漂移，而漂移只会在真实数据上暴露。
	fm, body, _ := splitFrontmatter(text)
	// 出处优先取旁挂的 .meta。正文是裸的，新写入的条目里没有 frontmatter，
	// 上面那行只会拿到零值；旧数据仍有内层信封，作兜底。
	if repo, err := s.projects.Get(block.Project); err == nil {
		if p, ok := s.provFor(repo, block.Branch, block.Path); ok {
			fm = p
		}
	}
	// 出处跟着正文一起走：剥掉的是「元数据占着第一屏」，不是「元数据不存在」。
	// 碎片里不知道谁写的、哪天的，读者就不敢用——他只能再翻两层去找原话。
	prov := provenanceShort(fm)

	text = strings.TrimSpace(body)
	// 指纹按全文算，在剥 frontmatter 之后、截窗口之前。
	key := foldKey(text)
	if text == "" {
		// 正文空但元数据在（如只有 frontmatter 的文件）：出处仍有价值，交回去。
		return "", prov, ""
	}

	// 命中词附近优先：找查询里任意一个词第一次出现的位置，往前退一点。
	// 中文没有空格，逐词找位置比做窗口切分可靠。
	best := -1
	for _, w := range splitWords(query) {
		if idx := strings.Index(text, w); idx >= 0 && (best < 0 || idx < best) {
			best = idx
		}
	}
	// 也试整串
	if best < 0 {
		if idx := strings.Index(text, strings.TrimSpace(query)); idx >= 0 {
			best = idx
		}
	}

	// best 是**字节**下标（strings.Index 的语义），而下面的窗口按 rune 数。
	//
	// 中文一个字三字节，于是这两个坐标系对不上：以前 best 直接减 60
	// 当作 rune 偏移，实际退回去的只有 20 个字，而更糟的是
	// text[start:] 按**字节**切——刀落在字中间就切出半个字。
	// 实测碎片以 `否优化。` 开头，就是上半字被削掉的残留：
	//
	//	weft · 3060 · 2026-12-05 · part 96/126
	//	否优化。
	//
	// 用户反馈的「回来的常是半句碎话」有一半出在这里。
	// 先把字节下标换成 rune 下标，之后全程用 rune 算。
	bestRune := -1
	if best >= 0 {
		bestRune = len([]rune(text[:best]))
	}

	runes := []rune(text)
	start := 0
	if bestRune > 120 {
		start = bestRune - 60
		// 起点再往前挪到最近的句首。
		//
		// 窗口从半个句子里开始，读者得先把前半句补回来才知道这段在说什么——
		// 反馈里的「回来的常是半句碎话」说的就是这个（另一半是切到半个字，
		// 已在上面的字节/rune 换算里修掉）。
		//
		// 只在 30 字内找，找不到就保持原样：宁可切在句中，
		// 也不要为了对齐句首把命中词挤出窗口。
		for i := start; i > 0 && i > start-30; i-- {
			if sentenceEnd(runes[i-1]) {
				start = i
				break
			}
		}
	}
	// 对齐到换行后，行首缩进会跟着进窗口（“  我想解决…”）。
	// 那点缩进是排版痕迹，不是内容，切掉。
	for start < len(runes) && (runes[start] == ' ' || runes[start] == '\t') {
		start++
	}

	r := runes[start:]
	if len(r) > limit {
		r = r[:limit]
		return string(r) + "...", prov, key
	}
	return string(r), prov, key
}

func (s *Server) weightCount(addr string) int {
	if s.weights == nil {
		return 0
	}
	// 单一规范键：只查 MakeID 形式。旧版还会兜底查 project/path，
	// 那是为兼容「双写两个键」而存在的；双写已取消，兜底也一并去掉。
	return s.weights.Count(addr)
}

// execGrep 在所有可 recall 的块里正则搜索，返回命中行及其上下文。
//
// scope 非空时只搜该范围下的条目。范围可以写成 project、
// project@branch 或 project@branch/subtree，与 recall 的 --scope 同一套语义。
//
// 为什么要先剥参数再编译正则：早先整个 rest 直接当正则用，
// 于是 `grep 1729 --scope daily` 会把 "--scope daily" 也编进模式里，
// 结果是必然零命中——而报错文本是「无命中」，看上去像内容不存在。
// grepOpts 是 grep 的三个开关。用一个结构体而不是三个 bool 参数：
// 调用点已经长到「false, false」看不出哪一个是哪一个。
type grepOpts struct {
	ignoreCase bool
	countOnly  bool
	filesOnly  bool

	// addrs 是 `--in` 给的具体地址（recall 的结果就是地址）。
	//
	// 为什么要有这个而不仅是 --scope：--scope 是「一棵树」，而调用方
	// 手里常常已经有 recall 返回的那几篇。就那几篇，不需要再猜树。
	addrs []string
}

// grepNarrow 把 grep 的 pattern 变成一组「取并集即可」的候选词。
//
// 返回 ok=false 表示**不能收窄**，调用方必须全扫。宁可慢，也不能
// 因为收窄而漏掉一条本该命中的记忆。
//
// # 三种 pattern，三套判据
//
//  1. 纯中文（≥2 字）：Tokenize 对汉字做二元切分，任何相邻二字组都在
//     倒排里。取这些二字组的交集，正文含这段中文就必然全部命中。
//  2. 纯字母数字：索引里的词是「整段字母数字」。正文含 sub，则它所在
//     的那个词必然**包含** sub。所以先找出所有包含 sub 的词，取它们
//     倒排的**并集**——超集，不漏。
//  3. 其余（混合、正则元字符、单个汉字）：不做收窄。
//
// 第 3 类不是懒，是没把握：混排时字面量可能跨过切分边界
// （「他水a」里的 `水a` 既不是二字组也不是整词），收窄就会漏。
func grepNarrow(idx *index.Index, pattern string) (toks []index.Token, union bool, ok bool) {
	if pattern == "" {
		return nil, false, false
	}
	han, latin := 0, 0
	for _, r := range pattern {
		switch {
		case unicode.Is(unicode.Han, r):
			han++
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			latin++
		default:
			// 标点 / 正则元字符 / 空白：不收窄。
			return nil, false, false
		}
	}
	switch {
	case han > 0 && latin == 0:
		if han < 2 {
			return nil, false, false
		}
		runes := []rune(pattern)
		out := make([]index.Token, 0, len(runes)-1)
		for i := 0; i+1 < len(runes); i++ {
			out = append(out, index.Token(string(runes[i:i+2])))
		}
		return out, false, true
	case latin > 0 && han == 0:
		words := idx.TermsContaining(pattern)
		if len(words) == 0 {
			return nil, false, false
		}
		return words, true, true
	}
	return nil, false, false
}

// maxGrepCands 是 grep 允许读的正文篇数上限。
//
// 实测（2026-12-10，140762 篇）每篇正文约 **1.6 ms**（读 git 对象 +
// 解压 + 跑正则），另有约 250 ms 固定开销：
//
//	grep -c 的 --scope BlackEggAI/zero@main   706 块   1156 ms
//	grep -c 的 --scope BlackEggAI/weft@main     8 块    288 ms
//	grep 身份（全库，6520 块）                          26 s
//	grep zero / grep $RE（14 万块）                    >90 s 超时
//
// 1000 块 ≈ 1.9 秒，是「一次显式精确查找」能接受的边界。
// 上限取 1000 而不是更高，是因为这个动词的使用者是模型：它在等，
// 而 26 秒之后调用方那边已经是超时——结果一样是失败，只是白烧了
// CPU 和用户的一次等待。
//
// 注意 706 < 1000：`--scope <一棵树>` 这种正常用法必须留在上限之内。
// 改这个数之前先量一遍上面那条 scoped 命令。
//
// ponytail: 常量不是配置项。它管的是一个该被拒绝的场景，不是一个
// 值得调的旋钮——真要按机器调，再进 tune。
const maxGrepCands = 1000

// hasLiteralPool 是 `recall --has` 用的候选池大小。
//
// 比 RecallPool（默认 12）大一个数量级：12 条是给「按意思找」用的，
// 而核对字面量要的是「那篇写着这个字的文件在不在候选里」。
// 200 × 1.6 ms ≈ 0.3 秒，仍然远低于一次 grep 全扫。
const hasLiteralPool = 200

func (s *Server) execGrepWith(pattern string, scopes []string, c Caller, opts grepOpts) (string, bool, error) {
	ignoreCase, countOnly, filesOnly := opts.ignoreCase, opts.countOnly, opts.filesOnly
	// 默认大小写敏感（与 shell grep 一致）；-i 时加 (?i)。
	//
	// 为什么不再无条件 (?i)：那等于所有检索都不区分大小写，
	// 用户想「只找大写 ADB」时无从表达。语义对齐 shell 之后，
	// 加不加 -i 就是一次显式选择。
	expr := pattern
	if ignoreCase {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return "", false, fmt.Errorf("invalid regular expression: %w", err)
	}

	// 只持锁复制一份块列表，然后**在锁外**读盘。
	//
	// 早先这里是 defer RUnlock() 包住整个扫描：main.chat 有 5233 个文件，
	// 一次 grep 要 1.4 秒，这 1.4 秒里所有写操作都被挡在锁外。
	// 症状是「搜一次，写入卡一下」——而 grep 是模型最常用的动作。
	//
	// 必须真的复制一份 Blocks 切片，不能只拷 []*Tree：
	// refreshPath 会原地改写 tree.Blocks（替换元素、增删），
	// 只拿指针读就是数据竞争。Block 本身是值类型，切片复制后
	// 每个元素（含 Read 闭包）都是稳定的。
	type treeSnap struct {
		project, branch string
		blocks          []memory.Block
	}
	snaps := make([]treeSnap, 0, len(s.treeList()))
	for _, tr := range s.treeList() {
		blocks := make([]memory.Block, len(tr.Blocks))
		copy(blocks, tr.Blocks)
		snaps = append(snaps, treeSnap{project: tr.Project, branch: tr.Branch, blocks: blocks})
	}

	// 收集候选块（顺序 = 快照顺序，输出必须可复现）。
	type cand struct {
		block memory.Block
		virt  string
	}
	var cands []cand
	for _, tr := range snaps {
		// 只判挂载表会漏掉两层：凭证 cap 与 TOML 权限。
		// grep 读的是正文，判据必须与 read 完全一致。
		if !s.allowed(c, tr.project, tr.branch, configBitRead) {
			continue
		}
		for _, b := range tr.blocks {
			if b.Hidden {
				continue
			}
			// 范围收窄：把块拼回索引地址形状，复用与 recall 同一套判定，
			// 避免两处各写一份前缀匹配而慢慢走偏。
			if !matchAnyScope(b.ID(), scopes) {
				continue
			}
			// 地址必须走 virtualPath，不能只查挂载表。
			//
			// issue #9：`@ops` / `@main.shared` 这类分支是**服务端 ACL 表**
			// 开出来的，不在凭证的挂载表里。只查挂载表会得到空串，而空串
			// 一路拼进输出就成了 `--  --`：命中的行、行号、上下文都对，
			// 唯独没有文件名，于是无法把命中落到具体条目上。
			//
			// virtualPath 对挂载表命中的分支照旧返回虚拟路径，对只被 ACL
			// 授权的分支返回可直接喂给 read 的 project@branch:path，而在
			// 子树 chroot 之外仍然返回空串。
			//
			// 空串一律跳过：那是「这条路径在这张凭证眼里不可见」的标志，
			// 放进结果就是一次隔离泄漏（同分支兄弟子树的内容会被列出来）。
			// role 的子树边界也要在扫描型动词上生效。
			//
			// grep 不走 resolveAddr：它直接遍历 treeList 读盘。只在地址解析
			// 处拦，等于「read 某个文件被拦、grep 整库把同一段内容打出来」——
			// 收窄完全失效。所有列举/检索入口都必须过同一条判定。
			if !s.roleAllowsPath(c, b.Project, b.Branch, b.Path, configBitRead) {
				continue
			}
			virt := s.virtualPath(c, b.Project, b.Branch, b.Path)
			if virt == "" {
				continue
			}
			cands = append(cands, cand{block: b, virt: virt})
		}
	}

	// 用倒排把候选缩到「含这些词的那些块」。
	//
	// # 为什么这里可以收窄，而 log/grep 早先的 O(n) 不行
	//
	// 索引是这份数据现成的、已经建好的东西：14 万个块、41 万个词、
	// 每个词一份倒排。grep 却把**全部 14 万个正文重新读一遍**——
	// 实测这条路径 53 秒，而相同规模下 BM25 检索只要 0.05 秒。
	// 差别不在实现技巧，在于「有没有先用索引缩小集合」。
	//
	// # 只在能证明收窄可靠时收窄
	//
	// 中文是二元切分（见 index.Tokenize）：一串汉字的每个相邻二字组
	// 都会成为 token，因此**任何纯中文的字面量**在正文里出现，它的
	// 每个二字组就必然在倒排里。这样的 pattern 用倒排收窄是安全的。
	//
	// 反过来，英文不行：`grep term` 要命中 `termcp` 内部的 `term`，
	// 而索引里的 token 是整个 `termcp`。所以只要 pattern 里带
	// 字母/数字/正则元字符/转义，就**完全不收窄**，退回全量扫描——
	// 慢，但正确。正确性不能拿性能换。
	//
	// 收窄不了时 cands 保持原样，下面这条全扫路径一行都不变。
	if idx := s.idxNow(); idx != nil && !s.indexProgressNow().Building() {
		if toks, union, ok := grepNarrow(idx, pattern); ok {
			// 中文：取交集（正文含这段中文 → 每个二字组都在）。
			// 英文：取并集（词元包含子串即可，超集不漏）。
			//
			// 顺序很重要：不能对每个候选各查一遍倒排（那会把每张倒排
			// 物化 N 次）。这里每个词只取一次倒排。
			var smallest []index.Posting
			acc := map[string]bool{}
			for i, tk := range toks {
				ps := idx.PostingsOf(tk)
				if union {
					for _, p := range ps {
						acc[p.Addr] = true
					}
					continue
				}
				if len(ps) == 0 {
					smallest = nil
					break
				}
				if i == 0 || len(ps) < len(smallest) {
					smallest = ps
				}
			}
			if union {
				smallest = smallest[:0]
				for addr := range acc {
					smallest = append(smallest, index.Posting{Addr: addr})
				}
			}
			if len(smallest) > 0 && len(smallest) < len(cands) {
				allow := make(map[string]bool, len(smallest))
				for _, ps := range smallest {
					allow[ps.Addr] = true
				}
				keep := make([]cand, 0, len(smallest))
				for _, cd := range cands {
					if allow[cd.block.ID()] {
						keep = append(keep, cd)
					}
				}
				// 只有确实缩小时才采用，且必须覆盖得全：索引里的文档数
				// 少于候选块数，说明有块没进索引（还没建、或该分支声明了
				// index="none"），此时收窄会漏——宁可全扫。
				if len(keep) > 0 && idx.Docs() >= len(cands) {
					cands = keep
				}
			}
		}
	}

	// `--in` 给的地址：把候选收到那几篇。
	//
	// 认三种写法，因为三种都可能是我们自己吐出去的东西：
	//
	//   entities/jian.md                            虚拟路径（树内相对）
	//   BlackEggAI/zero@main/entities/jian.md        块 ID（带 @）
	//   BlackEggAI/zero/main/entities/jian.md        块 ID 的斜杠写法（带 /）
	//
	// 第三种是 recall 实际印出来的形状——不是设计出来的，是读实测输出
	// 读出来的：`recall 竹简` 印 `BlackEggAI/weft/record/2026-11-19/…`，
	// 而项目名本身含 `/`（`BlackEggAI/weft`），所以不能靠切字符串猜
	// project/branch 的边界，只能拿候选自己的 ID 反过来拼出这个形状去比。
	//
	// 认不出的地址必须报错，不能静默当成空结果：调用方会据此得出
	// 「这几篇里没有这个字」——而真相是地址写错了。这是本仓最贵的一类
	// 错误（错误结论会一路被引用下去）。
	//
	// 但「认不出」要分两种，否则会误报：
	//
	//   地址根本不存在                 → 报错（写错了）
	//   地址存在，但被权限/role/--scope 挡住了 → 静默跳过（看不见不是写错）
	//
	// 第二种是合法的：调用方常把整棵树展开成 --in（`ls --scope <树>` 的
	// 输出），而那棵树里可能有一部分它无权看。把它当「写错」报错，会让
	// 「只给我能看的那几篇」这种正当请求直接失败。
	if len(opts.addrs) > 0 {
		want := make(map[string]bool, len(opts.addrs))
		for _, a := range opts.addrs {
			want[a] = true
		}
		keep := make([]cand, 0, len(opts.addrs))
		seen := make(map[string]bool, len(opts.addrs))
		for _, cd := range cands {
			id := cd.block.ID()
			for _, form := range []string{cd.virt, id, slashAddr(id)} {
				if form == "" {
					continue
				}
				if want[form] && !seen[form] {
					seen[form] = true
					keep = append(keep, cd)
				}
			}
		}
		var unknown []string
		for _, a := range opts.addrs {
			if seen[a] {
				continue
			}
			// 看不见：库里到底有没有这篇？
			if !s.blockExistsIgnoringVisibility(a, c) {
				unknown = append(unknown, a)
			}
		}
		if len(unknown) > 0 {
			return "", false, invalidf(nil,
				"grep --in: 认不出这些地址：%s\n"+
					"地址要写成 recall 的输出形状（`entities/jian.md`）或 `project@branch/path`。\n"+
					"也可能是这张凭证看不到它们——看不见的路径不会出现在候选里。",
				strings.Join(unknown, ", "))
		}
		cands = keep
	}

	// 代价上限：候选块数。
	//
	// 为什么必须有这个上限（2026-12-10 实测，140762 篇）：
	//
	//	grep 身份                      26.1 s   （能收窄，但「身份」太常见）
	//	grep zero                      >90 s 超时（收窄不成，全扫）
	//	grep 我（单汉字）                >90 s 超时（收窄不成，全扫）
	//	grep $RE（identity|身份|zero…）  >90 s 超时（正则，收窄不成）
	//	recall 身份                     0.61 s
	//
	// 读一篇正文 + 跑正则大约 0.05ms（并行），2000 篇约 0.1 秒。
	// 超过这个数就拒绝，而不是慢慢跑——26 秒的调用在调用方那里已经是
	// 超时，结果一样是失败，只是白烧了 26 秒 CPU 和用户的一次等待。
	//
	// 这不是「限制功能」，是承认一件事：**用常见词或正则扫全库，
	// 不是 grep 该用的场景**。grep 的定位是「这个精确字面量在哪」
	// （IP、端口、QQ 号、函数名），那些词稀有，倒排收窄后只剩几十篇。
	// 而「跟我说的这个意思相关的有哪些」是 recall 的活。
	//
	// 拒绝比慢好：拒绝会告诉调用方换个做法，慢只是让它等到超时，
	// 然后什么也不知道。
	if len(cands) > maxGrepCands {
		return "", false, fmt.Errorf("grep: 这个模式会扫 %d 篇正文（上限 %d），慢到超时——不是 grep 该用的场景。\n"+
			"grep 用于「这个精确字面量在哪」：IP、端口、QQ 号、函数名、hash。\n"+
			"换成：\n"+
			"  recall <词>                  按意思/相关度找（走倒排+语义）\n"+
			"  grep <字面量> --in <那些地址>  把范围收到几篇具体文件\n"+
			"  read <addr>                 已知地址时直接读全文",
			len(cands), maxGrepCands)
	}

	// 并行读盘 + 匹配。
	//
	// 为什么要并行：grep 不带 --scope 时要读全库 25,000 个块的正文，
	// 实测 1.3 秒。这不是「实现不好」，是本质工作量——但它是 25,000 个
	// 彼此独立的读+正则匹配，串行做完全没必要。分词和读盘本来就是
	// 这台机器上最该吃满多核的两件事。
	//
	// 输出顺序必须与串行版一致：结果按 cands 下标写回，排版仍按原顺序
	// 走。否则同一个库搜两次给两种顺序，调用方会以为内容变了。
	type blockHit struct {
		// hits 只保存命中块的行（0-based）。没命中的块整份丢弃，
		// 所以内存占用与命中数成正比，不与库大小成正比。
		lines []int
		// kept 是命中块的正文按行切好的结果——排版阶段直接用它，
		// 不再回头读第二次盘。
		kept []string
	}
	hits := make([]blockHit, len(cands))
	{
		workers := runtime.NumCPU() * 4
		if workers > 32 {
			workers = 32
		}
		if workers > len(cands) {
			workers = len(cands)
		}
		var wg sync.WaitGroup
		idx := make(chan int)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range idx {
					data, rerr := s.readBlock(cands[i].block)
					if rerr != nil {
						continue
					}
					lines := strings.Split(string(data), "\n")
					for ln, line := range lines {
						if re.MatchString(line) {
							hits[i].lines = append(hits[i].lines, ln)
						}
					}
					if len(hits[i].lines) > 0 {
						hits[i].kept = lines
					}
				}
			}()
		}
		for i := range cands {
			idx <- i
		}
		close(idx)
		wg.Wait()
	}

	var sb strings.Builder
	totalHits := 0
	// 计数模式的统计口径：一行算一处，一块算一处（与 grep -c 的“行数”对齐）。
	matchedLines, matchedBlocks := 0, 0
	// -l 的清单：上限比行级截断（30）宽得多——「哪些条目提到过 X」
	// 这个问题要的就是完整清单，截到 30 条反而要人反复换 scope 去凑。
	filesOnlyLimit := s.tuningNow(c).GrepFilesLimit
	var listed []string
	for i, cd := range cands {
		h := hits[i]
		if len(h.lines) == 0 {
			continue
		}
		matchedLines += len(h.lines)
		matchedBlocks++
		if countOnly {
			continue
		}
		if filesOnly {
			// 只列文件名（-l / --files-only）：配合 -c 就能做
			// 「哪些条目提到过 X」的巡检。
			if len(listed) < filesOnlyLimit {
				listed = append(listed, cd.virt)
			}
			continue
		}
		lines := h.kept
		sb.WriteString("-- " + cd.virt + " --\n")
		for _, ln := range h.lines {
			start := ln - 1
			if start < 0 {
				start = 0
			}
			end := ln + 2
			if end > len(lines) {
				end = len(lines)
			}
			for j := start; j < end; j++ {
				prefix := "   "
				if j == ln {
					prefix = " > "
				}
				sb.WriteString(fmt.Sprintf("%4d%s%s\n", j+1, prefix, lines[j]))
			}
			totalHits++
			if totalHits >= 30 {
				sb.WriteString("\n[truncated: too many matches; showing the first 30]\n")
				return sb.String(), true, nil
			}
		}
		sb.WriteString("\n")
	}
	if countOnly {
		if matchedLines == 0 {
			return "no matches", false, nil
		}
		return fmt.Sprintf("%d matching line(s) in %d block(s)", matchedLines, matchedBlocks), true, nil
	}
	if filesOnly {
		if len(listed) == 0 {
			return "no matches", false, nil
		}
		out := strings.Join(listed, "\n")
		if matchedBlocks > len(listed) {
			out += fmt.Sprintf("\n[truncated: showing first %d of %d matching entries]", len(listed), matchedBlocks)
		}
		return out, true, nil
	}
	if totalHits == 0 {
		// The bool is what a conditional branches on; the text is only a
		// rendering. Returning just the string would force callers to compare
		// against "no matches", and rewording that message would silently invert
		// every "fall back to the next layer" rule.
		return "no matches", false, nil
	}
	return strings.TrimRight(sb.String(), "\n"), true, nil
}

// turn 是一轮：一个目录下的 q / a / t/… 以及它的时间。
//
// 存储上它们是一片片文件（内容寻址、跨轮去重都靠这个），但凡是按时间
// 看、按时间滑的动词，看到的都该是「一轮」而不是「一片」——一轮最多能有
// 一百多片思维链，按片排的话「最近 10 条」会全落在同一轮里。
type turn struct {
	dir   string       // 轮次目录（空 = 不是轮次，是单篇文件）
	rep   memory.Block // 代表块：优先 q.md（问句是最好的标签）
	best  int          // 0 = 代表块是 q.md
	t     int64        // 这一轮发生的时刻（Unix 秒）
	dated bool         // 时间来自路径，而不是 commit
	parts int          // 这一轮有几片
}

// turnsUnder 把若干块归成轮次，并按时间倒序排好。
//
// scope 为 nil 表示不过滤。这是 recall 命中之后「往前/往后滑」和
// 「拎出一个 session」共用的那一层：它们要的都是「同一批轮次，换个筛法」。
func (s *Server) turnsUnder(c Caller, keep func(memory.Block) bool) []*turn {
	var all []memory.Block
	for _, tr := range s.treeList() {
		if !s.allowed(c, tr.Project, tr.Branch, configBitRead) {
			continue
		}
		for _, b := range tr.Blocks {
			if !s.roleAllowsPath(c, b.Project, b.Branch, b.Path, configBitRead) {
				continue
			}
			// 出处与侧挂不是记忆，不进时间轴。
			// 不滤的话最近 10 条里 6 条是 `src.md` / `ses.md`——
			// 它们的时间跟正文一样新，于是稳稳占住「最近」的位置。
			if isProvenance(b.Path) {
				continue
			}
			if keep != nil && !keep(b) {
				continue
			}
			all = append(all, b)
		}
	}

	grouped := map[string]*turn{}
	var order []*turn
	for _, b := range all {
		dir := roundDirOf(b.Path)
		key := memory.MakeID(b.Project, b.Branch, dir)
		if dir == "" {
			key = memory.MakeID(b.Project, b.Branch, b.Path)
		}
		re, ok := grouped[key]
		if !ok {
			re = &turn{dir: dir, rep: b, best: 1}
			if pathBase(b.Path) == "q.md" {
				re.best = 0
			}
			// 「有日期」的唯一判据：**路径上有日期**。
			//
			// 不认索引给的 docTime：对没有 frontmatter 的文件它会拿 commit
			// 时间兜底，而那个时间不是这条记忆发生的时刻，只是它被搬进来的
			// 时刻。一次批量迁移会让所有文档都显得「刚刚发生」，稳稳占住
			// 时间轴第一屏——而它们只是最近被搬过来。
			if d := dateInPathVirt(b.Path); !d.IsZero() {
				re.t, re.dated = d.Unix(), true
			}
			grouped[key] = re
			order = append(order, re)
		} else {
			re.parts++
			if base := pathBase(b.Path); base == "q.md" && re.best > 0 {
				re.rep, re.best = b, 0
			}
		}
	}
	// 轮次的时间取路径上那一刻（日期 + 轮次 id 里的 HHMMSS），精确到秒。
	// 同一天里有几十轮，只按天排会全塌成一条。
	for _, re := range order {
		// 文档型记忆没有轮次目录（dir 为空），时间就在它自己的文件名里。
		// 只问 dir 的话，同一天几十篇文档全停在当天零点。
		p := re.dir
		if p == "" {
			p = re.rep.Path
		}
		if t := roundTime(p); !t.IsZero() {
			re.t, re.dated = t.Unix(), true
		}
	}
	// 时间未知的排最后：它们不是「最旧」，是「不知道」。
	sort.SliceStable(order, func(i, j int) bool {
		if order[i].dated != order[j].dated {
			return order[i].dated
		}
		if order[i].t != order[j].t {
			return order[i].t > order[j].t
		}
		return order[i].rep.Path > order[j].rep.Path
	})
	return order
}

// execLog 按时间倒序看最近 N 轮。
func (s *Server) execLog(n int, scope string, c Caller) (string, error) {
	var keep func(memory.Block) bool
	if scope != "" {
		// scope 过滤：log <project>[@<branch>][:<path>] 只看那一棵。
		//
		// 早先这个参数被整个忽略，于是 log @main.chat 和
		// log @main.shared 返回同一批内容——看起来像"分支被无视"，
		// 实际是这个动词根本没有分支这个概念。
		keep = func(b memory.Block) bool {
			return addrUnderScope(memory.MakeID(b.Project, b.Branch, b.Path), scope)
		}
	}
	order := s.turnsUnder(c, keep)
	if len(order) > n {
		order = order[:n]
	}

	var sb strings.Builder
	for i, re := range order {
		b := re.rep
		t := "(no date)"
		if re.t != 0 {
			at := time.Unix(re.t, 0)
			t = at.Format("2006-01-02 15:04:05")
			// 路径上没有时分秒时只报日期。
			//
			// `2026-12-07 00:00:00` 精确得像真的，但那个零点不是记录时间，
			// 是「不知道几点」被格式化出来的。时间轴上一个假精确值会让人
			// 真去比对先后顺序，而那个顺序是零。
			if at.Format("15:04:05") == "00:00:00" {
				t = at.Format("2006-01-02")
			}
		}
		virt := s.virtualPath(c, b.Project, b.Branch, b.Path)
		if re.dir != "" {
			virt = s.virtualPath(c, b.Project, b.Branch, re.dir)
		}
		if virt == "" {
			continue
		}
		sb.WriteString(fmt.Sprintf("[%d] %s (%s)\n", i+1, virt, t))
		if snip := s.snippet(b.Addr(), "", 160); snip != "" {
			for _, line := range strings.Split(snip, "\n") {
				sb.WriteString("    " + line + "\n")
			}
		}
		sb.WriteString("\n")
	}
	return strings.TrimRight(sb.String(), "\n"), nil
}

// execLs 列出某天的切片。
// execLs 列出某天的切片。第二个返回值是「有没有匹配」——未命中要让
// 调用方在协议层看见（issue #12：四个动词同一口径）。
func (s *Server) execLs(rest string, c Caller) (string, bool, error) {

	// ls [date] [--scope <tree>]
	//
	// 踩过的坑：早先把 rest 整个当日期用。调用方写
	// `ls 2026-11-05 --scope BlackEggAI/zero@main.record:review`，
	// day 就成了整根字符串，Contains 永远不命中，返回
	// "no matching entries"——而文件明明在那里。这与 grep/recall
	// 的 --scope 处理对齐：先拆 scope，剩下的是日期。
	if bad, ok := unknownFlag(rest); ok {
		return "", false, invalidf(nil, "ls: unknown flag %q (supported: --scope, --since, --until)", bad)
	}
	// 日期区间：`ls --since 2026-11-20 --until 2026-11-25`。
	//
	// 单日（`ls 2026-11-25`）只回答「那天」，而人问的是「这阵子」——
	// 那是最常见的时间问法，不该逼人换一个动词。
	var since, until string
	if rv, ok := takeFlagValue(rest, "--since"); ok {
		since, rest = rv.val, rv.rest
	}
	if rv, ok := takeFlagValue(rest, "--until"); ok {
		until, rest = rv.val, rv.rest
	}
	lo, hi, derr := parseDayRange(since, until)
	if derr != nil {
		return "", false, invalidf(nil, "ls: %v", derr)
	}
	day, scopes := splitScopes(rest)
	if i := strings.Index(day, " "); i >= 0 {
		// 剩余参数多于一个（如两个日期）——不猜，直接报。
		return "", false, invalidf(nil, "ls: expected one date, got %q", day)
	}
	scopeMatch := func(addr string) bool { return matchAnyScope(addr, scopes) }
	// 不带日期 = 最近一天，不是「全库」。
	//
	// 早先 day 为空时不过滤，于是 `ls` 把整个库倒出来再截到 50 条，
	// 末尾写「Narrow the query」。那是一句废话：调用方已经用了最宽的
	// 查询形式，能做的只有猜一个日期。而它想问的其实是「最近有什么」。
	if day == "" && lo.IsZero() && hi.IsZero() {
		// 取不到日期就保持不过滤。
		//
		// 路径里本来就没有日期目录的库（临时笔记、手工放进去的文件）
		// 是真实存在的；在那里回「没有」等于 ls 对自己看得见的东西
		// 说看不见。没有「最近一天」时，列全部才是诚实。
		if d := s.latestDayWith(c, scopeMatch); d != "" {
			day = d
		}
	}

	// 出处与侧挂不参与列举：它们不是记忆，只是「谁写的」。
	// 不滤的后果是每一轮多两行（src.md / ses.md），一轮本来就 5~25 个文件，
	// 多出来的那两行把真正的内容挤到屏幕外，而看的人还以为它们是记忆。
	noise := func(path string) bool {
		if isProvenance(path) {
			return true
		}
		return false
	}

	var matches []memory.Block
	for _, tr := range s.treeList() {
		if !s.allowed(c, tr.Project, tr.Branch, configBitRead) {
			continue
		}
		for _, b := range tr.Blocks {
			// 用虚拟地址匹配，不用 b.Path：后者是树内路径，
			// 两个仓库里同名的日期目录会被混在一起。
			if !s.roleAllowsPath(c, b.Project, b.Branch, b.Path, configBitRead) {
				continue
			}
			if noise(b.Path) {
				continue
			}
			virt := s.virtualPath(c, b.Project, b.Branch, b.Path)
			if virt == "" {
				continue
			}
			if day != "" && !strings.Contains(virt, day) {
				continue
			}
			if !lo.IsZero() || !hi.IsZero() {
				d := dateInPathVirt(virt)
				if d.IsZero() || (!lo.IsZero() && d.Before(lo)) || (!hi.IsZero() && d.After(hi)) {
					continue
				}
			}
			if !scopeMatch(memory.MakeID(b.Project, b.Branch, b.Path)) {
				continue
			}
			matches = append(matches, b)
		}
	}
	if len(matches) == 0 {
		return "no matching entries", false, nil
	}
	sort.Slice(matches, func(i, j int) bool {
		return s.virtualPath(c, matches[i].Project, matches[i].Branch, matches[i].Path) <
			s.virtualPath(c, matches[j].Project, matches[j].Branch, matches[j].Path)
	})

	// 一轮一件。
	//
	// 早先是每个文件一行，于是 `ls 2026-11-25` 的一天吐 500+ 行，
	// 而看的人要的是「那天聊了些什么」——一轮 5~25 个文件，列文件
	// 就是把 20 行换成 1 个问题的信息量，还占掉 20 倍的窗口。
	//
	// 现在一行一轮：问句当标签，后面跟着这一轮里有什么。
	// 非轮次的（文档、随笔）保持一行一个文件。
	type lsLine struct {
		key   string       // 排序键
		label string       // 轮次地址或文件地址
		src   memory.Block // 取标签要读的那一块（空 = 不读）
		first string       // 问句首行（截断后才填）
		parts []string
		size  int64
	}
	byRound := map[string]*lsLine{}
	var lines []*lsLine

	// readBody 取正文首行当标签。取不到就不给标签——绝不让「标签」这一步
	// 把 ls 变成会失败的动词：列目录失败与记忆缺失是两回事。
	readFirst := s.firstLineOf

	// 参数指向某一轮内部时列部件，不折叠。
	//
	// 折叠的意义是「一轮 5~25 个文件换成 1 行」——但那是回答「那天聊了
	// 些什么」。当调用方已经把地址写到轮次目录（`ls <轮次目录>`），甚至
	// 更窄（`ls <轮次目录>/t`），它问的就是「这一轮里有什么」。这时再折
	// 成一行是信息损失：实测 `ls <轮次目录>/t` 只回一行
	//
	//	…/105153.744872-98-hostB 518782 bytes
	//
	// ——一个字节数，看不出这轮有 124 片思维链、也看不出哪片是哪片。
	// 而路径本身就是地址：片数的唯一用处是让人决定「要不要读整轮」，
	// 那就得把片列出来。
	//
	// 判据看参数而不看匹配结果：`ls 2026-12-05` 那天只有一轮时，列出的
	// 仍是「那天的轮次」而不是它的部件——「一行一轮」这句承诺不该随
	// 那天有几轮而变。
	expandParts := day != "" && (isRoundDirName(pathBase(day)) || roundDirOf(day) != "")

	for _, b := range matches {
		virt := s.virtualPath(c, b.Project, b.Branch, b.Path)
		if virt == "" {
			continue
		}
		dir := roundDirOf(b.Path)
		if expandParts {
			// 标签用相对轮次目录的短地址：整轮前缀对每一行都相同，
			// 重复 124 遍只把真正想看的部分挤出屏。
			rel := b.Path
			if dir != "" {
				rel = strings.TrimPrefix(b.Path, dir+"/")
			}
			lines = append(lines, &lsLine{key: virt, label: rel, src: b, size: b.Size})
			continue
		}
		if dir == "" {
			lines = append(lines, &lsLine{key: virt, label: virt, size: b.Size})
			continue
		}
		line, ok := byRound[b.Project+"@"+b.Branch+"|"+dir]
		if !ok {
			// 标签就是这一轮的目录地址：read 它就能拿到整轮。
			line = &lsLine{key: s.virtualPath(c, b.Project, b.Branch, dir)}
			line.label = line.key
			byRound[b.Project+"@"+b.Branch+"|"+dir] = line
			lines = append(lines, line)
		}
		base := pathBase(b.Path)
		switch base {
		case "q.md":
			line.src = b
		case "a.md":
			line.parts = append(line.parts, "a")
			// 没有问句时用答句当标签。
			//
			// 为什么必须退这一步：会话中途开始的轮次（插件在压缩后
			// 续写、或用户直接说下一句）只有 a.md，没有 q.md。而 ls 此前
			// 只在 q.md 上取摘要，于是这些轮次显示成
			//
			//	BlackEggAI/weft/record/2026-12-05/067/111249.263516-433-hostB   332 bytes
			//
			// ——一行一个字节数，读的人拿不到任何信息，只能挨个 read
			// 才知道那轮说了什么。而 ls 存在的全部理由就是「先扫一眼，
			// 挑一轮再读」。答句是这一轮最有信息量的那部分，用它当标签
			// 比字节数有用得多。
			//
			// 顺序保持：q.md 若有，它才是「这轮在聊什么」的准确标签
			// （答句往往以「好」「是的」开头，脱离问题读不出主题）。
			if line.src.Path == "" {
				line.src = b
			}
		default:
			if strings.HasPrefix(b.Path, dir+"/t/") {
				line.parts = append(line.parts, "t")
			}
		}
		line.size += b.Size
	}
	total := len(lines)
	lsMax := s.tuningNow(c).LsMaxEntries
	show := lines
	if total > lsMax {
		show = lines[:lsMax]
	}

	// 取标签放在**截断之后**。早先是每遇到一个 q.md/a.md 就读一次正文，
	// 于是 `ls sessions` 匹配 46,821 个块就读了 4.6 万次文件（实测 79.7 秒），
	// 而最后只显示 50 行——5 万次读里 49,950 次的结果根本没被用上。
	//
	// 标签是「撒在页面上的装饰」，不是筛选条件，所以推迟到知道要显示
	// 哪几行之后再取，语义完全不变：显示出来的每一行都还有标签。
	for _, l := range show {
		if l.src.Path != "" {
			l.first = readFirst(l.src)
		}
	}

	var sb strings.Builder
	for _, l := range show {
		if l.first != "" {
			n := 0
			for _, p := range l.parts {
				if p == "t" {
					n++
				}
			}
			tag := ""
			if hasPart(l.parts, "a") {
				tag += " 答"
			}
			if n > 0 {
				tag += fmt.Sprintf(" 思维链%d", n)
			}
			sb.WriteString(fmt.Sprintf("%s%s\n    %s\n", l.label, tag, l.first))
			continue
		}
		sb.WriteString(fmt.Sprintf("%-50s %6d bytes\n", l.label, l.size))
	}
	if total > lsMax {
		fmt.Fprintf(&sb, "... and %d more entries (total %d). Narrow the query.", total-lsMax, total)
	}
	return strings.TrimRight(sb.String(), "\n"), true, nil
}

func hasPart(ps []string, want string) bool {
	for _, p := range ps {
		if p == want {
			return true
		}
	}
	return false
}

// ── 逻辑时钟（进程内 atomic）──────────────────────────────────
//
// 唯一职责：告诉客户端「你上次看过之后，有人写过东西」。
// 单一计数器即可——时钟是「记忆库更新过」，不需要按身份分裂。
func (s *Server) Clock() int64 {
	return s.clock.Load()
}

// bumpClock 推进逻辑时钟。
//
// 时钟本身仍在用（/health、put、status 都会回报它），只是不再对外广播：
// 广播通道已随 SSE 一起移除。它的语义仍是「有人写过东西」的单调计数。
func (s *Server) bumpClock() int64 {
	return s.clock.Add(1)
}

// ExecLine 执行一行记忆 DSL，返回文本结果。
//
// 这是给内嵌调用者使用的快捷入口：它用 root 权限、默认分支、
// 无端口策略约束直接跑一条动词。宿主如果自己已经做了鉴权，就不需要
// 再走一遍 HTTP 中间件；如果它需要收窄，可以通过带上下文的变种调。
func (s *Server) ExecLine(ctx context.Context, line string) (string, error) {
	return s.ExecLineVars(ctx, line, nil, nil)
}

// ExecLineVars 是带 vars/args 的嵌入式入口。
//
// 嵌入方（pkg/zeromem）必须走这里而不是先自行展开再传整行：
// 展开与解析现在都在 termcp 的 Subst 里做，两套并存会把值替换两次
// （第一次得到 base64 原子，第二次把原子当内联正文再编码一次），
// 存进库的是原子串而不是原文——实测 recall 因此找不到刚写的内容。
func (s *Server) ExecLineVars(ctx context.Context, line string, vars map[string]string, args []string) (string, error) {
	c := s.rootCaller()
	viewer := Viewer{Channel: "embedded"}
	res, err := s.execTermVars(line, vars, args, viewer, c)
	if err != nil {
		return "", err
	}
	return res.Text, nil
}

// Mux 返回完整的路由表，供嵌入式宿主整体挂载。
func (s *Server) Mux() http.Handler {
	// 管理面是否出现，只能由调用方显式要求。
	//
	// 早先这里写死 WebUI: true，于是 SDK 宿主把整个 mux 挂出去时
	// 会带上一套管理接口——而口令引导只在配置里声明 webui 时才发生，
	// 结果是「管理台在、但没人能登录」，同时它还多占了 / 与 /api
	// 两个路由，把宿主的同名路径挤掉。
	return s.muxFor(ListenBlock{Allow: []string{"*"}, WebUI: true})
}

// ReposMux 只暴露 HTTP Git 端点（/repos/）。
func (s *Server) ReposMux() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/", s.handleGitHTTP)
	return mux
}

// requireBranchWide 阻止路径受限挂载做分支级操作。
//
// 挂载可以收窄到分支内的一个子树（Path，见 Mount.LookupPath）。
// 子树分身读写自己世界里的内容没问题——那条路走 resolveAddr 的
// PathVisible 检查；但 branch/tag/reset/push 这些动词的作用域是
// 整条分支，一个只挂了 record/贴吧 的凭证去 reset main.record
// 等于用自己的门钥匙拆整栋楼。
//
// 全命名空间（空挂载表）与整分支挂载直接放行。
// requireBranchWideForPush 对 push 的语法做整分支检查。
//
// push 的地址形态是 <project> [<remote>] <branch>，不是 <project>@<branch>。
// 拿它去喂 requireBranchWide 会把项目名当地址、分支回落到默认分支，
// 于是「凭证没挂默认分支」被误报成「子树受限」——两件完全无关的事。
func (s *Server) requireBranchWideForPush(rest string, c Caller) error {
	fields := strings.Fields(stripFlags(rest, "--snapshot", "--force", "-f", "--force-snapshot", "--json"))
	if len(fields) < 2 {
		// 参数不全，交给 execPush 报它自己的错。
		return nil
	}
	project := fields[0]
	branch := fields[len(fields)-1]
	if i := strings.Index(branch, ":"); i >= 0 {
		branch = branch[:i]
	}
	branch = strings.TrimPrefix(branch, "refs/heads/")
	if branch == "" {
		return nil
	}
	if !c.Mount.BranchWide(project, branch) && s.branchVisible(c, project, branch) {
		return nil
	}
	if !c.Mount.BranchWide(project, branch) {
		return forbiddenf(map[string]any{"project": project, "branch": branch},
			"%s@%s is mounted with a path subtree (%q); this operation acts on the whole branch and is not available to this credential",
			project, branch, c.Mount.rootOf(project, branch))
	}
	return nil
}

func (s *Server) requireBranchWide(rest string, c Caller) error {
	// 先剥离通用旗标，避免把 --snapshot / --force / --json 当成项目地址
	rest = stripFlags(rest, "--snapshot", "--force", "-f", "--force-snapshot", "--json")
	fields := splitWords(rest)
	if len(fields) == 0 {
		return nil
	}
	addr := fields[0]
	proj, br, _, err := s.parseBranchAddr(addr)
	if err != nil {
		proj = addr
		br = ""
	}
	// 地址里认不出真实项目时，不在这里替动词下结论。
	//
	// 2026-12-10 狗粮实测：`cp <相对路径> --to <...>` 报的是
	//   "2026-10-10/138/230032.274558-2-3060.md@ is mounted with a path
	//    subtree (\"\"); this operation acts on the whole branch"
	// ——一句和「相对路径缺分支」毫无关系的胡话，因为它把整个相对路径
	// 当成了项目名。真正该说话的是 execCrossBranch，它知道缺的是分支。
	if !s.projectExists(proj) {
		return nil
	}
	// 凭证里根本没挂这条分支，但服务端授权表给了它——那它就没有子树可拆，
	// 整条分支都是它被授予的范围。不补这一条，ACL 开出来的共享分支
	// 能读能写，却做不了 write（write 走的是这条整分支检查），
	// 报错还说「被子树收窄」，与实际原因完全无关。
	if !c.Mount.BranchWide(proj, br) && s.branchVisible(c, proj, br) {
		return nil
	}
	if !c.Mount.BranchWide(proj, br) {
		return forbiddenf(map[string]any{"project": proj, "branch": br},
			"%s@%s is mounted with a path subtree (%q); this operation acts on the whole branch and is not available to this credential",
			proj, br, c.Mount.rootOf(proj, br))
	}
	return nil
}

// jsonText 把一个对象格式化成一行紧凑 JSON（用于 --json 动词）。
// 永远不返回空串；序列化失败退回一个带 error 键的合法 JSON。
func jsonText(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf(`{"error":%q}`, err.Error())
	}
	return string(b)
}
