package config

import (
	"strings"
	"testing"
)

// 引导生成的配置必须能被自己的解析器读回来，且通过校验。
//
// 这条测试防的是引导流程最贵的一类错：生成的文件解析不了，
// 于是「初始化完成」之后服务起不来——而用户此时已经填完表、
// 以为一切就绪。他面对的是一句 TOML 语法错误。
func TestRenderSetupIsLoadable(t *testing.T) {
	raw, err := RenderSetup(Setup{User: "earthmax", Password: "hunter2hunter", Project: "record"})
	if err != nil {
		t.Fatal(err)
	}
	f, err := ParseFile(raw)
	if err != nil {
		t.Fatalf("引导生成的配置自己解析不了: %v\n---\n%s", err, raw)
	}
	if len(f.Users) != 1 || f.Users[0].Name != "earthmax" || !f.Users[0].Root {
		t.Errorf("用户不对: %+v", f.Users)
	}
	if f.Users[0].Pwd != "record" {
		t.Errorf("pwd 必须指向第一个仓库，否则新手写记忆要写全路径: %q", f.Users[0].Pwd)
	}
	if len(f.Projects) != 1 || f.Projects[0].Name != "record" {
		t.Errorf("项目不对: %+v", f.Projects)
	}
	if f.Projects[0].Owner != "earthmax" {
		t.Errorf("属主不对: %q", f.Projects[0].Owner)
	}
	if !f.Index.Enabled || !f.Index.AsyncBuild() {
		t.Error("引导生成的配置必须开着索引")
	}
}

// 注释里那些「取消注释就能用」的示例，取消注释后必须真的能用。
//
// 用户在引导之后打开这个文件，第一件事往往是照注释配嵌入服务。
// 如果那段示例是错的（键名拼错、缺必填项），他得到的是一句启动报错。
func TestRenderSetupCommentedExamplesWork(t *testing.T) {
	raw, err := RenderSetup(Setup{User: "u", Password: "12345678", Project: "p"})
	if err != nil {
		t.Fatal(err)
	}
	// 就地取消注释——这才是用户真正做的动作。
	//
	// 早先这里是「把所有示例追加到文件末尾」，那会测出一个假失败：
	// [server] 里的 `# endpoint = "laptop"` 被搬到 [[project]] 底下，
	// 于是报 "unknown key endpoint in [[project]]"。错的是测试的动作，
	// 不是示例本身。
	var lines []string
	n := 0
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			body := strings.TrimPrefix(trimmed, "# ")
			if looksLikeExampleConfig(body) {
				lines = append(lines, body)
				n++
				continue
			}
		}
		lines = append(lines, line)
	}
	if n == 0 {
		t.Fatal("没有可取消注释的示例，这条测试失去意义")
	}
	if _, err := ParseFile([]byte(strings.Join(lines, "\n"))); err != nil {
		t.Fatalf("%d 处示例就地取消注释后无法解析: %v", n, err)
	}
}

// looksLikeExampleConfig 判断一行注释是不是「取消注释就能用的配置」。
//
// 不能只看「含 =」：注释里有大量散文，比如
//
//	# 这里默认什么都不配：没有嵌入服务时关键词检索照常工作
//
// 那一行取消注释当然会炸，但它本来就不是让你取消注释的配置。
//
// 判据收紧到「key 是合法标识符 + value 是个字面量」：
// 散文的 key 部分会含空格或汉字，一眼就能排除。
func looksLikeExampleConfig(body string) bool {
	if strings.HasPrefix(body, "[") {
		return true
	}
	eq := strings.Index(body, "=")
	if eq <= 0 {
		return false
	}
	key := strings.TrimSpace(body[:eq])
	if key == "" {
		return false
	}
	for _, r := range key {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-' {
			continue
		}
		return false
	}
	val := strings.TrimSpace(body[eq+1:])
	if val == "" {
		return false
	}
	switch {
	case val == "true" || val == "false":
		return true
	case strings.HasPrefix(val, `"`) || strings.HasPrefix(val, "["):
		return true
	}
	if val[0] >= '0' && val[0] <= '9' {
		return true
	}
	return false
}

// 名字里的 / @ : 会破坏地址语法，必须在写盘前拒绝。
func TestSetupValidate(t *testing.T) {
	bad := []Setup{
		// 口令是唯一必填项：短口令、空口令都要拒。
		{User: "u", Password: "short", Project: "p"},
		{User: "u", Password: "", Project: "p"},
		// 名字里的结构字符会破坏地址语法。
		{User: "a/b", Password: "12345678", Project: "p"},
		{User: "a@b", Password: "12345678", Project: "p"},
		{User: "a:b", Password: "12345678", Project: "p"},
		{User: "u", Password: "12345678", Project: "a b"},
		{User: "u", Password: "12345678", Project: "a/b:c"},
	}
	for i, s := range bad {
		if err := s.Validate(); err == nil {
			t.Errorf("#%d 应当被拒绝: %+v", i, s)
		}
	}

	// 空用户名/空仓库名**不是**错误：它们走默认值。
	//
	// 这是引导流程的核心取舍——表单只问口令。所以这条断言必须锁死：
	// 哪天有人把「用户名不能为空」加回来，引导页就会退化成三格。
	blank := Setup{Password: "12345678"}
	if err := blank.Validate(); err != nil {
		t.Errorf("只填口令应当合法: %v", err)
	}
	raw, err := RenderSetup(blank)
	if err != nil {
		t.Fatalf("只填口令时 RenderSetup 失败: %v", err)
	}
	f, err := ParseFile(raw)
	if err != nil {
		t.Fatalf("只填口令生成的配置解析不了: %v\n%s", err, raw)
	}
	if f.Users[0].Name != DefaultSetupUser() {
		t.Errorf("用户名应当回落到系统用户名 %q，实际 %q", DefaultSetupUser(), f.Users[0].Name)
	}
	if f.Projects[0].Name != DefaultSetupProject {
		t.Errorf("仓库名应当回落到 %q，实际 %q", DefaultSetupProject, f.Projects[0].Name)
	}
	// owner/name 形式的仓库名是合法的。
	ok := Setup{User: "u", Password: "12345678", Project: "team/record"}
	if err := ok.Validate(); err != nil {
		t.Errorf("owner/name 形式的仓库名不该被拒绝: %v", err)
	}
	if _, err := RenderSetup(ok); err != nil {
		t.Fatalf("RenderSetup 拒绝合法输入: %v", err)
	}
}

// Windows 路径不能把反斜杠带进 TOML 双引号。
func TestRenderSetupWindowsPath(t *testing.T) {
	raw, err := RenderSetup(Setup{
		User: "u", Password: "12345678", Project: "p",
		DataDir: `C:\Users\me\.zero-memcp\data`,
	})
	if err != nil {
		t.Fatal(err)
	}
	f, err := ParseFile(raw)
	if err != nil {
		t.Fatalf("Windows 路径让配置解析失败: %v", err)
	}
	if strings.Contains(f.Server.Data, `\`) {
		t.Errorf("路径里不该留反斜杠: %q", f.Server.Data)
	}
}
