package server

import (
	"fmt"
	"strings"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/manifest"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// 检索的三个正交维度：**哪一层**（--role）、**哪棵树**（--scope）、
// **哪段时间**（--before/--after/--older-than）。
//
// 它们是过滤而不是排序：先按条件收窄候选，再在剩下的里面算 top-N。
// 反过来（先算 top-N 再过滤）会让条件越窄、结果越少，最后一条都不给——
// 而库里明明有。这与权限那层的顺序是同一条道理。
//
// 用 --role 而不是 --layer：用的人心里想的是「我要看问、还是看答、
// 还是看推理」。layer 是存储视角的词，role 是「这一段在对话里扮演什么」。

// parseRoleFilter 解析 --role q,a,t / --role thought / --role q。
//
// 空串表示不过滤。认得的别名都指向同一批部件名：
//
//	q / question / ask        -> q.md
//	a / answer / reply        -> a.md
//	t / thought / reasoning   -> t/NNN.md
//
// 不认识的值必须报错而不是忽略：静默忽略等于「过滤没生效」，而调用方会
// 以为结果已经按层收窄过了——它据此得出的结论（「只有一条答案」）是错的。
func parseRoleFilter(v string) (map[string]bool, error) {
	if strings.TrimSpace(v) == "" {
		return nil, nil
	}
	alias := map[string]string{
		"q": "q", "question": "q", "ask": "q", "问": "q",
		"a": "a", "answer": "a", "reply": "a", "答": "a",
		"t": "t", "thought": "t", "reasoning": "t", "思维链": "t",
	}
	out := map[string]bool{}
	for _, raw := range strings.Split(v, ",") {
		k := strings.ToLower(strings.TrimSpace(raw))
		if k == "" {
			continue
		}
		role, ok := alias[k]
		if !ok {
			return nil, fmt.Errorf("--role: unknown layer %q (supported: q, a, t — comma separated)", raw)
		}
		out[role] = true
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// roleOfAddr 判断一个地址在对话里扮演什么：q / a / t。
//
// 返回空串表示它不是轮次的部件（文档、随笔、旧布局切片）——这类内容在
// --role 过滤下一律不出现。理由：--role 问的是「这一轮里哪一段」，
// 而文档没有轮次，把它算成 q 或 a 都是撒谎。
//
// 结构判据与 layerOfAddr 同一套（父目录是轮次 id -> 部件名；
// 祖父是轮次 id 且父是 t -> 思维链），只是这里只认轮次，不认旧布局的桶。
func roleOfAddr(addr string) string {
	_, _, path, ok := memory.SplitID(addr)
	if !ok {
		return ""
	}
	dir, base := pathDirBase(path)
	if isRoundDirName(dirBaseName(dir)) {
		switch trimExt(base) {
		case "q", "a":
			return trimExt(base)
		}
		return ""
	}
	gd, _ := pathDirBase(dir)
	if isRoundDirName(dirBaseName(gd)) && dirBaseName(dir) == "t" {
		return "t"
	}
	return ""
}

// latestDayWith 返回这张凭证看得见的、最近一个有内容的日期。
//
// 扫树而不是扫索引：索引是**派生数据**（可关、可能还没建完、换 embedder
// 会清空），用它回答「最近有什么」会让 ls 在索引没就绪时回「没有」——
// 而 ls 的职责是列目录，它本来就不该依赖索引。实测：一条被索引排除的
// 分支在 ls 里应当照常列出，用索引算日期就把它整条藏了。
func (s *Server) latestDayWith(c Caller, scopeMatch func(string) bool) string {
	best := ""
	for _, tr := range s.treeList() {
		if !s.allowed(c, tr.Project, tr.Branch, configBitRead) {
			continue
		}
		for _, b := range tr.Blocks {
			if !s.roleAllowsPath(c, b.Project, b.Branch, b.Path, configBitRead) {
				continue
			}
			if provSidecar(b.Path) || strings.HasSuffix(b.Path, ".meta") {
				continue
			}
			if !scopeMatch(memory.MakeID(b.Project, b.Branch, b.Path)) {
				continue
			}
			d := ""
			for _, seg := range strings.Split(b.Path, "/") {
				if looksLikeDate(seg) {
					d = seg
					break
				}
			}
			if d > best {
				best = d
			}
		}
	}
	return best
}

// parseDayRange 解析 ls 的 --since / --until（只到天，含两端）。
//
// 接受两种形状：绝对日期（2026-11-20）和相对时长（30d / 12h / 90m）。
// 后者是实测（2026-12-10）加上的：模型第一次写的就是 `ls --since 30d`，
// 报了一句「expected a date like 2026-11-20」之后才改成绝对日期。
// 而「最近 30 天」本就是这个参数最自然的用法，不应该逼调用方自己算日期。
func parseDayRange(since, until string) (time.Time, time.Time, error) {
	var lo, hi time.Time
	// parseBound 先试绝对日期，再试相对时长（相对时长 = 今天减去它）。
	parseBound := func(flag, s string) (time.Time, error) {
		s = strings.TrimSpace(s)
		if s == "" {
			return time.Time{}, nil
		}
		if t, err := time.ParseInLocation("2006-01-02", s, time.Local); err == nil {
			return t, nil
		}
		if d, err := parseAge(s); err == nil {
			now := time.Now()
			return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local).Add(-d), nil
		}
		return time.Time{}, fmt.Errorf("%s: expected a date like 2026-11-20 or a duration like 30d, got %q", flag, s)
	}
	if t, err := parseBound("--since", since); err != nil {
		return lo, hi, err
	} else {
		lo = t
	}
	if t, err := parseBound("--until", until); err != nil {
		return lo, hi, err
	} else {
		hi = t
	}
	if !lo.IsZero() && !hi.IsZero() && hi.Before(lo) {
		return lo, hi, fmt.Errorf("--until %s is before --since %s", until, since)
	}
	return lo, hi, nil
}

// dateInPathVirt 从虚拟地址（可能带 project@branch: 前缀）里取日期。
func dateInPathVirt(virt string) time.Time {
	if i := strings.LastIndex(virt, ":"); i >= 0 && strings.Contains(virt[:i], "@") {
		virt = virt[i+1:]
	}
	for _, seg := range strings.Split(virt, "/") {
		if !looksLikeDate(seg) {
			continue
		}
		if t, err := time.ParseInLocation("2006-01-02", seg, time.Local); err == nil {
			return t
		}
	}
	return time.Time{}
}

// roundTime 从路径上取一轮发生的时刻：日期目录 + 轮次 id 里的 HHMMSS。
//
// 不读文件：日期优先布局的全部意义就是时间 O(1) 可得。取不到返回零值，
// 调用方回落到日期那一级。
func roundTime(path string) time.Time {
	d := dateInPathVirt(path)
	if d.IsZero() {
		return time.Time{}
	}
	// path 可能本身就是一个轮次目录（log 直接拿目录问时间），
	// 也可能是轮次里的一个部件。两种都要认——早先只认后者，
	// 于是每个轮次的时间都退化成当天零点，同一天几十轮全塌成一条。
	dir := path
	if !isRoundDirName(dirBaseName(dir)) {
		dir = roundDirOf(path)
	}
	base := dirBaseName(dir)
	if dir == "" || !isRoundDirName(base) {
		// 文档型记忆的名字里也带时刻（weft/<date>/<序号>/HHMMSS.微秒-端点.md），
		// 只是多了一个扩展名。不认它，同一份时间轴上所有文档都塌成当天零点：
		// log 把 11:19:57 写的文档显示成 00:00:00，同一天几十篇在时间轴上
		// 挤成一堆，按时间排序也就成了按路径排序。
		//
		// 路径上已经有的时间必须取出来用——这正是日期优先布局的意义。
		stem := strings.TrimSuffix(strings.TrimSuffix(dirBaseName(path), ".meta"), ".md")
		if !isRoundDirName(stem) {
			// 文件名里没有时刻（新布局：<内容哈希>.md）。时间只能退到
			// 槽目录那一级——日期 + 槽号 × 槽宽。
			//
			// 不这么做，同一天的所有条目都塌到 00:00:00：log 按时间排序
			// 就变成了按路径排序（下面这段注释说的正是同一个症状）。
			// 新布局把文件名换成哈希之后，槽目录成了路径上唯一的时刻。
			if s, ok := slotOf(path); ok {
				return d.Add(time.Duration(s) * manifest.DefaultSpan)
			}
			return d
		}
		base = stem
	}
	if len(base) < 6 {
		return d
	}
	hh, err1 := time.Parse("15", base[0:2])
	_ = hh
	if err1 != nil {
		return d
	}
	hhv := int((base[0]-'0')*10 + (base[1] - '0'))
	mmv := int((base[2]-'0')*10 + (base[3] - '0'))
	ssv := int((base[4]-'0')*10 + (base[5] - '0'))
	if hhv < 0 || hhv > 23 || mmv < 0 || mmv > 59 || ssv < 0 || ssv > 59 {
		return d
	}
	return time.Date(d.Year(), d.Month(), d.Day(), hhv, mmv, ssv, 0, time.Local)
}

// roundTime 从路径上取一轮发生的时刻：日期目录 + 轮次 id 里的 HHMMSS。
//
// 不读文件：日期优先布局的全部意义就是时间 O(1) 可得。取不到返回零值，
// 调用方回落到日期那一级。

// slotOf 从路径里取出槽号（日期目录下面那一级，形如 023）。
//
// 槽宽与写入侧同一个常量（manifest.DefaultSpan），不各写一份——
// 两边不一致的话，读出来的时刻会系统性地偏移。
func slotOf(path string) (int, bool) {
	// path 可能是槽目录本身，也可能是槽里的一个文件——两种都认。
	base := dirBaseName(path)
	if !isSlotName(base) {
		dir := path
		if i := strings.LastIndex(strings.TrimSuffix(path, "/"), "/"); i > 0 {
			dir = path[:i]
		} else {
			return 0, false
		}
		base = dirBaseName(dir)
	}
	if !isSlotName(base) {
		return 0, false
	}
	n := int((base[0]-'0')*100 + (base[1]-'0')*10 + (base[2] - '0'))
	max := int(24*time.Hour/manifest.DefaultSpan) - 1
	if n < 0 || n > max {
		return 0, false
	}
	return n, true
}

// isSlotName 判断一个目录名是不是槽号（三位数字）。
func isSlotName(s string) bool {
	if len(s) != 3 {
		return false
	}
	for i := 0; i < 3; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
