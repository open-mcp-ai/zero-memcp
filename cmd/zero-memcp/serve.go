package main

import (
	"flag"
	"fmt"
	"github.com/open-mcp-ai/zero-memcp/internal/index"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"

	"github.com/open-mcp-ai/zero-memcp/internal/config"
	"github.com/open-mcp-ai/zero-memcp/internal/server"
	"github.com/open-mcp-ai/zero-memcp/internal/weights"
)

// tuneGC 按环境变量收紧 GC，让常驻内存贴近活数据而不是它的两倍。
//
// # 为什么必须显式设
//
// Go 默认 GOGC=100，意思是「堆涨到活数据的两倍才回收」。实测
// （2026-12-08）活数据 5233 MB（pprof inuse_space 总计），而进程
// WorkingSet 是 8480 MB —— 差的 3.2 GB 全是没被回收的垃圾，不是
// 数据本身。一个「装得下手机」的服务不该有 3 GB 垃圾。
//
// GOMEMLIMIT 是 Go 1.19 起的软上限：给一个目标值，GC 会主动往回收，
// 而不是被动等翻倍。设成活数据 + 余量，既能把 RSS 压下来，
// 又不会因为设太小导致 GC 抖动（抖动会烧 CPU，比多占内存更糟）。
//
// 用环境变量而不是写死：不同机器余量不同（手机 512 MB 余量，
// 开发机给 4 GB 都行），而这是部署参数，不是代码常量。
func tuneGC() {
	if v := strings.TrimSpace(os.Getenv("GOMEMLIMIT")); v != "" {
		if n, err := parseBytes(v); err == nil && n > 0 {
			debug.SetMemoryLimit(n)
		}
	}
	if v := strings.TrimSpace(os.Getenv("GOGC")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			debug.SetGCPercent(n)
		}
	}
}

// parseBytes 解析 "1200MiB" / "800MB" / "1GiB" / 纯数字。
//
// 不引第三方库：只有这几个单位，五行够用。认不出就报错，
// 不静默回落到默认值——静默回落会让「我明明设了上限」变成一句空话。
func parseBytes(s string) (int64, error) {
	lower := strings.ToLower(strings.TrimSpace(s))
	mult := int64(1)
	for suffix, m := range map[string]int64{
		"gib": 1 << 30, "gb": 1e9, "g": 1 << 30,
		"mib": 1 << 20, "mb": 1e6, "m": 1 << 20,
		"kib": 1 << 10, "kb": 1e3, "k": 1 << 10,
	} {
		if strings.HasSuffix(lower, suffix) {
			lower = strings.TrimSpace(strings.TrimSuffix(lower, suffix))
			mult = m
			break
		}
	}
	n, err := strconv.ParseFloat(lower, 64)
	if err != nil {
		return 0, fmt.Errorf("bad size %q", s)
	}
	return int64(n * float64(mult)), nil
}

// runServe 是默认行为：起服务。
func runServe(args []string) int {
	fs := flag.NewFlagSet("zero-memcp", flag.ExitOnError)
	var (
		dataDir    = fs.String("data", "", "Data directory (contains system/ and repos/)")
		configFile = fs.String("config", "", "Config file (users, groups, projects, permissions, maintenance)")
		defBranch  = fs.String("branch", "", "Default branch (from config or built-in default)")
		listen     = fs.String("listen", "", "Listen address (default 127.0.0.1:1729)")
		endpoint   = fs.String("endpoint", "", "Endpoint identity, e.g. blackbox or laptop")
		weightsDir = fs.String("weights", "", "Read-frequency state directory (default: $HOME/.zero-memcp/weights); a legacy weights.json path is migrated automatically")
		embedLib   = fs.String("embed-lib", "", "Path to libonnxruntime (enables semantic search when model+vocab also given)")
		embedModel = fs.String("embed-model", "", "Path to ONNX embedding model (e.g. bge-small-zh-int8.onnx)")
		embedVocab = fs.String("embed-vocab", "", "Path to BERT vocab.txt for the embedding model")
		vecDir     = fs.String("vector-dir", "", "Vector cache directory (default: <data>/vectors)")
	)
	_ = fs.Parse(args)

	tuneGC()

	// 把「换基座等不到读者」这件事接到 stderr。
	//
	// index 包不依赖日志框架，只留一个注入点；不接的话这条唯一的
	// 泄漏信号会静默消失，而它的表现是「内存缓慢上涨 + 每次换基座
	// 卡 30 秒」——两个症状都不会自己指向借还计数。
	index.SetBaseSwapLogger(func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "zero-memcp: "+format+"\n", args...)
	})

	data := expandHome(*dataDir)
	cfgPth := expandHome(*configFile)
	if data == "" && cfgPth == "" {
		fmt.Fprintln(os.Stderr, "zero-memcp: specify at least one of -data or -config")
		return 2
	}

	// 权重状态：从「单文件」改成「按项目分片的目录」。
	//
	// 旧配置可能还写着 weights.json（文件路径）。遇到这种情况：
	// 把它的同目录 weights/ 作为分片目录，并在启动前把旧文件迁进去。
	// 迁移完成后旧文件改名 .migrated，保证只跑一次（迁移是 sum 语义，
	// 幂等性靠退役机制保证而不是靠合并语义）。
	wDir := expandHome(*weightsDir)
	if wDir == "" {
		home, _ := os.UserHomeDir()
		if home != "" {
			wDir = filepath.Join(home, ".zero-memcp", "weights")
		}
	}
	var legacyWeights string
	if strings.HasSuffix(wDir, ".json") {
		legacyWeights = wDir
		wDir = filepath.Join(filepath.Dir(wDir), "weights")
	} else if home, _ := os.UserHomeDir(); home != "" {
		// 默认位置上的旧文件也要迁
		cand := filepath.Join(home, ".zero-memcp", "weights.json")
		if _, err := os.Stat(cand); err == nil {
			legacyWeights = cand
		}
	}
	if legacyWeights != "" {
		if n, dropped, err := weights.MigrateLegacy(legacyWeights, wDir); err != nil {
			fmt.Fprintf(os.Stderr, "zero-memcp: migrate legacy weights %s: %v\n", legacyWeights, err)
		} else {
			fmt.Fprintf(os.Stderr, "zero-memcp: migrated %d weight entries (%d bare duplicates dropped) from %s into %s\n",
				n, dropped, legacyWeights, wDir)
		}
	}

	branch := *defBranch

	// 没有配置文件 = 第一次启动，进引导模式。
	//
	// 服务端硬性要求至少一个 [[user]]，而这时一个都没有。不放松那条
	// 校验（没有用户的实例会静默拒绝一切，理由藏在权限代码里），
	// 而是先起在「只能打开初始化页面」的模式：人在页面上填用户名、
	// 口令、第一个记忆仓库，才第一次写出配置文件。
	//
	// 配置文件路径在这里就要定下来：引导完成时会写到这个位置。
	if cfgPth == "" && data != "" {
		cfgPth = filepath.Join(data, "zero-memcp.toml")
		if _, statErr := os.Stat(cfgPth); statErr == nil {
			// 文件已存在就不是第一次启动（可能上次引导写过）。
			// 这时按常规加载；加载失败会由 New 报出清晰错误。
		}
	}
	setupOnly := cfgPth != "" && !fileExists(cfgPth)

	// 引导模式下的默认分支必须与将来写出的配置一致。
	//
	// 这里写死 "main" 而不是交给内置默认（那是历史遗留的 "zero"）：
	// 引导生成的配置里写着 default_branch = "main"，而服务在引导完成前
	// 就已经用它决定address 前缀。两边不一致时，用户填完表写下的
	// 第一条记忆会落到另一条分支上。
	setupBranch := ""
	if setupOnly {
		setupBranch = "main"
	}

	cfg := server.Config{
		DataDir:       data,
		SetupOnly:     setupOnly,
		ConfigFile:    cfgPth,
		DefaultBranch: branch,
		SetupBranch:   setupBranch,
		Endpoint:      *endpoint,
		WeightsDir:    wDir,
	}
	cfg.Semantic.LibPath = expandHome(*embedLib)
	cfg.Semantic.ModelPath = expandHome(*embedModel)
	cfg.Semantic.VocabPath = expandHome(*embedVocab)
	cfg.Semantic.VectorDir = expandHome(*vecDir)
	// 语义检索资产：命令行优先，配置文件其次。
	//
	// 为什么配置优先于命令行缺省：模型路径是「装好就不动」的本机资产，
	// 每次启动都背四个长参数不现实。但命令行必须能覆盖它——
	// 换模型做对比实验时不该去改全局配置。
	if cfgPth != "" {
		if f, err := config.Load(cfgPth); err == nil && f != nil {
			if cfg.Semantic.LibPath == "" {
				cfg.Semantic.LibPath = expandHome(f.Semantic.Lib)
			}
			if cfg.Semantic.ModelPath == "" {
				cfg.Semantic.ModelPath = expandHome(f.Semantic.Model)
			}
			if cfg.Semantic.VocabPath == "" {
				cfg.Semantic.VocabPath = expandHome(f.Semantic.Vocab)
			}
			if cfg.Semantic.VectorDir == "" {
				cfg.Semantic.VectorDir = expandHome(f.Semantic.Vectors)
			}
			// 降级链与批量参数来自配置文件。命令行没有对应开关：
			// 链是多条带结构的声明，不适合压成 flag。
			if len(cfg.Semantic.Providers) == 0 {
				cfg.Semantic.Providers = f.Semantic.Providers
			}
			if cfg.Semantic.BatchSize == 0 {
				cfg.Semantic.BatchSize = f.Semantic.BatchSize
			}
			if cfg.Semantic.MaintainInterval == 0 {
				cfg.Semantic.MaintainInterval = f.Semantic.MaintainInterval
			}
		}
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	// 端口即实例互斥：让 New 在碰数据目录之前把监听面占住。
	//
	// 只在这里打开：库用户与测试会同时存在几十个实例（各自临时目录），
	// 而端口是机器级资源——默认去绑 1729 会和正在跑的服务打架。
	cfg.ClaimListeners = true

	// 尽早打启动时钟：冷启动的分段耗时从这里开始算。
	server.StartStartupClock()
	srv, err := server.New(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "zero-memcp: %v\n", err)
		return 1
	}

	// 收到信号时关闭监听，让 Start 返回。
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		_ = srv.Close()
	}()

	for _, addr := range srv.ListenAddrs() {
		fmt.Fprintf(os.Stderr, "zero-memcp: listening on %s (%s)\n", addr, srv.DescribeProjects())
	}
	for _, u := range srv.AdminURLs() {
		fmt.Fprintf(os.Stderr, "  WebUI: %s\n", u)
	}
	// 初始管理口令只打印这一次。
	//
	// 它会被写进 docker logs 之类的日志，所以它的价值不在保密，
	// 而在于一次性：第一次登录后强制改密，改完这个值当场作废。
	// 没有「强制改密」这一步，随机口令就退化成写在日志里的常驻密码。
	if pw := srv.TakeBootstrapPassword(); pw != "" {
		fmt.Fprintf(os.Stderr, "\n")
		fmt.Fprintf(os.Stderr, "  Initial WebUI password: %s\n", pw)
		fmt.Fprintf(os.Stderr, "  This password is one-time and must be changed after the first login.\n")
		fmt.Fprintf(os.Stderr, "  To provide your own initial password, set ZERO_MEMCP_UI_PASS before startup.\n")
		fmt.Fprintf(os.Stderr, "\n")
	}
	if err := srv.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "zero-memcp: %v\n", err)
		return 1
	}
	return 0
}

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := expandHome(strings.TrimSpace(part)); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// expandHome 保留成薄包装，只为了让命令行的调用点读起来短一点。
// 展开规则只有一份实现（config.ExpandHome）：配置文件里的 data 也走它，
// 两处规则一旦分叉，就会出现「命令行能用、配置里建出名字叫 ~ 的目录」。
func expandHome(p string) string {
	return config.ExpandHome(p)
}

// fileExists 报告路径是否存在（不区分文件/目录）。
func fileExists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}
