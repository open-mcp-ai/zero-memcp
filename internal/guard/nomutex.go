// Package guard 是编译期门禁：禁止在本模块里声明或使用互斥锁。
//
// # 为什么这是一道门禁而不是一条文档约定
//
// termcp 的 AGENTS.md 记着一份账：40 多个锁分 n 轮全部拆光，
// 拆的过程中清点出 10+ 次死锁（#189、#206、#207、#212、#218–#222）。
// 共同形状是同一个：**锁内做了网络/磁盘等待**，持锁者卡住，
// 后来者无限期挂着，进程表面活着但什么也不干了。
//
// zero-memcp 2026-11-16 那次 fatal error 是同一类问题的另一个出口：
// 索引是裸 map，靠调用方的 Server.mu 一条纪律保护。
// 纪律漏了两次，第二次是 runtime 直接杀进程——不是 error，没有 recover 机会。
//
// 所以这一条不做成「约定」：约定会被忘，门禁不会。
//
// # 禁的是哪一类东西
//
// 禁的是**互斥锁本身**，不是并发原语：sync.Mutex / sync.RWMutex / sync.Cond /
// sync.Locker。channel 与 atomic 不但允许，而且是唯一的替代路线——
// 它们的等待可以被写成有上界（select + 计时器）、可以被写成非阻塞
// （select + default）、也可以完全不需要等待（拷贝-改-原子发布）。
//
// # 为什么不能只查「结构体字段声明」
//
// 早先的版本只看 *ast.Field，于是两种拼写直接穿过去，而且都是门禁上线
// 之后写进来的（`make check` 当时全绿）：
//
//	2026-11-30  internal/vecindex  &sync.Mutex{}          复合字面量
//	2026-12-04  internal/server    var settingsMu sync.Mutex  变量声明
//
// 一份会漏的检查比没有检查更坏：它给的是「已检查过」的安全感。
// 所以现在按**引用**判，而不是按语法位置判——任何地方提到这四个类型名
// （字段、变量、参数、返回值、复合字面量、类型断言、泛型参数、指针）
// 都算违规，别名与点导入一并解析。
package guard

// NoMutex 让本包被 go build 编译到。
//
// 真正的检查在 nomutex_test.go：它扫描整个模块的源码 AST，
// 一旦发现对 sync.Mutex / sync.RWMutex / sync.Cond / sync.Locker 的引用就失败。
//
// 为什么用测试而不是 build tag / go:generate：
// 生成器要有人记得跑；测试在 CI 和本地 `go test ./...` 里都会跑。
type NoMutex struct{}

// Banned 记录被禁的类型名（synced 到 nomutex_test.go 的判据）。
var Banned = []string{"Mutex", "RWMutex", "Cond", "Locker"}

// Allowed 记录「sync 包里哪些是可以用的」，供人查。
//
// 这不是豁免名单，是「这些原语不在禁用范围内」的说明：
// sync.Map 是并发安全的容器，不是锁；sync.Once 是一次性初始化，
// 没有「持锁等待」的语义；sync.WaitGroup 只做计数等待；sync.Pool 复用对象。
var Allowed = []string{
	"sync.Map",
	"sync.Once",
	"sync.WaitGroup",
	"sync.Pool",
}
