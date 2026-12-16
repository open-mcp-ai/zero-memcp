// zero-memcp 是记忆服务。
//
// 记忆只从 MCP 进去。CLI 不是数据入口：
// 一旦终端也能读写记忆，那条路径就不经任何凭证，Caller 变成写死的 root，
// 审计里的 source 也不再是真实身份。权限管理由 WebUI 承载；CLI 只负责起服务、
// 打印版本与帮助。
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/open-mcp-ai/zero-memcp/internal/embed"
	"github.com/open-mcp-ai/zero-memcp/internal/server"
)

// version 由构建时注入：-ldflags "-X main.version=...".
//
// 默认空字符串，不写 "dev"：源码构建时它和 server.Version 都应该
// 回落到同一处判断（构建注入 > git revision > 说不清），
// 而不是一个说 "dev"、另一个说 "0.1.0-dev"，两个都在假装。
var version = ""

// All three commands accept flags only. flag.Parse stops at the first operand.
func parseFlags(fs *flag.FlagSet, args []string) {
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(os.Stderr, "%s: unexpected positional argument(s)\n", fs.Name())
		os.Exit(2)
	}
}

func main() {
	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "version", "-V", "--version":
			// 两个版本变量分开报，因为它们是两个独立的 -X 注入点：
			// main.version 是本命令打印的，server.Version 是 /health 报的。
			// 只注入前者的后果实测过——`version` 显示 v0.2.1，/health 却报
			// 0.1.0-dev，构建脚本漏了第二个 -X 而没人发现。放在同一行输出，
			// CI 的版本自检就能一次覆盖两者。
			//
			// 两个都可能为空（源码构建且取不到 VCS 信息）：那就说「unknown」，
			// 不要打一个像版本号的占位符。对这一条的要求是
			// 「要么不写，要么写对」。
			show := func(v string) string {
				if v == "" {
					return "unknown"
				}
				return v
			}
			// 本命令的版本没注入时，回落到同一处判断（git revision），
			// 而不是自己打个 "dev"。
			self := version
			if self == "" {
				self = server.EffectiveVersion()
			}
			fmt.Printf("zero-memcp %s\nserver %s\n%s\n",
				show(self), show(server.EffectiveVersion()), embed.CapabilityLine())
			return
		case "help", "-h", "--help":
			usage(os.Stdout)
			return
		case "serve":
			args = args[1:]
		case "daemon":
			runDaemon(args[1:])
			return
		case "passwd":
			os.Exit(runPasswd(args[1:]))
		}
	}
	os.Exit(runServe(args))
}

func usage(w *os.File) {
	fmt.Fprint(w, `zero-memcp - a Git-backed memory store for agents (MCP server)

Memory only enters through MCP. The CLI neither reads nor writes memory,
and it no longer manages credentials or permissions - that lives in the WebUI.

Start the server:
  zero-memcp serve -data DIR [-config FILE] [-listen ADDR] [-endpoint NAME]
                     [-branch NAME] [-weights FILE]
  zero-memcp -data DIR ...   (legacy form, identical to serve)

Run it in the background:
  zero-memcp daemon start  [-config FILE]   detach and write <data>/daemon.pid
  zero-memcp daemon status                  pid alive? /health reachable?
  zero-memcp daemon stop                    SIGTERM the detached instance

Forgot the WebUI password:
  zero-memcp passwd -config FILE            reset it (reads from the terminal)
  zero-memcp passwd -data DIR               same, when you have no config file

  On first start it generates the signing key (system/jwt.key) and an initial
  WebUI password. The password is printed once to stderr and must be changed
  after the first login. Set ZERO_MEMCP_UI_PASS before startup to choose your
  own initial password instead of a generated one.

Help and version:
  zero-memcp help
  zero-memcp version

Permission model:
  An MCP credential carries a capability ceiling (cap) and a mount table
  (mount); the config layer narrows it further. A credential can only ever
  shrink access, never widen it.
  Being root is decided solely by [[user]] root = true in the config - not by
  a name, a capability bit, or a wildcard.
  A credential whose write access must be activated on demand can require WebUI
  grants at mint time; grants are scoped by JTI, project, branch and expiry.

WebUI:
  The admin surface (/, /ui/*) always exists - it is the only way to change the
  initial password, mint credentials, or grant gated capability bits, and in a
  container or behind a wrapper nobody can run a command. Which port carries it
  is configurable: with [[listen]] blocks, set webui = true on one of them to
  isolate the surface (other ports then serve no admin route at all, and reply
  404); with none set it lands on the first port. The startup log prints the URL.
  The WebUI authenticates with its own password-backed session; MCP uses Bearer
  credentials. The two never accept each other's credentials.
`)
}
