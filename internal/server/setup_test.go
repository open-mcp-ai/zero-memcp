package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/config"
)

// 引导模式的完整契约。
//
// 这是「人只需要启动，配置都在 WebUI 里」的核心路径：服务在没有配置
// 文件的情况下起来，只开一个初始化页面，填完三格才第一次写出配置并
// 启动数据面。这条链上任何一环断掉，新用户看到的就是一个打不开的
// 登录框，或者一个永远建不了索引的实例。
func TestSetupFlow(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "zero-memcp.toml")

	s, err := New(Config{
		DataDir:     dir,
		ConfigFile:  cfgPath,
		Listen:      "127.0.0.1:0",
		EnforceAuth: true,
		SetupOnly:   true,
		SetupBranch: "main",
	})
	if err != nil {
		t.Fatalf("引导模式必须能起来（此时还没有用户）: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	if !s.setupOnly.Load() {
		t.Fatal("应当处于引导模式")
	}
	// 数据面不该启动：没有项目、没有索引构建。
	if s.idxNow().Docs() != 0 {
		t.Error("引导模式下不该建索引")
	}

	// 1) GET 报出「需要引导」以及将来会写到哪里
	rec := httptest.NewRecorder()
	s.handleSetup(rec, httptest.NewRequest(http.MethodGet, "/ui/setup", nil))
	if rec.Code != 200 {
		t.Fatalf("GET /ui/setup = %d", rec.Code)
	}
	var st setupState
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Needed {
		t.Error("needed 应为 true")
	}
	if st.ConfigPath != cfgPath {
		t.Errorf("configPath = %q, want %q", st.ConfigPath, cfgPath)
	}

	// 2) 缺字段要拒绝，并且不能写出文件
	for _, body := range []string{
		// 口令是唯一必填项
		`{"password":"short"}`,
		`{"password":""}`,
		// 名字里的结构字符会破坏地址语法
		`{"password":"12345678","user":"a/b"}`,
		`{"password":"12345678","project":"a b"}`,
	} {
		rec = httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/ui/setup", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://"+req.Host)
		s.handleSetup(rec, req)
		if rec.Code == 200 {
			t.Errorf("非法输入 %s 应当被拒绝", body)
		}
	}
	if _, err := os.Stat(cfgPath); err == nil {
		t.Fatal("被拒绝的提交不该写出配置文件")
	}

	// 3) 合法提交：写配置、退出引导模式、启动数据面
	rec = httptest.NewRecorder()
	// 只提交口令——这正是引导页实际会发的东西。
	req := httptest.NewRequest(http.MethodPost, "/ui/setup",
		strings.NewReader(`{"password":"12345678"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://"+req.Host)
	s.handleSetup(rec, req)
	if rec.Code != 200 {
		t.Fatalf("提交失败: %d %s", rec.Code, rec.Body.String())
	}
	if s.setupOnly.Load() {
		t.Error("提交之后应当离开引导模式")
	}

	// 4) 写出的配置必须能被读回来，并且分支名与运行时一致
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("配置文件没写出来: %v", err)
	}
	f, err := config.ParseFile(raw)
	if err != nil {
		t.Fatalf("写出的配置自己解析不了: %v\n%s", err, raw)
	}
	// 只填口令时用户名与仓库名走默认值。
	if len(f.Users) != 1 || f.Users[0].Name != config.DefaultSetupUser() || !f.Users[0].Root {
		t.Errorf("用户应当回落到系统用户名: %+v", f.Users)
	}
	if len(f.Projects) != 1 || f.Projects[0].Name != config.DefaultSetupProject {
		t.Errorf("仓库名应当回落到 %q: %+v", config.DefaultSetupProject, f.Projects)
	}
	// 这条是实测踩到的：占位配置的分支名若与写出的配置不一致，
	// 引导后第一条记忆会落到另一条分支上（record@zero 而不是 record@main），
	// 而地址里显示的 branch 是服务端算的，所以连提示都没有。
	if got := s.defaultBranch; got != f.Server.DefaultBranch {
		t.Errorf("运行时默认分支 %q 与配置里的 %q 不一致——第一条记忆会写错分支",
			got, f.Server.DefaultBranch)
	}

	// 5) 引导完成后这个入口必须消失
	rec = httptest.NewRecorder()
	s.handleSetup(rec, httptest.NewRequest(http.MethodGet, "/ui/setup", nil))
	if rec.Code != 404 {
		t.Errorf("引导完成后再访问 /ui/setup 应 404，实际 %d", rec.Code)
	}

	// 6) 口令就是用户填的那个
	if !s.passwords.Verify("12345678") {
		t.Error("引导填的口令没生效")
	}
	if s.passwords.MustChange() {
		t.Error("引导设的口令不该被标成「必须修改」——它是用户自己选的")
	}
}

// 引导模式下数据面不启动，但服务必须能正常接受请求。
//
// 这条防的是「跳过数据面」时漏掉某个必需初始化（比如语义队列、
// liveIndexer 的 channel），于是引导页面本身一访问就 panic。
func TestSetupModeServesRequests(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Config{
		DataDir:     dir,
		ConfigFile:  filepath.Join(dir, "zero-memcp.toml"),
		Listen:      "127.0.0.1:0",
		EnforceAuth: true,
		SetupOnly:   true,
		SetupBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	// 引导页两次（第二次是 POST 被拒之后重新渲染）
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		s.handleSetup(rec, httptest.NewRequest(http.MethodGet, "/ui/setup", nil))
		if rec.Code != 200 {
			t.Fatalf("#%d GET /ui/setup = %d", i, rec.Code)
		}
	}
	// 同源校验必须仍然生效：引导页是唯一不需要会话的入口，
	// 但它不该是「谁都能点」的。
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/ui/setup",
		strings.NewReader(`{"password":"12345678"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://evil.example")
	s.handleSetup(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("跨站提交应被拒绝，实际 %d", rec.Code)
	}
}

// 引导完成后数据面确实起来了：索引开关、项目表都从新配置来。
func TestSetupStartsDataPlane(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "zero-memcp.toml")
	s, err := New(Config{
		DataDir:     dir,
		ConfigFile:  cfgPath,
		Listen:      "127.0.0.1:0",
		EnforceAuth: true,
		SetupOnly:   true,
		SetupBranch: "main",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/ui/setup",
		strings.NewReader(`{"password":"12345678"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://"+req.Host)
	s.handleSetup(rec, req)
	if rec.Code != 200 {
		t.Fatalf("提交失败: %d %s", rec.Code, rec.Body.String())
	}

	if !s.indexEnabled {
		t.Error("引导完成后索引应当是开的")
	}
	// 项目表来自新配置。
	f := s.cfgFilePtr.Load()
	if f == nil || len(f.Projects) != 1 {
		t.Fatalf("配置没被装载: %+v", f)
	}
	// 幂等：再点一次「完成」不该再起一套后台协程。
	before := s.dataStarted.Load()
	s.startDataPlane()
	if !before || !s.dataStarted.Load() {
		t.Error("startDataPlane 应当是幂等的")
	}
}
