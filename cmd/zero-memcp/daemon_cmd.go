package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/config"
	"github.com/open-mcp-ai/zero-memcp/internal/daemon"
)

func runDaemon(args []string) {
	if len(args) == 0 {
		daemonHelp()
		os.Exit(1)
	}

	verb := args[0]
	rest := args[1:]

	fs := flag.NewFlagSet("zero-memcp daemon", flag.ExitOnError)
	configPath := fs.String("config", "", "Path to zero-memcp.toml")
	dataDir := fs.String("data", "", "Data directory (defaults to ~/.zero-memcp/data)")
	healthURL := fs.String("health", "http://127.0.0.1:1729/health", "Health endpoint URL")
	mcpURL := fs.String("url", "http://127.0.0.1:1729/mcp", "MCP endpoint URL (stdio bridge target)")
	token := fs.String("token", "", "Bearer token for the MCP endpoint (defaults to $ZERO_MEMCP_TOKEN)")
	parseFlags(fs, rest)

	dir, err := resolveDataDir(*dataDir, *configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zero-memcp daemon: %v\n", err)
		os.Exit(1)
	}

	switch verb {
	case "status":
		st := daemon.Inspect(dir, *healthURL)
		fmt.Println(st.String())
		if !st.Alive {
			os.Exit(1)
		}

	case "stop":
		if err := daemon.Stop(dir); err != nil {
			fmt.Fprintf(os.Stderr, "zero-memcp daemon: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("实例已停止")

	case "start":
		st := daemon.Inspect(dir, *healthURL)
		if st.Alive {
			fmt.Printf("实例已在运行（pid=%d）\n", st.Pid)
			return
		}
		if err := spawnDaemon(*configPath, dir); err != nil {
			fmt.Fprintf(os.Stderr, "zero-memcp daemon start: %v\n", err)
			os.Exit(1)
		}
		// 等它就绪
		for i := 0; i < 40; i++ {
			time.Sleep(100 * time.Millisecond)
			st = daemon.Inspect(dir, *healthURL)
			if st.Alive && st.Healthy {
				fmt.Printf("实例已在后台启动（pid=%d，耗时 %dms）\n", st.Pid, st.HealthMS)
				return
			}
		}
		fmt.Fprintf(os.Stderr, "子进程已拉起但 4 秒内未能通过健康检查；查看日志排查\n")
		os.Exit(1)

	case "stdio":
		// 先确保实例在跑，再把 stdin/stdout 桥过去。
		//
		// 就绪判据是 /health，不是 pidfile。
		//
		// 实测（2026-12-10）：手动 `serve` 起的实例没有 pidfile，
		// Inspect 直接报「未运行」，stdzio 于是又拉一个——端口冲突，
		// 两边都起不来，客户端只看到 20 秒超时。而 dsh 这类宿主
		// 拉起的实例是谁起的完全看使用者，不能假定是 daemon start。
		if !healthReachable(*healthURL) {
			if err := spawnDaemon(*configPath, dir); err != nil {
				fmt.Fprintf(os.Stderr, "zero-memcp daemon stdio: %v\n", err)
				os.Exit(1)
			}
			ready := false
			for i := 0; i < 200; i++ {
				time.Sleep(100 * time.Millisecond)
				if healthReachable(*healthURL) {
					ready = true
					break
				}
			}
			if !ready {
				// 冷建可能要几分钟（实测 270 秒），但桥接不应该在这上面
				// 等下去：客户端在等首条响应。给到 20 秒，还没起来就报错。
				fmt.Fprintf(os.Stderr, "zero-memcp daemon stdio: 实例 20 秒内未就绪（首次启动建索引可能更久）\n")
				os.Exit(1)
			}
		}
		// 桥接阻塞到 stdin 关闭。它不解释任何 MCP 语义，只转发。
		if err := runStdioBridge(context.Background(), bridgeConfig{
			URL:   *mcpURL,
			Token: bridgeToken(*token),
			In:    os.Stdin,
			Out:   os.Stdout,
			Err:   os.Stderr,
		}); err != nil {
			fmt.Fprintf(os.Stderr, "zero-memcp daemon stdio: %v\n", err)
			os.Exit(1)
		}

	case "help", "-h", "--help":
		daemonHelp()

	default:
		fmt.Fprintf(os.Stderr, "未知 daemon 动作: %s\n", verb)
		daemonHelp()
		os.Exit(1)
	}
}

func daemonHelp() {
	fmt.Println(`zero-memcp daemon —— 管理后台守护进程

用法:
  zero-memcp daemon start  [-config <path>] [-data <path>]
  zero-memcp daemon stop   [-data <path>]
  zero-memcp daemon status [-data <path>] [-health <url>]
  zero-memcp daemon stdio  [-config <path>] [-data <path>] [-url <mcp-url>] [-token <t>]

说明:
  start  拉起脱离终端的后台实例，将 pid 写入 <data>/daemon.pid
  stop   向后台实例发 SIGTERM 优雅退出（Windows 上强杀），清理 pidfile
  status 检查 pid 是否存活并探测 /health
  stdio  确保实例在跑，然后把 stdin/stdout 上的 MCP JSON-RPC 桥接到
         -url（默认 http://127.0.0.1:1729/mcp），阻塞到 stdin 关闭。
         给 dsh / pi 这类按 stdio 拉子进程的宿主用：不占端口、不需要
         宿主自己管凭证（-token 或 $ZERO_MEMCP_TOKEN）。`)
}

func resolveDataDir(explicitData, configPath string) (string, error) {
	if explicitData != "" {
		return expandHome(explicitData), nil
	}
	// 只给了 -config 时，数据目录必须从配置文件里读。
	//
	// 失败必须出声：配置文件写错了就当场报错，绝不能静默回退到
	// ~/.zero-memcp/data。早先吞掉错误静默回退，导致用户指定的配置文件
	// 有语法错误时，daemon 却在 home 目录下起了个空服务，
	// 症状是「配置改了但没生效」——排查极其痛苦。
	if configPath != "" {
		f, err := config.Load(expandHome(configPath))
		if err != nil {
			return "", fmt.Errorf("load config %s: %w", configPath, err)
		}
		if f.Server.Data != "" {
			// 归一成原生形状：配置文件里通常写正斜杠（TOML 里反斜杠要转义），
			// 而 home 回退走 filepath.Join 得的是反斜杠。同一个目录两种拼法
			// 会在下游变成两个不同的字符串（日志、锁文件、daemon 对比），
			// 而它们在文件系统上是同一个地方。
			return filepath.Clean(f.Server.Data), nil
		}
	}
	home, err := os.UserHomeDir()
	if err == nil && home != "" {
		return filepath.Join(home, ".zero-memcp", "data"), nil
	}
	return "data", nil
}

func daemonArgs(configPath, dataDir string) []string {
	// The child must use the same directory as the pidfile, even when
	// the config omits server.data and the parent chose a fallback.
	args := []string{"serve", "-data", dataDir}
	if configPath != "" {
		args = append(args, "-config", expandHome(configPath))
	}
	return args
}

func spawnDaemon(configPath, dataDir string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve self executable: %w", err)
	}

	logPath := filepath.Join(dataDir, "daemon.log")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open daemon.log: %w", err)
	}

	cmd := exec.Command(exe, daemonArgs(configPath, dataDir)...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	daemon.Detach(cmd)

	if err := cmd.Start(); err != nil {
		logFile.Close()
		return fmt.Errorf("start detached child: %w", err)
	}
	logFile.Close()

	if err := daemon.WritePid(dataDir, cmd.Process.Pid); err != nil {
		// 记录失败别直接崩：进程已经起了，打个警告就行
		fmt.Fprintf(os.Stderr, "warning: cannot write pidfile: %v\n", err)
	}
	return nil
}
