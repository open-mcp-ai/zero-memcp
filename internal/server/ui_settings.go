package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/open-mcp-ai/zero-memcp/internal/config"
)

// 设置页的写回逻辑。
//
// # 核心约束：不改动 UI 没管的字节
//
// 配置文件里有大量注释，那些是踩坑记录（「为什么 max_df 是成本上界
// 而不是质量开关」「为什么 default_branch 不能留空」）。它们是这个
// 仓库最贵的一部分，而一次「读出来、改一个值、整个写回去」就能
// 把它们全冲掉——而且用户不会立刻发现。
//
// 所以写回是**行级外科手术**：
//
//  1. 只碰 [uiManagedSections] 里列出的分节
//  2. 分节内只改 UI 真正提交了的键
//  3. 其它行——包括所有注释与空行——原样保留
//
// 兜底还有一条：如果一次写回让「非托管部分」变了，直接放弃写入。
// 那说明行级定位出了错，而宁可写不进去（报错）也不能悄悄毁掉配置。

// uiManagedSections 是 WebUI 有权改写的分节。
//
// 这个集合要尽量小。每加一个分节，就多一片「手改会被覆盖」的区域，
// 而 ACL / 用户 / 项目这类东西恰恰是手写更清楚、也更该被版本管理
// 的部分——它们不该在网页上被误点掉。
var uiManagedSections = []string{
	"server",
	"index",
	"semantic",
	"wordgraph",
}

// uiManagedScalarKeys 限定每个托管分节里 UI 能改的**标量键**。
//
// 数组表（[[semantic.provider]]）不在其列：UI 目前不支持编辑
// 多条 provider，而「部分编辑数组表」是最容易写出半截配置的操作。
var uiManagedScalarKeys = map[string][]string{
	"server":    {"data", "listen", "endpoint", "default_branch"},
	"index":     {"enabled", "async"},
	"semantic":  {}, // 只有数组表，UI 不改
	"wordgraph": {"enabled", "min_df", "max_df", "min_idf", "warm"},
}

// applySettingsEdits 把一批键值改动写回配置文件。
//
// 返回被改动的键（供审计与回显）。任何一步失败都不写盘。
func applySettingsEdits(path string, edits map[string]map[string]string) ([]string, error) {
	if path == "" {
		return nil, fmt.Errorf("this instance was started without a config file; settings cannot be saved")
	}
	orig, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	text := string(orig)

	// 先校验一遍：把改动套到一份内存副本上解析。解析不过就根本不写盘，
	// 否则用户会得到「文件写进去了但服务起不来」——那比不让他改糟得多。
	next, changed, err := patchTOML(text, edits)
	if err != nil {
		return nil, err
	}
	if len(changed) == 0 {
		return nil, nil
	}
	if _, err := config.ParseFile([]byte(next)); err != nil {
		return nil, fmt.Errorf("改动后的配置无法解析，已放弃写入: %w", err)
	}
	// 兜底：非托管区必须逐字节没变。
	if err := assertUnmanagedUnchanged(text, next); err != nil {
		return nil, err
	}

	// 原子写：先写临时文件再 rename。
	//
	// 直接 os.WriteFile 会在写入过程中留下一个半截文件——此时断电或
	// 被杀，用户就同时失去了旧配置和新配置。而配置文件是服务的启动
	// 依赖，半截文件意味着下次起不来。
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".zero-memcp-*.toml")
	if err != nil {
		return nil, fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		// 失败路径上清掉临时文件。成功路径已经 rename 走了，
		// Remove 会返回 ENOENT，无害。
		_ = os.Remove(tmpName)
	}()
	if _, err := tmp.WriteString(next); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("write temp file: %w", err)
	}
	// 配置文件是私密的：里面有 http_token、api_key。
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return nil, fmt.Errorf("chmod temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return nil, fmt.Errorf("replace config: %w", err)
	}
	return changed, nil
}

// patchTOML 在文本上做行级改写，返回新文本与被改动的键。
//
// edits 的形状是 {分节: {键: 值}}。值必须是已经格式化好的 TOML 字面量
// （字符串带引号），因为这一层不该猜类型——它只负责替换。
func patchTOML(text string, edits map[string]map[string]string) (string, []string, error) {
	lines := strings.Split(text, "\n")
	var changed []string

	for section, kv := range edits {
		if !isManagedSection(section) {
			return "", nil, fmt.Errorf("section %q is not editable from the web UI "+
				"(editable: %s)", section, strings.Join(uiManagedSections, ", "))
		}
		allowed := uiManagedScalarKeys[section]
		for key := range kv {
			if !strInSlice(allowed, key) {
				return "", nil, fmt.Errorf("[%s] %s is not editable from the web UI", section, key)
			}
		}
		start, end := findSection(lines, section)
		if start < 0 {
			// 分节不存在：追加到文件末尾。
			//
			// 追加而不是「先删旧的再插」是因为旧的可能根本不存在，
			// 而「不存在就追加」对两种情况都对。
			lines = appendSection(lines, section, kv)
			for key := range kv {
				changed = append(changed, section+"."+key)
			}
			continue
		}
		// 分节内逐键改写。
		//
		// 注意 end 是**分节结束**的行号，但改写会让行数变化，
		// 所以这里用「边扫边改」而不是「先算好范围再替换」。
		for key, val := range kv {
			idx := findKeyInRange(lines, start, end, key)
			if idx < 0 {
				// 键不存在：插到分节头部（紧跟在分节头之后）。
				lines = insertAt(lines, start+1, fmt.Sprintf("%s = %s", key, val))
				end++
				changed = append(changed, section+"."+key)
				continue
			}
			line := lines[idx]
			// 保留行尾注释：`enabled = true  # 说明` 里的 `# 说明` 不该丢。
			//
			// 连**注释前的空白**一起保留：原文件里 `#` 前对齐的
			// 那几个空格是排版的一部分，丢掉之后整段注释会顶到值后面，
			// 看上去像配置坏了。
			comment := ""
			if pos := indexComment(line); pos >= 0 {
				start := pos
				for start > 0 && (line[start-1] == ' ' || line[start-1] == '	') {
					start--
				}
				comment = line[start:]
			}
			lines[idx] = fmt.Sprintf("%s = %s%s", key, val, comment)
			changed = append(changed, section+"."+key)
		}
	}
	return strings.Join(lines, "\n"), changed, nil
}

func isManagedSection(name string) bool { return strInSlice(uiManagedSections, name) }

// strInSlice 判一个字符串是否在切片里。
//
// 不用名字 contains：测试文件那边已经有一个 contains（判子串），
// 同名会在包内冲突，而改名比给两边都加前缀便宜。
func strInSlice(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// findSection 返回分节的行范围 [start, end)，start 是分节头那一行。
// 找不到返回 (-1, -1)。
func findSection(lines []string, name string) (int, int) {
	header := "[" + name + "]"
	start := -1
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if start < 0 {
			if t == header {
				start = i
			}
			continue
		}
		// 分节在下一个分节头（`[x]` 或 `[[x]]`）处结束。
		if strings.HasPrefix(t, "[") {
			return start, i
		}
	}
	if start < 0 {
		return -1, -1
	}
	return start, len(lines)
}

// findKeyInRange 在 [start,end) 里找 `key = ...` 那一行。
//
// 只认行首无缩进的键：配置里没有缩进的键值对，而一旦允许缩进，
// 就会把数组表元素里的同名键也认成目标。
func findKeyInRange(lines []string, start, end int, key string) int {
	for i := start + 1; i < end && i < len(lines); i++ {
		t := lines[i]
		if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "[") {
			continue
		}
		if strings.HasPrefix(t, " ") || strings.HasPrefix(t, "\t") {
			continue
		}
		eq := strings.Index(t, "=")
		if eq < 0 {
			continue
		}
		if strings.TrimSpace(t[:eq]) == key {
			return i
		}
	}
	return -1
}

// indexComment 返回行内注释 `#` 的下标，没有返回 -1。
//
// 必须跳过引号里的 `#`：`endpoint = "http://x/#frag"` 里的那个不是注释。
func indexComment(line string) int {
	inStr := false
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case '"':
			// 处理 \" 转义。
			if inStr && i > 0 && line[i-1] == '\\' {
				continue
			}
			inStr = !inStr
		case '#':
			if !inStr {
				return i
			}
		}
	}
	return -1
}

func insertAt(lines []string, idx int, line string) []string {
	if idx < 0 {
		idx = 0
	}
	if idx > len(lines) {
		idx = len(lines)
	}
	out := make([]string, 0, len(lines)+1)
	out = append(out, lines[:idx]...)
	out = append(out, line)
	out = append(out, lines[idx:]...)
	return out
}

func appendSection(lines []string, section string, kv map[string]string) []string {
	// 文件末尾可能没有换行，先补齐一个空行做分隔。
	if n := len(lines); n > 0 && strings.TrimSpace(lines[n-1]) != "" {
		lines = append(lines, "")
	}
	lines = append(lines, "["+section+"]")
	// 键按字典序输出：map 遍历顺序随机，不确定序会让同一次改动
	// 在不同次运行里写出不同的文件，diff 里全是噪音。
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sortStrings(keys)
	for _, k := range keys {
		lines = append(lines, fmt.Sprintf("%s = %s", k, kv[k]))
	}
	return lines
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// assertUnmanagedUnchanged 比较两份配置的「非托管区」。
//
// 这是行级改写最后一道保险：如果定位逻辑有 bug（比如把一个手写分节
// 误当成托管分节），这里会拦住写入并报错。宁可写不进去，也不能
// 悄悄毁掉用户手写的内容。
func assertUnmanagedUnchanged(before, after string) error {
	b := unmanagedBlock(before)
	a := unmanagedBlock(after)
	if b != a {
		return fmt.Errorf("internal error: the change would have touched a section " +
			"that the web UI does not manage; refusing to write. " +
			"This is a bug — please report it with your config file")
	}
	return nil
}

// unmanagedBlock 拼出所有非托管区的行，用于比较。
func unmanagedBlock(text string) string {
	var out []string
	cur := ""
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[") {
			// 提取分节名：`[[x]]` 与 `[x]` 都归一成 x。
			name := strings.Trim(t, "[]")
			cur = name
		}
		if cur != "" && isManagedSection(cur) {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// settingsTok 串行化写回。
//
// 两个管理员同时点保存时，后一个会基于前一个的旧内容做行级定位——
// 那正是「读到旧内容、写回整个文件」造成丢失的经典场景。
// 这一层用包级令牌，因为配置文件是进程级的单一份。
//
// 用一槽 channel + 超时而不是 sync.Mutex：持有期间要读整个 toml、
// 改行、写回，全是磁盘 I/O；Mutex 的后来者会无限期挂着（全局无锁门禁禁它）。
var settingsTok = make(chan struct{}, 1)
