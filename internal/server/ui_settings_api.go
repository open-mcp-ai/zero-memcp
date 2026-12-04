package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/open-mcp-ai/zero-memcp/internal/config"
)

// 设置页的 HTTP 接口。
//
// # 设计取向：能改的少，但每一项都改得对
//
// 网页上只暴露「第一次用的人真的会想调」的那几项。多暴露一项就多
// 一片「手改会被覆盖」的区域，而 ACL / 用户 / 项目这些恰恰是手写
// 更清楚、也更该进版本管理的部分——它们不该在网页上被误点掉。
//
// 其余配置一律**只读展示**，并在页面上说清「这些要改配置文件」。
// 让用户知道边界在哪，比给他一个改一半的界面好。

// uiSettingsView 是 GET /ui/api/settings 的响应。
type uiSettingsView struct {
	// ConfigPath 是正在生效的配置文件路径。空表示这个实例是用
	// 命令行参数起的，没有文件可写。
	ConfigPath string `json:"configPath"`
	// Editable 是可以在网页上改的值。
	Editable uiEditableSettings `json:"editable"`
	// ReadOnly 是只展示、不可改的值（含来源说明）。
	ReadOnly []uiReadOnlyItem `json:"readOnly"`
	// Status 是当前运行状态（人话）。
	Status uiSettingsStatus `json:"status"`
}

// uiEditableSettings 是网页能改的全部内容。
type uiEditableSettings struct {
	DataDir       string `json:"dataDir"`
	Listen        string `json:"listen"`
	Endpoint      string `json:"endpoint"`
	DefaultBranch string `json:"defaultBranch"`

	IndexEnabled bool `json:"indexEnabled"`
	IndexAsync   bool `json:"indexAsync"`

	WordGraphEnabled bool    `json:"wordGraphEnabled"`
	WordGraphMinIDF  float64 `json:"wordGraphMinIDF"`
	WordGraphMinDF   int     `json:"wordGraphMinDF"`
	WordGraphMaxDF   int     `json:"wordGraphMaxDF"`
	WordGraphWarm    bool    `json:"wordGraphWarm"`

	// SemanticProviders 只读展示（形状与配置一致），因为「编辑多条
	// 数组表」是最容易写出半截配置的操作，这一轮不做。
	SemanticProviders []uiProviderView `json:"semanticProviders"`
	// Discovered 是自动探测到的嵌入服务（没有则为空）。
	Discovered string `json:"discovered"`
}

// uiProviderView 是嵌入后端的一行展示。
type uiProviderView struct {
	Label    string `json:"label"`
	Kind     string `json:"kind"`
	Endpoint string `json:"endpoint"`
	Model    string `json:"model"`
	Dim      int    `json:"dim"`
	Source   string `json:"source"` // config | env | discovered
}

// uiReadOnlyItem 是一条「看得见但改不了」的配置。
type uiReadOnlyItem struct {
	Section string `json:"section"`
	Key     string `json:"key"`
	Value   string `json:"value"`
	Why     string `json:"why"`
}

// uiSettingsStatus 是状态区（人话）。
type uiSettingsStatus struct {
	Index      uiStatusLine `json:"index"`
	Semantic   uiStatusLine `json:"semantic"`
	WordGraph  uiStatusLine `json:"wordGraph"`
	Docs       int          `json:"docs"`
	Terms      int          `json:"terms"`
	Vectors    int          `json:"vectors"`
	GraphWords int          `json:"graphWords"`
}

// uiStatusLine 是「就绪 / 未启用 / 出错了」+ 一句人话。
type uiStatusLine struct {
	State  string `json:"state"`  // ready | off | degraded | building
	Detail string `json:"detail"` // 人话说明
}

// uiSettings 返回当前配置与状态。
func (s *Server) uiSettings(w http.ResponseWriter, r *http.Request) {
	view := uiSettingsView{ConfigPath: s.cfg.ConfigFile}
	f := s.cfgFilePtr.Load()

	// 可编辑值：优先取配置文件里的（那是磁盘上的真相），
	// 没有配置就退回运行时的值。
	if f != nil {
		view.Editable.DataDir = f.Server.Data
		view.Editable.Listen = f.Server.Listen
		view.Editable.Endpoint = f.Server.Endpoint
		view.Editable.DefaultBranch = f.Server.DefaultBranch
		view.Editable.IndexEnabled = f.Index.Enabled
		view.Editable.IndexAsync = f.Index.AsyncBuild()
		wg := f.Index.WordGraph
		view.Editable.WordGraphEnabled = wg.Enabled
		view.Editable.WordGraphMinIDF = wg.MinIDF
		view.Editable.WordGraphMinDF = wg.MinDF
		view.Editable.WordGraphMaxDF = wg.MaxDF
		view.Editable.WordGraphWarm = wg.Warm
		for _, p := range f.Semantic.Providers {
			view.Editable.SemanticProviders = append(view.Editable.SemanticProviders, uiProviderView{
				Label: p.Label, Kind: p.Kind, Endpoint: p.Endpoint,
				Model: p.Model, Dim: p.Dim, Source: "config",
			})
		}
	}
	if view.Editable.DataDir == "" {
		view.Editable.DataDir = s.cfg.DataDir
	}
	if view.Editable.Listen == "" {
		view.Editable.Listen = s.cfg.Listen
	}
	if view.Editable.DefaultBranch == "" {
		view.Editable.DefaultBranch = s.defaultBranch
	}
	if d := s.discoveredEmb.Load(); d != nil {
		view.Editable.Discovered = d.String()
		view.Editable.SemanticProviders = append(view.Editable.SemanticProviders, uiProviderView{
			Label: d.Label, Kind: "http", Endpoint: d.Endpoint,
			Model: d.Model, Dim: d.Dim, Source: "discovered",
		})
	}

	// 只读项：让用户看到「还有什么在控制行为」，并知道去哪改。
	view.ReadOnly = s.readOnlySettings(f)

	// 状态
	ix := s.idxNow()
	if ix != nil {
		view.Status.Docs = ix.Docs()
		view.Status.Terms = ix.Terms()
	}
	view.Status.Index = s.indexStatusLine()
	view.Status.Semantic = s.semanticStatusLine()
	view.Status.WordGraph = s.wordGraphStatusLine()
	if vix := s.vectorIndexNow(); vix != nil {
		view.Status.Vectors = vix.Len()
	}
	if g := s.wordGraphNow(); g != nil {
		view.Status.GraphWords = g.WarmedWords()
	}
	uiJSON(w, view)
}

func (s *Server) indexStatusLine() uiStatusLine {
	if !s.indexEnabled {
		return uiStatusLine{State: "off", Detail: "已关闭（[index] enabled = false）。写入与读取照常，但 recall 与语义搜索不可用。"}
	}
	if p := s.indexProgressNow(); p.Building() {
		return uiStatusLine{State: "building", Detail: "正在建索引：" + p.Line()}
	}
	return uiStatusLine{State: "ready", Detail: fmt.Sprintf("就绪，%d 个块已索引", s.idxNow().Docs())}
}

func (s *Server) semanticStatusLine() uiStatusLine {
	if errStr := s.semantic.getErr(); errStr != "" {
		return uiStatusLine{State: "degraded", Detail: "不可用：" + errStr + "。关键词搜索不受影响。"}
	}
	emb := s.semantic.getEmb()
	if emb == nil {
		return uiStatusLine{State: "off", Detail: "未配置嵌入服务。关键词搜索可用，语义搜索与联想词不可用。"}
	}
	vix := s.vectorIndexNow()
	n := 0
	if vix != nil {
		n = vix.Len()
	}
	return uiStatusLine{State: "ready", Detail: fmt.Sprintf("就绪：%s，%d 维，%d 条向量", emb.Name(), emb.Dim(), n)}
}

func (s *Server) wordGraphStatusLine() uiStatusLine {
	g := s.wordGraphNow()
	if g == nil {
		return uiStatusLine{State: "off", Detail: "未启用（[wordgraph] enabled = false）。recall 结果与不开时完全一样，只是少一行关联词。"}
	}
	if n := g.WarmedWords(); n > 0 {
		return uiStatusLine{State: "ready", Detail: fmt.Sprintf("就绪，%d 个词有关联词", n)}
	}
	if g.Warming() {
		return uiStatusLine{State: "building", Detail: "正在建词关联表（后台跑，不影响查询）"}
	}
	// 空库不是故障：还没写过记忆时，预热表当然是空的。
	// 报成 degraded 会让每个新用户看到一块黄色。
	if g.Docs() == 0 {
		return uiStatusLine{State: "ready", Detail: "就绪（库里还没有内容，写过记忆后自动有联想词）"}
	}
	return uiStatusLine{State: "degraded", Detail: "已启用但关联表还没建好；首次查询会慢一些。"}
}

// readOnlySettings 列出「看得见、但要改配置文件」的项。
//
// 给每一项都写一句「为什么不能在这里改」——否则用户会以为是 bug。
func (s *Server) readOnlySettings(f *config.File) []uiReadOnlyItem {
	var out []uiReadOnlyItem
	add := func(section, key, value, why string) {
		out = append(out, uiReadOnlyItem{Section: section, Key: key, Value: value, Why: why})
	}
	if f == nil {
		return out
	}
	if n := len(f.Users); n > 0 {
		names := make([]string, 0, n)
		for _, u := range f.Users {
			tag := u.Name
			if u.Root {
				tag += "(root)"
			}
			names = append(names, tag)
		}
		sort.Strings(names)
		add("user", "name", strings.Join(names, ", "),
			"用户是身份根：网页上改它等于改「谁是谁」，出错时整个权限体系会一起错。手改配置更可审。")
	}
	if n := len(f.Projects); n > 0 {
		names := make([]string, 0, n)
		for _, p := range f.Projects {
			names = append(names, p.Name)
		}
		sort.Strings(names)
		add("project", "name", strings.Join(names, ", "),
			"项目决定记忆的地址前缀（project@branch:path），改它等于改所有历史地址的归属。")
	}
	if n := len(f.Access); n > 0 {
		add("access", "rules", fmt.Sprintf("%d 条", n),
			"访问规则是权限判定的核心，写错一条就是一次越权或一次「明明配了却读不到」。")
	}
	if n := len(f.Remotes); n > 0 {
		names := make([]string, 0, n)
		for _, r := range f.Remotes {
			names = append(names, r.Project+" → "+r.Name)
		}
		add("remote", "list", strings.Join(names, "; "),
			"远端同步含凭证与拓扑，配错会让数据流到不该去的地方。")
	}
	// 不展示 [commit] / [gc] 的生效值：ParseFile 里 `interval = "0s"`
	// 会被当成「没写」而保留默认 30s，于是界面显示的 30s 与文件里
	// 写的 0s 不一致——那种不一致比不显示更让人困惑。
	if f.Sync.Interval > 0 {
		add("sync", "interval", f.Sync.Interval.String(),
			"同步周期属于调优；改它不会影响正确性。")
	}
	return out
}

// uiSettingsSave 保存设置。
func (s *Server) uiSettingsSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		DataDir       *string  `json:"dataDir"`
		Listen        *string  `json:"listen"`
		Endpoint      *string  `json:"endpoint"`
		DefaultBranch *string  `json:"defaultBranch"`
		IndexEnabled  *bool    `json:"indexEnabled"`
		IndexAsync    *bool    `json:"indexAsync"`
		WGEnabled     *bool    `json:"wordGraphEnabled"`
		WGMinIDF      *float64 `json:"wordGraphMinIDF"`
		WGMinDF       *int     `json:"wordGraphMinDF"`
		WGMaxDF       *int     `json:"wordGraphMaxDF"`
		WGWarm        *bool    `json:"wordGraphWarm"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}

	// 只提交用户真的动过的项：nil 表示「没改」，不能当成零值写回去。
	// 这条是必须的——前端只发变化字段，把没发的当 false 会把
	// wordGraphEnabled 悄悄关掉。
	edits := map[string]map[string]string{}
	put := func(section, key, val string) {
		if edits[section] == nil {
			edits[section] = map[string]string{}
		}
		edits[section][key] = val
	}
	if req.DataDir != nil {
		put("server", "data", tomlQuote(*req.DataDir))
	}
	if req.Listen != nil {
		put("server", "listen", tomlQuote(*req.Listen))
	}
	if req.Endpoint != nil {
		put("server", "endpoint", tomlQuote(*req.Endpoint))
	}
	if req.DefaultBranch != nil {
		put("server", "default_branch", tomlQuote(*req.DefaultBranch))
	}
	if req.IndexEnabled != nil {
		put("index", "enabled", tomlBool(*req.IndexEnabled))
	}
	if req.IndexAsync != nil {
		put("index", "async", tomlBool(*req.IndexAsync))
	}
	if req.WGEnabled != nil {
		put("wordgraph", "enabled", tomlBool(*req.WGEnabled))
	}
	if req.WGMinIDF != nil {
		put("wordgraph", "min_idf", trimFloat(*req.WGMinIDF))
	}
	if req.WGMinDF != nil {
		put("wordgraph", "min_df", fmt.Sprintf("%d", *req.WGMinDF))
	}
	if req.WGMaxDF != nil {
		put("wordgraph", "max_df", fmt.Sprintf("%d", *req.WGMaxDF))
	}
	if req.WGWarm != nil {
		put("wordgraph", "warm", tomlBool(*req.WGWarm))
	}
	if len(edits) == 0 {
		uiJSON(w, map[string]any{"ok": true, "changed": []string{}})
		return
	}

	// 串行化：两个管理员同时保存时，后一个会基于前一个的旧内容
	// 做行级定位。
	settingsMu.Lock()
	changed, err := applySettingsEdits(s.cfg.ConfigFile, edits)
	settingsMu.Unlock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.logf("ui: settings saved (%s) — restart required for changes to take effect", strings.Join(changed, ", "))
	uiJSON(w, map[string]any{
		"ok":      true,
		"changed": changed,
		// 明确告诉前端要重启：改的是磁盘上的配置，运行中的实例
		// 不会自己去读它（部分项可以热加载，但「部分生效」比
		// 「都要重启」更难解释）。
		"restartRequired": len(changed) > 0,
	})
}

func tomlQuote(s string) string {
	// 反斜杠必须转成正斜杠：TOML 双引号里 \U 是 Unicode 转义，
	// Windows 路径直接写进去会解析失败。
	s = strings.ReplaceAll(s, `\`, "/")
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + s + `"`
}

func tomlBool(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// trimFloat 输出不带多余零的小数：2.2000 → 2.2，3 → 3。
func trimFloat(f float64) string {
	s := fmt.Sprintf("%.4f", f)
	s = strings.TrimRight(s, "0")
	s = strings.TrimSuffix(s, ".")
	if s == "" {
		return "0"
	}
	return s
}

// uiSettingsReload 重新从磁盘读配置（不重启进程）。
//
// 它的用处是「改完想立刻看到效果」的那部分项——状态区会刷新。
// 但**不会**把新配置应用到一个正在运行的实例上：改监听地址、改数据
// 目录这类事在运行中切换等于把服务撕成两半。
func (s *Server) uiSettingsReload(w http.ResponseWriter, r *http.Request) {
	if s.cfg.ConfigFile == "" {
		http.Error(w, "no config file", http.StatusBadRequest)
		return
	}
	f, err := config.Load(s.cfg.ConfigFile)
	if err != nil {
		http.Error(w, "reload failed: "+err.Error(), http.StatusBadRequest)
		return
	}
	// 只更新「展示用」的那份，不动运行中的行为。
	s.cfgFilePtr.Store(f)
	s.cfgLookup.Store(f.Build())
	uiJSON(w, map[string]any{"ok": true})
}
