package guard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 术语门禁：工作层 / 历史层。
//
// # 为什么术语也要上门禁
//
// `docs/DESIGN-WORKLAYER.md` 在 2026-11 就把「工作层」从缓存提升为节点间
// 同步的主体，commit 降级为历史书签。但 `docs/DESIGN.md` 与 148 处代码注释
// 一直还在说「脏层」，标识符也仍然是 `dirty`。结果是：读代码的人（包括
// 负责改这段代码的 agent）会把「工作层 = 会折叠掉、会被删掉的脏缓存」
// 重新推理一遍，然后按那个模型去修 bug——修出来的东西与设计相反。
//
// 这不是文风问题。旧模型里 commit 会消费工作层，于是**必须**有读写互斥；
// 新模型里 commit 只是拍快照，那把互斥闸就没有存在的理由。术语滑回去，
// 设计决策就跟着滑回去。
//
// 所以：旧称可以出现在「历史对照」里，但必须当行标注来意；其它地方出现
// 就是失败。标注词是明确的四个：原脏层 / 当时叫 / 旧称 / 迁移前。
const (
	bannedDirty   = "脏层"
	bannedClean   = "干净层"
	bannedCommit  = "提交层"
	vocabMarkHint = "原脏层、当时叫、旧称、迁移前"
)

// vocabMarks 是允许保留旧称的行内标注。
var vocabMarks = []string{"原脏层", "当时叫", "旧称", "迁移前"}

// scanVocabulary 返回一处文本里的违规行（1-based 行号 + 内容）。
//
// 纯函数，便于用 fixture 测门禁自己。
func scanVocabulary(text string) []string {
	var out []string
	for i, line := range strings.Split(text, "\n") {
		// 「已提交层」是正常说法（"已提交的那一层"），不是旧称「提交层」。
		// 先中和掉再判，避免把正常句子报成违规。
		line = strings.ReplaceAll(line, "已提交层", "已提交的那一层")
		if !strings.Contains(line, bannedDirty) &&
			!strings.Contains(line, bannedClean) &&
			!strings.Contains(line, bannedCommit) {
			continue
		}
		marked := false
		for _, m := range vocabMarks {
			if strings.Contains(line, m) {
				marked = true
				break
			}
		}
		if !marked {
			out = append(out, fileLine(i+1, line))
		}
	}
	return out
}

func fileLine(n int, s string) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) > 120 {
		trimmed = trimmed[:120] + "…"
	}
	return itoa(n) + ": " + trimmed
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// TestWorkLayerVocabulary 扫全模块的 .go 与文档，禁止未标注的旧称。
func TestWorkLayerVocabulary(t *testing.T) {
	root := moduleRoot(t)
	var offenders []string
	scanned := 0

	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", ".ext-align", "dist", "bin":
				return filepath.SkipDir
			}
			return nil
		}
		// 门禁自己必须写出旧称（fixture 里逐条列出），跳过它。
		// 代价是它自己不在门禁覆盖范围内——这个文件只放门禁与 fixture。
		if filepath.Base(path) == "vocabulary_test.go" {
			return nil
		}
		switch {
		case strings.HasSuffix(path, ".go"):
		case strings.HasSuffix(path, ".md"):
		default:
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		scanned++
		rel, _ := filepath.Rel(root, path)
		for _, hit := range scanVocabulary(string(raw)) {
			offenders = append(offenders, rel+" "+hit)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	if scanned < 100 {
		t.Fatalf("只扫到 %d 个文件，术语门禁没有覆盖整个模块", scanned)
	}
	if len(offenders) > 0 {
		t.Fatalf("发现未标注的旧术语（%s）：\n  %s\n\n"+
			"模型与术语见 docs/DESIGN-WORKLAYER.md。旧称只允许出现在历史对照里，"+
			"且当行必须写明来意（%s）。",
			vocabMarkHint, strings.Join(offenders, "\n  "), vocabMarkHint)
	}
}

// 门禁自己也要被测：漏掉的检查比没有检查更坏。
func TestVocabularyScannerCatchesOldTerms(t *testing.T) {
	cases := []struct {
		name string
		src  string
		want int
	}{
		{"脏层 裸用", "commit 会把脏层折叠进 Git 树", 1},
		{"干净层 裸用", "读取时先看工作层再看干净层", 1},
		{"一行两个旧称", "脏层与干净层是一对", 1},
		{"提交层 裸用", "提交层是 HEAD 以下的历史", 1},
		{"标注过的历史对照", "工作层（原脏层）是主体", 0},
		{"当时叫", "工作层（当时叫「脏层」）", 0},
		{"旧称", "旧称脏层，现已改名", 0},
		{"迁移前", "迁移前的模型：脏层是缓存", 0},
		{"新术语", "工作层写入，历史层快照", 0},
		{"混合（一行标注、另一行不标注）", "工作层（原脏层）\n脏层会被删掉", 1},
	}
	for _, c := range cases {
		got := scanVocabulary(c.src)
		if len(got) != c.want {
			t.Errorf("%s: 抓到 %d 处，期望 %d 处：%v", c.name, len(got), c.want, got)
		}
	}
}
