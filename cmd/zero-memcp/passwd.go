package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/term"

	"github.com/open-mcp-ai/zero-memcp/internal/auth"
	"github.com/open-mcp-ai/zero-memcp/internal/config"
)

// runPasswd 重设 WebUI 管理口令。
//
// # 为什么需要这个子命令
//
// 口令摘要落在 <data>/system/ui.passwd，WebUI 的改密接口要求先验证旧口令。
// 忘了旧口令就没有任何入口——只能删掉那个文件再重启，而「删一个文件」
// 这件事本身要求你能登上那台机器的 shell。容器里、npm wrapper 后面、
// 手机上都做不到。于是配置写得再对，人也被自己的记忆库挡在门外。
//
// 这个子命令不启动服务、不碰索引、不需要旧口令，只做一件事：
// 把 ui.passwd 换成你当场输入的那一个。
//
// # 为什么不加 -password 参数
//
// 命令行参数会进 shell 历史、进 ps 输出、进日志。口令只能从 tty 读，
// 或从 stdin 读（管道），两者都不是「别人能看见」的位置。
func runPasswd(args []string) int {
	fs := flag.NewFlagSet("passwd", flag.ExitOnError)
	var (
		configFile = fs.String("config", "", "Config file (used to locate the data directory)")
		dataDir    = fs.String("data", "", "Data directory (overrides the one in the config)")
	)
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, `zero-memcp passwd - reset the WebUI admin password

Usage:
  zero-memcp passwd -config FILE
  zero-memcp passwd -data DIR

The new password is read from the terminal (or from stdin when piped), never
from an argument: an argument would land in shell history and in "ps" output.
`)
	}
	parseFlags(fs, args)

	dir, err := passwdDataDir(*configFile, *dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zero-memcp: %v\n", err)
		return 1
	}

	pw, err := readNewPassword()
	if err != nil {
		fmt.Fprintf(os.Stderr, "zero-memcp: %v\n", err)
		return 1
	}

	if err := auth.NewPasswordStore(filepath.Join(dir, "system")).Set(pw); err != nil {
		fmt.Fprintf(os.Stderr, "zero-memcp: %v\n", err)
		return 1
	}
	fmt.Printf("WebUI password updated (%s)\n", filepath.Join(dir, "system", "ui.passwd"))
	return 0
}

// passwdDataDir 决定往哪个数据根里写口令。
//
// 显式 -data 优先，其次配置文件里的 [server] data。
// 两者都没有就报错，不去猜 ~/.zero-memcp：猜错的后果是「改成功了，
// 但改的是另一个库的口令」，而那看起来和成功一模一样。
func passwdDataDir(configFile, dataDir string) (string, error) {
	if d := strings.TrimSpace(dataDir); d != "" {
		return d, nil
	}
	p := strings.TrimSpace(configFile)
	if p == "" {
		return "", fmt.Errorf("specify -config FILE or -data DIR")
	}
	f, err := config.Load(p)
	if err != nil {
		return "", err
	}
	if f.Server.Data == "" {
		return "", fmt.Errorf("%s: [server] data is empty", p)
	}
	return f.Server.Data, nil
}

// readNewPassword 从 tty 或管道读两次口令并核对。
//
// 从 tty 读时关掉回显；从管道读时不能关（那不是终端），
// 于是只能读一次——要求两次会让 echo 管道没法用。
func readNewPassword() (string, error) {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Fprint(os.Stderr, "New password: ")
		first, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		fmt.Fprint(os.Stderr, "Repeat: ")
		second, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		if string(first) != string(second) {
			return "", fmt.Errorf("passwords do not match")
		}
		return checkNewPassword(string(first))
	}

	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return "", fmt.Errorf("read password from stdin: %w", err)
	}
	return checkNewPassword(strings.TrimRight(line, "\r\n"))
}

// checkNewPassword 校验长度下限。与 WebUI 改密接口保持同一个门槛：
// 两处不一致时，绕过 WebUI 的那条路会成为弱点。
func checkNewPassword(pw string) (string, error) {
	if len(pw) < 8 {
		return "", fmt.Errorf("new password must be at least 8 characters")
	}
	return pw, nil
}
