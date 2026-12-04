package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/open-mcp-ai/zero-memcp/internal/config"
)

// 初始化引导（第一次启动时的配置流程）。
//
// # 它解决什么
//
// 服务端硬性要求至少一个 [[user]]，而「人只需要启动，配置都在 WebUI 里」
// 意味着第一次启动时没有配置文件。这两件事的冲突不靠放宽校验解决——
// 一个没有用户的实例会静默地拒绝一切，而拒绝的理由藏在权限代码里，
// 那是最难查的一类故障。
//
// 所以服务先起在**引导模式**：数据面完全不启动，只开一个页面问三件事
// （你是谁、口令、第一个记忆仓库），填完才第一次写出配置文件，
// 然后照常启动数据面。
//
// # 为什么只问三件
//
// 引导页上的每一格都是「不填就走不下去」的负担。数据目录、监听地址、
// 索引开关、联想阈值全都有正确答案可推断，或者可以晚点再说——
// 它们在设置页里改，而它们不影响「能不能用」。

// setupState 是引导页要显示的东西。
type setupState struct {
	// Needed 为真表示实例还在引导模式。
	Needed bool `json:"needed"`
	// ConfigPath 是将会写出的配置文件路径（页面显示给人看）。
	ConfigPath string `json:"configPath"`
	// DataDir 是默认数据目录（预填到表单里）。
	DataDir string `json:"dataDir"`
	// Listen 是默认监听地址。
	Listen string `json:"listen"`
	// User 与 Project 是**将要使用**的用户名与仓库名。
	//
	// 它们不在表单里收集，但必须显示出来：这两个值会出现在每条记忆
	// 地址的前缀里（memory@main:…），用户看不到就会以为是随手编的。
	User    string `json:"user"`
	Project string `json:"project"`
	// Error 是上一次提交失败的原因。
	Error string `json:"error,omitempty"`
}

// handleSetup 是引导页的入口：GET 显示表单，POST 提交。
func (s *Server) handleSetup(w http.ResponseWriter, r *http.Request) {
	if !s.setupOnly.Load() {
		// 已经初始化过了：这个路径不该再存在。
		// 返回 404 而不是「已完成」——前者不告诉任何人这里曾经有什么。
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodPost {
		s.handleSetupSubmit(w, r)
		return
	}
	s.serveSetupPage(w, "")
}

func (s *Server) serveSetupPage(w http.ResponseWriter, errMsg string) {
	uiJSON(w, setupState{
		Needed:     true,
		ConfigPath: s.cfg.ConfigFile,
		DataDir:    s.dataDir,
		Listen:     s.cfg.Listen,
		User:       config.DefaultSetupUser(),
		Project:    config.DefaultSetupProject,
		Error:      errMsg,
	})
}

// handleSetupSubmit 落盘配置并启动数据面。
func (s *Server) handleSetupSubmit(w http.ResponseWriter, r *http.Request) {
	// 引导页是唯一不需要会话的管理面入口——因为此刻还没有用户。
	//
	// 但它不能是「谁都能点」：同源校验照做（挡跨站表单提交），
	// 并且只在 setupOnly 期间存在（引导完成后 404）。
	if err := s.checkUISameOrigin(r); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	var req struct {
		Password string `json:"password"`
		User     string `json:"user"`
		Project  string `json:"project"`
		DataDir  string `json:"dataDir"`
		Listen   string `json:"listen"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	setup := config.Setup{
		User:     strings.TrimSpace(req.User),
		Password: req.Password,
		Project:  strings.TrimSpace(req.Project),
		DataDir:  strings.TrimSpace(req.DataDir),
		Listen:   strings.TrimSpace(req.Listen),
	}
	// 表单只问口令；用户名与仓库名走默认值（系统用户名 / memory）。
	// 页面会在提交前显示这两个值，让人知道自己在用哪个名字。
	if err := setup.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// 数据目录没填就用运行中的那个：它已经是「这台机器上该放哪」的答案，
	// 再让用户想一遍只是多一次出错机会。
	if setup.DataDir == "" {
		setup.DataDir = s.dataDir
	}
	if setup.Listen == "" {
		setup.Listen = s.cfg.Listen
	}

	raw, err := config.RenderSetup(setup)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// 解析一遍再写：生成器有 bug 时宁可在这里报错，
	// 也不要写出一个「引导成功但服务起不来」的文件。
	if _, err := config.ParseFile(raw); err != nil {
		s.logf("setup: generated config does not parse: %v", err)
		http.Error(w, "内部错误：生成的配置无法解析，已放弃写入", http.StatusInternalServerError)
		return
	}

	cfgPath := s.cfg.ConfigFile
	if cfgPath == "" {
		cfgPath = filepath.Join(setup.DataDir, "zero-memcp.toml")
	}
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		http.Error(w, "创建配置目录失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// 原子写：引导只发生一次，而「写到一半断电」会让实例永远起不来
	// （没有配置文件 → 又进引导模式，但半截文件还在）。
	if err := writeFileAtomic(cfgPath, string(raw)); err != nil {
		http.Error(w, "写入配置失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.logf("setup: wrote %s (user=%s project=%s)", cfgPath, setup.User, setup.Project)

	// 用刚写出的配置重新装载：这是实例第一次拿到真正的身份表。
	f, err := config.Load(cfgPath)
	if err != nil {
		http.Error(w, "配置已写入但加载失败: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.cfgFilePtr.Store(f)
	s.cfgLookup.Store(f.Build())
	s.cfg.ConfigFile = cfgPath

	// 口令：用户填的这个就是 WebUI 口令。
	//
	// 引导流程取代了「随机初始口令打印在日志里」——那个机制存在的
	// 唯一理由是「第一次没有别的办法设置口令」，而现在有了。
	if err := s.passwords.Set(setup.Password); err != nil {
		http.Error(w, "配置已写入但口令设置失败: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// 离开引导模式，启动数据面。
	s.setupOnly.Store(false)
	s.indexEnabled = f.Index.Enabled
	s.startDataPlane()

	uiJSON(w, map[string]any{"ok": true, "redirect": "/"})
}
