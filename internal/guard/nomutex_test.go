package guard

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// lockRef 是一处违规引用：位置 + 说清楚是什么写法。
type lockRef struct {
	Pos  token.Position
	What string
}

// findLockRefs 在一个源的 AST 里找出全部对互斥锁的引用。
//
// 判断依据是**引用**而不是语法位置：只要某个选择器的包名解析到标准库
// sync、成员名在 Banned 里，无论在字段、变量、参数、复合字面量还是
// 类型断言里出现，都算违规。这样「换个语法位置」不再是一条绕过路径。
//
// 两种隐蔽写法单独处理：
//   - import 别名：`import m "sync"; m.Mutex` —— 按 import 的路径解析别名，不看包名；
//   - 点导入：`import . "sync"; Mutex{}` —— 名字失去了包名前缀，无从区分
//     是本地类型还是 sync 的，所以直接禁掉「点导入 sync」这个动作本身。
func findLockRefs(fset *token.FileSet, f *ast.File) []lockRef {
	banned := map[string]bool{}
	for _, n := range Banned {
		banned[n] = true
	}

	// 每个文件各自解析 sync 的本地叫法。
	aliases := map[string]bool{}
	dotImported := false
	for _, im := range f.Imports {
		path := strings.Trim(im.Path.Value, `"`)
		if path != "sync" {
			continue
		}
		if im.Name == nil {
			aliases["sync"] = true
			continue
		}
		if im.Name.Name == "." {
			dotImported = true
			continue
		}
		if im.Name.Name != "_" {
			aliases[im.Name.Name] = true
		}
	}

	var out []lockRef
	if dotImported {
		out = append(out, lockRef{
			Pos:  fset.Position(f.Pos()),
			What: `sync is dot-imported: a bare Mutex{} cannot be told apart from a local type`,
		})
	}
	if len(aliases) == 0 {
		return out
	}

	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || !aliases[pkg.Name] || !banned[sel.Sel.Name] {
			return true
		}
		out = append(out, lockRef{
			Pos:  fset.Position(sel.Pos()),
			What: "sync." + sel.Sel.Name,
		})
		return true
	})
	return out
}

// TestNoMutexInSource 是全局无锁门禁。
//
// 判据很硬：任何地方引用 sync.Mutex / sync.RWMutex / sync.Cond / sync.Locker，
// 这条测试就失败——包括字段、变量、参数、复合字面量、指针、别名导入。
//
// 依据见 nomutex.go 的包注释：锁内做 I/O 造成的死锁，termcp 记了 10+ 次，
// zero-memcp 记了 1 次进程直接没掉（fatal error，没有 recover 机会）。
func TestNoMutexInSource(t *testing.T) {
	root := moduleRoot(t)
	var offenders []string
	scanned := 0

	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", ".ext-align", "dist", "bin":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if perr != nil {
			// 解析不了的文件不能当成「检查过」：记下来，让门禁失败。
			offenders = append(offenders, path+": cannot be parsed, so it cannot be checked: "+perr.Error())
			return nil
		}
		scanned++
		for _, ref := range findLockRefs(fset, f) {
			offenders = append(offenders, ref.Pos.String()+": "+ref.What)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}

	// 走错目录、或 walk 提前退出时，上面的 offenders 会是空的——
	// 那正是「门禁悄悄失效」的样子。用规模下限把这种情况变成失败。
	if scanned < 100 {
		t.Fatalf("只扫到 %d 个 .go 文件，门禁没有覆盖整个模块（moduleRoot=%s）", scanned, root)
	}

	if len(offenders) > 0 {
		sort.Strings(offenders)
		t.Fatalf("发现互斥锁引用（门禁禁止 sync.Mutex/RWMutex/Cond/Locker）：\n  %s\n\n"+
			"替代方案（按优先级）：\n"+
			"  1. 读多写少的 map/slice → atomic.Pointer[不可变快照]（拷贝-修改-交换）\n"+
			"  2. 每 key 独立、无跨 key 不变量 → sync.Map\n"+
			"  3. 需要串行化的写 → 一槽 channel 令牌 + 超时（见 server/token.go）\n"+
			"  4. 锁内做 I/O 的重活 → 单飞 channel 或 CAS 的 backgroundRunner\n"+
			"  5. 聚合可变结构 → 分块 + 原子发布（见 internal/vecindex）\n\n"+
			"依据：internal/guard/nomutex.go 的包注释",
			strings.Join(offenders, "\n  "))
	}
}

// findLockRefs 自己也要被测：一份会漏的检查比没有检查更坏。
//
// 表里每一条都是一次真实发生过的绕过，或者一条必须放行的写法。
// 这些用例全在字符串里，不会触发上面的门禁。
func TestGuardCatchesEveryForm(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want int
	}{
		{"struct field", `package p
import "sync"
type T struct{ mu sync.Mutex }`, 1},
		{"package-level var", `package p
import "sync"
var mu sync.Mutex`, 1},
		{"local var", `package p
import "sync"
func f() { var mu sync.RWMutex; _ = mu }`, 1},
		{"composite literal", `package p
import "sync"
var v any = &sync.Mutex{}`, 1},
		{"pointer field", `package p
import "sync"
type T struct{ mu *sync.RWMutex }`, 1},
		{"function parameter", `package p
import "sync"
func f(m *sync.Mutex) {}`, 1},
		{"return type", `package p
import "sync"
func f() *sync.Mutex { return nil }`, 1},
		{"import alias", `package p
import m "sync"
var _ = m.Mutex{}`, 1},
		{"dot import", `package p
import . "sync"
var _ = Mutex{}`, 1},
		{"cond", `package p
import "sync"
var c *sync.Cond`, 1},
		{"locker interface", `package p
import "sync"
var l sync.Locker`, 1},
		{"two in one file", `package p
import "sync"
type T struct{ a sync.Mutex; b sync.RWMutex }`, 2},

		// 必须放行的：它们是替代路线本身。
		{"sync.Map", `package p
import "sync"
var m sync.Map`, 0},
		{"sync.Once", `package p
import "sync"
var o sync.Once`, 0},
		{"sync.WaitGroup", `package p
import "sync"
var w sync.WaitGroup`, 0},
		{"sync.Pool", `package p
import "sync"
var p sync.Pool`, 0},
		{"channel token", `package p
func f() { ch := make(chan struct{}, 1); ch <- struct{}{}; <-ch }`, 0},
		{"atomic", `package p
import "sync/atomic"
var n atomic.Int64`, 0},
		{"blank import", `package p
import _ "sync"`, 0},
		{"same name, other package", `package p
import mysync "example.com/mysync"
var _ = mysync.Mutex{}`, 0},
		{"in a string", `package p
const s = "sync.Mutex"`, 0},
		{"in a comment", `package p
// 不要用 sync.Mutex
var x int`, 0},
	}

	for _, c := range cases {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, c.name, c.src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("%s: fixture 解析失败: %v", c.name, err)
		}
		got := findLockRefs(fset, f)
		if len(got) != c.want {
			t.Errorf("%s: 抓到 %d 处，期望 %d 处：%v", c.name, len(got), c.want, got)
		}
	}
}

// moduleRoot 向上找到 go.mod 所在目录。
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for i := 0; i < 10; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatal("找不到 go.mod")
	return ""
}
