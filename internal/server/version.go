package server

import "runtime/debug"

// Version 是构建时注入的版本号：-ldflags "-X ...server.Version=v0.2.24".
//
// 默认**空字符串**，不用占位符。
//
// 早先默认是 "0.1.0-dev"，那是个很坏的选择：源码直接 `go build` 出来的
// 二进制会把一个看着像版本号、其实是假的东西报给 /health 和面板。排障时
// 第一件事就是「这台跑的到底是哪一版」，而 0.1.0-dev 既不是版本也不是
// 「不知道」——它把人往错误方向带，还让人以为构建脚本漏了注入。
//
// 对这件事的要求只有一句：要么不写，要么写对。
var Version = ""

// resolveVersion 决定对外报什么。纯函数，便于测试三个分支。
//
// 优先级：构建注入 > 仓库事实（git revision）> 空（调用方省略这个字段）。
//
// 中间这一档是「写对」的关键：Go 的 build info 自带 VCS 信息，
// 所以源码构建不再是一个无名氏——它知道自己来自哪个提交。
func resolveVersion(injected, vcsRevision string, vcsModified bool) string {
	if injected != "" {
		return injected
	}
	if vcsRevision != "" {
		short := vcsRevision
		if len(short) > 7 {
			short = short[:7]
		}
		if vcsModified {
			// 有未提交改动就说出来：这时的二进制不对应任何一个提交，
			// 只报提交号会让人以为它等于仓库里那一版。
			return short + "-dirty"
		}
		return short
	}
	return ""
}

// EffectiveVersion 返回当前这个二进制**真正**能说清的版本；说不清就返回空串。
//
// 空串的含义是「我不知道我是哪一版」，调用方据此省略字段——
// 而不是塞一个占位符假装知道。
func EffectiveVersion() string {
	if Version != "" {
		return Version
	}
	rev, modified := vcsInfo()
	return resolveVersion("", rev, modified)
}

// vcsInfo 从 Go 的 build info 里取 git 提交与是否有未提交改动。
//
// 只在仓库里构建且未加 -buildvcs=false 时存在；取不到就返回空。
func vcsInfo() (revision string, modified bool) {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "", false
	}
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	return revision, modified
}
