package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/open-mcp-ai/zero-memcp/internal/acl"
	"github.com/open-mcp-ai/zero-memcp/internal/wordgraph"
)

// Tuning 是一次查询的数值门槛。
//
// # 为什么它要能在运行时改
//
// 这些数字此前是 const：改一档要改代码、重编译、重启。而它们恰恰是
// 最需要边用边调的那类——碎片判据紧一档，核心词被整句判掉；松一档，
// 联想行冒出一批滑窗碎片。判断该紧该松只能读真实输出，所以它必须
// 能在会话里改、改完立刻见效。
//
// # 为什么按 role 分
//
// 同一个服务端上，贴吧分身的语料是短句连篇，主库是长设计记录。
// 「短句里两字词紧挨着」比长文里常见得多，同一档碎片门槛对前者过紧、
// 对后者过松。role 已经是「同一次调用只看哪块」的载体，门槛跟着它走
// 是同一件事的延伸——不给每个子 agent 发一份配置，只在它的 role 上写。
type Tuning struct {
	// RecallTop 是返回给调用方的席位数。默认 3。
	RecallTop int
	// RecallPool 是折叠前的候选池大小。默认 12。
	RecallPool int
	// MinCoverage 是最低查询词覆盖率（低于它只给地址不给正文）。默认 0.5。
	MinCoverage float64
	// PreviewRatio 是「够得上的」分数线：低于首条这个比例不给预览。默认 0.8。
	PreviewRatio float64
	// RelatedPerWord 是每个查询词带出多少个联想词。默认 8。
	RelatedPerWord int
	// Frag 是碎片判据的门槛。
	Frag wordgraph.Thresholds
}

// DefaultTuning 是出厂门槛。
func DefaultTuning() Tuning {
	return Tuning{
		RecallTop:      recallTop,
		RecallPool:     recallPool,
		MinCoverage:    recallMinCoverage,
		PreviewRatio:   recallPreviewRatio,
		RelatedPerWord: relatedPerWord,
		Frag:           wordgraph.DefaultThresholds(),
	}
}

// normalized 把零值补成默认值：只改一档时其余不漂。
func (t Tuning) normalized() Tuning {
	d := DefaultTuning()
	if t.RecallTop <= 0 {
		t.RecallTop = d.RecallTop
	}
	if t.RecallPool <= 0 {
		t.RecallPool = d.RecallPool
	}
	if t.MinCoverage <= 0 || t.MinCoverage > 1 {
		t.MinCoverage = d.MinCoverage
	}
	if t.PreviewRatio <= 0 || t.PreviewRatio > 1 {
		t.PreviewRatio = d.PreviewRatio
	}
	if t.RelatedPerWord <= 0 {
		t.RelatedPerWord = d.RelatedPerWord
	}
	return t
}

// tuningNow 取本次调用生效的门槛。
//
// 三层覆盖，后者赢：出厂 → 配置文件 [search] → 调用方 role 上写的。
// role 那一层用 c.Role 查，而不是「当前身份」——同一个人换个 role
// 调用，就该用那个 role 的门槛。
func (s *Server) tuningNow(c Caller) Tuning {
	t := s.baseTuning()
	if c.Role != "" && s.roles != nil {
		if role, ok := s.roles.Lookup(c.Role); ok && role.Tuning != nil {
			t = mergeTuning(t, roleTuning(*role.Tuning))
		}
	}
	return t.normalized()
}

// baseTuning 是配置文件那一层。
func (s *Server) baseTuning() Tuning {
	if v := s.tuning.Load(); v != nil {
		return *v
	}
	return DefaultTuning()
}

// roleTuning 把 role 上的覆盖转成 Tuning。
func roleTuning(rt acl.RoleTuning) Tuning {
	return Tuning{
		RecallTop:      rt.RecallTop,
		RecallPool:     rt.RecallPool,
		MinCoverage:    rt.MinCoverage,
		PreviewRatio:   rt.PreviewRatio,
		RelatedPerWord: rt.RelatedPerWord,
		Frag: wordgraph.Thresholds{
			FragmentRatio:       rt.FragRatio,
			FragmentSample:      rt.FragSample,
			MinIdenticalDocFreq: rt.FragMinDocFreq,
			MinIndependentLife:  rt.FragMinLife,
		},
	}
}

// SetBaseTuning 装配置文件里的门槛（启动时调用一次）。
func (s *Server) SetBaseTuning(t Tuning) {
	n := t.normalized()
	s.tuning.Store(&n)
}

// mergeTuning 把非零字段从 over 覆盖到 base 上。
//
// 语义是「只覆盖写到的」：role 上只写 frag_ratio，其余仍用配置文件的。
func mergeTuning(base, over Tuning) Tuning {
	if over.RecallTop > 0 {
		base.RecallTop = over.RecallTop
	}
	if over.RecallPool > 0 {
		base.RecallPool = over.RecallPool
	}
	if over.MinCoverage > 0 {
		base.MinCoverage = over.MinCoverage
	}
	if over.PreviewRatio > 0 {
		base.PreviewRatio = over.PreviewRatio
	}
	if over.RelatedPerWord > 0 {
		base.RelatedPerWord = over.RelatedPerWord
	}
	if over.Frag.FragmentRatio > 0 {
		base.Frag.FragmentRatio = over.Frag.FragmentRatio
	}
	if over.Frag.FragmentSample > 0 {
		base.Frag.FragmentSample = over.Frag.FragmentSample
	}
	if over.Frag.MinIdenticalDocFreq > 0 {
		base.Frag.MinIdenticalDocFreq = over.Frag.MinIdenticalDocFreq
	}
	if over.Frag.MinIndependentLife > 0 {
		base.Frag.MinIndependentLife = over.Frag.MinIndependentLife
	}
	return base
}

// tuningLine 是一行可读的门槛摘要，给 `tune` 动词用。
func tuningLine(t Tuning) string {
	return strings.Join([]string{
		"top=" + strconv.Itoa(t.RecallTop),
		"pool=" + strconv.Itoa(t.RecallPool),
		"min_coverage=" + trimFloat(t.MinCoverage),
		"preview_ratio=" + trimFloat(t.PreviewRatio),
		"related_per_word=" + strconv.Itoa(t.RelatedPerWord),
		"frag_ratio=" + trimFloat(t.Frag.FragmentRatio),
		"frag_sample=" + strconv.Itoa(t.Frag.FragmentSample),
		"frag_min_docfreq=" + strconv.Itoa(t.Frag.MinIdenticalDocFreq),
		"frag_min_life=" + strconv.Itoa(t.Frag.MinIndependentLife),
	}, " ")
}

// tuneKeys 是 `tune` 动词认的键。名字与 role 上 JSON 的字段一一对应，
// 这样同一句话在命令行与 roles.json 里读起来是同一个东西。
var tuneKeys = []string{
	"top", "pool", "min_coverage", "preview_ratio", "related_per_word",
	"frag_ratio", "frag_sample", "frag_min_docfreq", "frag_min_life",
}

// tuneUsage 是错误里给的用法。写全，别让人去猜键名。
const tuneUsage = `usage:
  tune                                 show the thresholds in effect
  tune set <key>=<value> [<key>=<value> ...]        change the server defaults (root)
  tune role <name> set <key>=<value> ...            change one role's thresholds (root)
  tune role <name> clear                            drop that role's overrides (root)
keys: ` + "top pool min_coverage preview_ratio related_per_word frag_ratio frag_sample frag_min_docfreq frag_min_life"

// execTune 实现 tune 动词：看门槛、改门槛。
//
// # 为什么要能从 MCP 改
//
// 这些数字是「读真实输出才能定」的：碎片判据紧一档，核心词被整句判掉；
// 松一档，联想行冒出一批滑窗碎片。此前改一档要改代码、重编译、重启，
// 于是没人调——调一次的代价比容忍噪音高。改成运行时改之后，
// 「这次查询的联想词太脏」当场就能收一档再查一遍。
//
// # 为什么按 role 存
//
// 同一个服务端上，贴吧分身的语料是短句连篇，主库是长设计记录，
// 同一档碎片门槛对前者过紧、对后者过松。role 已经是「这一次调用
// 按什么口径看」的载体，门槛跟着它走是同一件事的延伸。
func (s *Server) execTune(rest string, c Caller) (TermResult, error) {
	rest = strings.TrimSpace(rest)
	if rest == "" || rest == "ls" || rest == "show" {
		base := s.baseTuning()
		eff := s.tuningNow(c)
		lines := []string{"defaults: " + tuningLine(base)}
		if c.Role != "" {
			lines = append(lines, fmt.Sprintf("role %s: %s", c.Role, tuningLine(eff)))
		}
		if s.roles != nil {
			for _, r := range s.roles.Roles() {
				if r.Tuning == nil {
					continue
				}
				lines = append(lines, fmt.Sprintf("role %s: %s", r.Name, tuningLine(mergeTuning(base, roleTuning(*r.Tuning)))))
			}
		}
		return TermResult{Text: strings.Join(lines, "\n"), Structured: map[string]any{
			"defaults": base, "effective": eff,
		}}, nil
	}

	// role 分支：tune role <name> set ... | tune role <name> clear
	if sub, body, ok := strings.Cut(rest, " "); ok && sub == "role" {
		if err := s.requireRootGlobal(c, 'w'); err != nil {
			return TermResult{}, err
		}
		if s.roles == nil {
			return TermResult{}, errors.New("this instance has no usable role store (system/roles.json unreadable)")
		}
		name, cmd, _ := strings.Cut(strings.TrimSpace(body), " ")
		name = strings.TrimSpace(name)
		cmd = strings.TrimSpace(cmd)
		if name == "" || cmd == "" {
			return TermResult{}, errors.New(tuneUsage)
		}
		role, ok := s.roles.Lookup(name)
		if !ok {
			return TermResult{}, fmt.Errorf("no role named %q (role ls to see them)", name)
		}
		switch {
		case cmd == "clear":
			role.Tuning = nil
		case strings.HasPrefix(cmd, "set"):
			kv := strings.TrimSpace(strings.TrimPrefix(cmd, "set"))
			cur := acl.RoleTuning{}
			if role.Tuning != nil {
				cur = *role.Tuning
			}
			next, err := applyTuneKV(cur, kv)
			if err != nil {
				return TermResult{}, err
			}
			role.Tuning = &next
		default:
			return TermResult{}, errors.New(tuneUsage)
		}
		if err := s.roles.Put(role); err != nil {
			return TermResult{}, err
		}
		return TermResult{Text: fmt.Sprintf("role %s: %s", name,
			tuningLine(mergeTuning(s.baseTuning(), roleTuning(ptrOrZero(role.Tuning))))),
			Structured: map[string]any{"role": name, "tuning": role.Tuning}}, nil
	}

	// 服务端默认：tune set k=v ...
	cmd, kv, _ := strings.Cut(rest, " ")
	if cmd != "set" {
		return TermResult{}, errors.New(tuneUsage)
	}
	if err := s.requireRootGlobal(c, 'w'); err != nil {
		return TermResult{}, err
	}
	base := s.baseTuning()
	next, err := applyTuneKV(roleTuningOf(base), strings.TrimSpace(kv))
	if err != nil {
		return TermResult{}, err
	}
	t := roleTuning(next)
	s.SetBaseTuning(t)
	if err := s.saveTuning(t); err != nil {
		return TermResult{}, err
	}
	// 图上的默认门槛跟着改：预热与惰性计算都读它。
	if g := s.wordGraphNow(); g != nil {
		g.SetThresholds(t.Frag)
	}
	return TermResult{Text: "defaults: " + tuningLine(t), Structured: map[string]any{"defaults": t}}, nil
}

// ptrOrZero 解引用，nil 给零值。
func ptrOrZero(p *acl.RoleTuning) acl.RoleTuning {
	if p == nil {
		return acl.RoleTuning{}
	}
	return *p
}

// roleTuningOf 把 Tuning 摊平成 role 的覆盖形状（零值 = 不覆盖）。
func roleTuningOf(t Tuning) acl.RoleTuning {
	return acl.RoleTuning{
		RecallTop:      t.RecallTop,
		RecallPool:     t.RecallPool,
		MinCoverage:    t.MinCoverage,
		PreviewRatio:   t.PreviewRatio,
		RelatedPerWord: t.RelatedPerWord,
		FragRatio:      t.Frag.FragmentRatio,
		FragSample:     t.Frag.FragmentSample,
		FragMinDocFreq: t.Frag.MinIdenticalDocFreq,
		FragMinLife:    t.Frag.MinIndependentLife,
	}
}

// applyTuneKV 把 "k=v k=v" 应用到一份覆盖上。
//
// 值必须能解析、必须落在有意义的区间里：frag_ratio=1.5 会让
// allowMiss 变成负数，于是每个词都被判成碎片——那是个静默的
// 全库失效，不是「配置写错了」。所以在这里挡住。
func applyTuneKV(cur acl.RoleTuning, kv string) (acl.RoleTuning, error) {
	if kv == "" {
		return cur, errors.New(tuneUsage)
	}
	for _, pair := range strings.Fields(kv) {
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			return cur, fmt.Errorf("expected <key>=<value>, got %q\n%s", pair, tuneUsage)
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return cur, fmt.Errorf("%s: %q is not a number", k, v)
		}
		iv := int(f)
		switch k {
		case "top":
			if iv < 1 {
				return cur, errors.New("top must be >= 1")
			}
			cur.RecallTop = iv
		case "pool":
			if iv < 1 {
				return cur, errors.New("pool must be >= 1")
			}
			cur.RecallPool = iv
		case "min_coverage":
			if f <= 0 || f > 1 {
				return cur, errors.New("min_coverage must be in (0, 1]")
			}
			cur.MinCoverage = f
		case "preview_ratio":
			if f <= 0 || f > 1 {
				return cur, errors.New("preview_ratio must be in (0, 1]")
			}
			cur.PreviewRatio = f
		case "related_per_word":
			if iv < 1 {
				return cur, errors.New("related_per_word must be >= 1")
			}
			cur.RelatedPerWord = iv
		case "frag_ratio":
			if f <= 0 || f > 1 {
				return cur, errors.New("frag_ratio must be in (0, 1]")
			}
			cur.FragRatio = f
		case "frag_sample":
			if iv < 1 {
				return cur, errors.New("frag_sample must be >= 1")
			}
			cur.FragSample = iv
		case "frag_min_docfreq":
			if iv < 1 {
				return cur, errors.New("frag_min_docfreq must be >= 1")
			}
			cur.FragMinDocFreq = iv
		case "frag_min_life":
			if iv < 0 {
				return cur, errors.New("frag_min_life must be >= 0")
			}
			cur.FragMinLife = iv
		default:
			return cur, fmt.Errorf("unknown key %q\n%s", k, tuneUsage)
		}
	}
	return cur, nil
}

// tuningPath 是服务端默认门槛的落盘位置。
//
// 单独一个文件而不是写回 TOML：配置文件是手写带注释的，程序回写会把
// 注释与排版一起吃掉。运行时改的东西放运行时文件，人读的注释留在人手里。
func (s *Server) tuningPath() string {
	return filepath.Join(s.cfg.DataDir, "system", "tune.json")
}

// saveTuning 落盘。写临时文件再改名：中途崩掉不会留下半个 JSON。
func (s *Server) saveTuning(t Tuning) error {
	path := s.tuningPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(roleTuningOf(t), "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// loadTuning 读回上次 tune 的结果。没有文件就用出厂值。
func (s *Server) loadTuning() {
	path := s.tuningPath()
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var rt acl.RoleTuning
	if err := json.Unmarshal(b, &rt); err != nil {
		s.logf("tuning: %v (using defaults)", err)
		return
	}
	t := roleTuning(rt)
	s.SetBaseTuning(t)
	if g := s.wordGraphNow(); g != nil {
		g.SetThresholds(t.Frag)
	}
	s.logf("tuning: %s", tuningLine(t))
}
