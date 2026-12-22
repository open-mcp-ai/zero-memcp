package guard

import (
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestTestWaitsAreStatesNotDurations refuses a sleep that no loop and no goroutine
// owns, except the ones below — each of which is a producer or a fixture, not a wait.
//
// 规则：等待是等状态，不是等时长。
//
// 2026-12 的 Windows CI 红就是这条规则的代价：用例在「后台建索引还没跑完」
// 的窗口里就断言 recall，本机闲着永远绿，CI 上偶尔红，报出来的还是
// 「no matches in the indexed portion yet - index: building 3/3 blocks (100%)」
// 这种看起来像产品 bug 的话。修法不是把 sleep 调长，而是等那个状态。
//
// 两种形态合法，不计入：
//
//   - sleep 在 poll 循环里 = 轮询间隔：循环在第一次观察到就返回，机器慢
//     只是多转几圈，不会误判。
//   - sleep 在 goroutine 里 = 生产者故意慢，这正是一个测试能证明「事情
//     会自己落定」而不是「假设它已经落定」的办法。
//
// 「在不在里面」按**花括号**判，不按附近的若干行：从 sleep 往上走，第一个
// 深度为 0 的 `{` 就是包含它的那个块的头。用窗口写起来容易，但错的方向
// 最要命——新加的 sleep 落在上一个测试的循环后面 40 行内就会被放过。
//
// 剩下的是错的形态：测试体里等一段时长的 sleep。留着的每一个都在下面
// 具名写清理由，新的混不进来，也加不进来说不出为什么。
var allowedStandalone = []struct {
	file   string
	needle string
	why    string
}{
	{
		file:   "internal/gitstore/checkpoint_test.go",
		needle: "tick := func()",
		why:    "git 提交时间是秒粒度：要造出「两个提交落在不同秒」这个夹具，只能真的跨一秒",
	},
	{
		file:   "internal/gitstore/daily_tag_test.go",
		needle: "tick := func()",
		why:    "同上：跨秒是夹具本身，不是等某个状态",
	},
	{
		file:   "internal/gitstore/filetimes_test.go",
		needle: "tick := func()",
		why:    "同上：跨秒是夹具本身，不是等某个状态",
	},
	{
		file:   "internal/gitstore/filetimes_test.go",
		needle: "1100 * time.Millisecond",
		why:    "同上：跨秒是夹具本身，不是等某个状态",
	},
	{
		file:   "internal/gittransport/idle_test.go",
		needle: "too late",
		why:    "handler 就是那个写完响应头就假死的对端；它慢 600ms 是测的对象",
	},
	{
		file:   "internal/gittransport/transport_reuse_test.go",
		needle: "连接归还到池是异步的",
		why:    "观察的是「服务端没有收到第二条连接」——没发生的事只能给一个观察窗口",
	},
	{
		file:   "internal/server/opsubscribe_test.go",
		needle: "自己推过去被回播的事件不能叫醒本机",
		why:    "观察的是「回播没有引起 kick」——没发生的事只能给一个观察窗口",
	},
	{
		file:   "internal/server/index_snapshot_race_test.go",
		needle: "close(stop)",
		why:    "soak 窗口：一边写一边存快照跑多久是被测对象，不是等某个状态",
	},
	{
		file:   "internal/server/recall_race_test.go",
		needle: "close(stop)",
		why:    "soak 窗口：recall 与 Reload 对撞跑多久是被测对象",
	},
	{
		file:   "internal/server/recall_scope_race_test.go",
		needle: "close(stop)",
		why:    "soak 窗口：带 scope 的 recall 与写入对撞跑多久是被测对象",
	},
	{
		file:   "internal/vecindex/vecindex_test.go",
		needle: "close(done)",
		why:    "soak 窗口：读者并发跑多久是被测对象",
	},
	{
		file:   "internal/server/semantic_gate_test.go",
		needle: "给它足够时间去犯错",
		why:    "观察的是「语义追平没有去嵌入」——没发生的事只能给一个观察窗口",
	},
	{
		file:   "internal/server/write_kick_test.go",
		needle: "3 * time.Second",
		why:    "对端故意慢 3 秒，好让写入方卡在 I/O 上被观察到",
	},
}

func TestTestWaitsAreStatesNotDurations(t *testing.T) {
	// 分两截拼出来，这个文件才不会数到自己：针会在找针的那一行里出现。
	needle := "time." + "Sleep("
	root := moduleRoot(t)

	var unowned []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "node_modules", ".tmpds":
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		lines := strings.Split(string(b), "\n")
		for i, line := range lines {
			if !strings.Contains(line, needle) {
				continue
			}
			if ownedByLoopOrGoroutine(lines, i) {
				continue
			}
			// 理由找在 sleep 附近的行上，不是 sleep 那一行：夹具把记录写在
			// 间隔之后，`case` 标签写在 switch 分支上面。
			around := strings.Join(lines[max(0, i-8):min(len(lines), i+6)], "\n")
			if allowed(rel, around) {
				continue
			}
			unowned = append(unowned, rel+":"+strconv.Itoa(i+1)+" "+strings.TrimSpace(line))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}

	if len(unowned) == 0 {
		return
	}
	t.Errorf("%d sleeps in test bodies wait for a duration: a wait is a state, not a duration — poll what "+
		"you are waiting for and let the producer be slow on purpose. Only a producer or a fixture may "+
		"sleep here, and it has to say so in allowedStandalone with its reason.\nunowned: %s",
		len(unowned), strings.Join(unowned, " | "))
}

// ownedByLoopOrGoroutine reports whether the block that CONTAINS line i was opened by a
// `for` or a `go func`. Braces are counted from the sleep upwards; the first opening
// brace at depth zero is the header of the nearest enclosing block, and the walk stops
// only when a loop or a goroutine is found among the enclosing ones.
func ownedByLoopOrGoroutine(lines []string, i int) bool {
	depth := 0
	for j := i - 1; j >= 0; j-- {
		code := lines[j]
		if k := strings.Index(code, "//"); k >= 0 {
			code = code[:k]
		}
		for k := len(code) - 1; k >= 0; k-- {
			switch code[k] {
			case '}':
				depth++
			case '{':
				if depth > 0 {
					depth--
					continue
				}
				if opensLoopOrGoroutine(code[:k]) {
					return true
				}
				// Not a loop: keep walking for the next enclosing block.
			}
		}
	}
	return false
}

func opensLoopOrGoroutine(header string) bool {
	h := strings.TrimSpace(header)
	return h == "for" || strings.HasPrefix(h, "for ") || strings.HasPrefix(h, "go func")
}

func allowed(file, around string) bool {
	for _, a := range allowedStandalone {
		if a.file == file && strings.Contains(around, a.needle) {
			return true
		}
	}
	return false
}
