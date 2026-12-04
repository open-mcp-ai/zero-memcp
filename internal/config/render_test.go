package config

import (
	"strings"
	"testing"
)

// 生成的起始配置必须能被自己的解析器读回来，且语义正确。
//
// 这条测试防的是一类具体的错：改模板时写了个手误（少个引号、
// 拼错键名），而它只在**新用户第一次启动**时炸——我们自己的
// 实例因为早就有配置文件，永远碰不到。
func TestRenderDefaultRoundTrips(t *testing.T) {
	raw := RenderDefault("")
	f, err := ParseFile(raw)
	if err != nil {
		t.Fatalf("生成的起始配置自己解析不了: %v\n---\n%s", err, raw)
	}
	if !f.Index.Enabled {
		t.Error("起始配置必须开着索引，否则新用户装了搜不了")
	}
	if !f.Index.AsyncBuild() {
		t.Error("起始配置必须后台建索引，否则启动会卡住")
	}
	if !f.Index.WordGraph.Enabled {
		t.Error("起始配置必须开着联想层")
	}
	if f.Index.WordGraph.MinIDF != 2.2 {
		t.Errorf("min_idf = %v, want 2.2", f.Index.WordGraph.MinIDF)
	}
	if f.Server.DefaultBranch != "main" {
		t.Errorf("default_branch = %q, want main（内置默认是历史遗留的 zero）", f.Server.DefaultBranch)
	}
	if len(f.Users) != 1 || f.Users[0].Name != defaultUserName || !f.Users[0].Root {
		t.Errorf("默认用户不对: %+v", f.Users)
	}
	if f.Users[0].Pwd != defaultProjectName {
		t.Errorf("默认用户的 pwd 必须是默认项目名，否则相对路径写不了: %q", f.Users[0].Pwd)
	}
	if len(f.Projects) != 1 || f.Projects[0].Name != defaultProjectName {
		t.Errorf("默认项目不对: %+v", f.Projects)
	}
	if f.Projects[0].Owner != defaultUserName {
		t.Errorf("默认项目的属主必须是默认用户，否则它无主: %q", f.Projects[0].Owner)
	}
}

// 注释里提到的每个「取消注释就能用」的块，取消注释后必须真的能用。
//
// 模板里有一段被注释掉的 [[semantic.provider]] 与 [[remote]]。
// 用户的第一反应是取消注释——如果那段配置是错的（键名拼错、
// 缺必填项），他得到的是一句启动报错，而不是「能用」。
func TestRenderDefaultCommentedBlocksWork(t *testing.T) {
	raw := string(RenderDefault(""))
	// 找出所有被注释掉的键值行与分节头，去掉注释前缀后重新解析。
	var uncommented []string
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# ") {
			body := strings.TrimPrefix(trimmed, "# ")
			if body == "" {
				continue
			}
			if looksLikeConfigLine(body) {
				uncommented = append(uncommented, body)
			}
		}
	}
	if len(uncommented) == 0 {
		t.Fatal("模板里没有任何可取消注释的配置，这条测试失去意义")
	}
	combined := raw + "\n" + strings.Join(uncommented, "\n")
	if _, err := ParseFile([]byte(combined)); err != nil {
		t.Fatalf("注释掉的示例取消注释后无法解析——用户照做就会炸: %v\n---\n%s",
			err, strings.Join(uncommented, "\n"))
	}
}

// Windows 路径不能把反斜杠带进 TOML 双引号。
func TestRenderDefaultWindowsPath(t *testing.T) {
	raw := string(RenderDefault(`C:\Users\me\.zero-memcp\data`))
	f, err := ParseFile([]byte(raw))
	if err != nil {
		t.Fatalf("Windows 路径让配置解析失败: %v", err)
	}
	if strings.Contains(f.Server.Data, `\`) {
		t.Errorf("路径里不该留反斜杠（TOML 会当转义符）: %q", f.Server.Data)
	}
}

// looksLikeConfigLine 判断一行注释是不是「取消注释就能用的配置」。
//
// 不能只看「含 =」：模板里有大量散文注释，比如
//
//	# root = true 表示不受权限检查约束（相当于 POSIX 的 uid 0）。
//
// 那一行取消注释当然会炸，但它本来就不是让你取消注释的配置。
//
// 判据收紧到「key 是合法标识符 + value 是个字面量」：
// 散文的 key 部分会含空格或汉字，一眼就能排除。
func looksLikeConfigLine(body string) bool {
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
	case strings.HasPrefix(val, "{"):
		return true
	}
	// 数字（含小数、带单位的时间串如 "5m" 已经在上面的引号分支里）。
	if val[0] >= '0' && val[0] <= '9' {
		return true
	}
	return false
}
