package server

import (
	"strings"
	"testing"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
)

// 非 root 凭证的 whoami 必须报出自己的挂载表。
//
// 早先只有「root 且被收窄」才打印 Mount，普通用户拿到的 whoami 只有
// `User: xxx` 一行。后果不是少一行字：插件体检（doctor）要拿挂载表和
// 配置里的 scope 交叉校验，取不到就报「解析不出挂载项 / 跳过此项」——
// 一次本该指出「你把整条回落链塞进了一个 scope」的体检变成空白，
// 而检索失败是静默的，人根本不会知道。
//
// 实测（2026-11-29，hostB 上 weft 凭证）：whoami 只回 `User: weft`。
func TestWhoamiReportsMountsForNonRoot(t *testing.T) {
	srv, dataDir := setupMountServer(t)
	tok := mintRestricted(t, dataDir, auth.Claims{
		Sub: "chat", Name: "chat", Cap: "rw",
		Mount: []auth.MountPoint{{Project: "blackegg/me", At: "/", Branch: "main"}},
	})

	out, err := callMCP(t, srv, tok, "whoami")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "User:") {
		t.Fatalf("whoami 至少要有 User 行：%q", out)
	}
	if !strings.Contains(out, "Mount:") {
		t.Fatalf("非 root 凭证也必须报出自己的挂载表，实际：%q", out)
	}
	if !strings.Contains(out, "blackegg/me") {
		t.Fatalf("挂载表里应出现项目名，实际：%q", out)
	}
	// root 那两行不该出现——换个身份看自己的挂载，不该被当成 root。
	if strings.Contains(out, "Privilege: root") {
		t.Fatalf("普通凭证不该自称 root：%q", out)
	}
}
