package wordgraph

// Thresholds 是碎片判据的全部数值门槛。
//
// # 为什么它是参数而不是常量
//
// 这些数字此前是 const：改一次要改代码、重编译、重启。而它们恰恰是
// 最需要边用边调的那类——碎片判据松一档，联想行立刻多出一批噪音；
// 紧一档，核心词被整句判掉（实测 `recall 轮次结构 一轮一次写入` 全判掉）。
// 判断「该松还是该紧」只能靠读真实输出，所以它必须能在运行时改。
//
// 按调用方传进来的第二个理由：不同 role 面对的是不同语料。贴吧分身的
// 记录里短句多、碎片形态不一样，它要的门槛不该和主库共用一套。
//
// # 零值即默认
//
// 没写到的字段（0）在 normalized 里补成默认值。这样调用方只需要
// 覆盖它关心的那一两个，其余保持出厂行为。
type Thresholds struct {
	// FragmentRatio 是「紧邻覆盖」的判定线：q 的出现里至少这么多比例
	// 贴着同一个更常见的兄弟，才判成碎片。默认 0.5。
	FragmentRatio float64
	// FragmentSample 是判定碎片时最多抽样多少篇。默认 64。
	FragmentSample int
	// MinIdenticalDocFreq 是「文档集合逐篇相同」这条判据的最小 df。默认 3。
	MinIdenticalDocFreq int
	// MinIndependentLife 是候选词「不含查询词时仍出现的篇数」下限。默认 3。
	MinIndependentLife int
	// DependentRatio 是「碎片与所属真词同篇占比」的判定线。默认 0.9。
	//
	// 碎片几乎总与真词同篇（忆体 出现在 3 篇，3 篇都含 记忆 → 1.0），
	// 真词对不会（记录 900 篇里与 记忆 同篇的只 60 篇 → 0.07）。
	DependentRatio float64
	// CooccurSample 是算共现时最多抽样多少篇。默认 2000。
	//
	// 它直接决定**冷查**的延迟：第一次为一个词算邻居要物化这批文档的
	// token（实测 14 万篇语料下取 2000 篇 ≈ 100 万 token，是冷查 5.7 秒
	// 的全部来源）。调小更快但共现比例更粗。
	CooccurSample int
}

// DefaultThresholds 是出厂门槛。
func DefaultThresholds() Thresholds {
	return Thresholds{
		FragmentRatio:       fragmentRatio,
		FragmentSample:      fragmentSample,
		MinIdenticalDocFreq: minIdenticalDocFreq,
		MinIndependentLife:  minIndependentLife,
		DependentRatio:      dependentRatio,
		CooccurSample:       defaultCooccurSample,
	}
}

// normalized 把零值补成默认值。
func (t Thresholds) normalized() Thresholds {
	d := DefaultThresholds()
	if t.FragmentRatio <= 0 || t.FragmentRatio > 1 {
		t.FragmentRatio = d.FragmentRatio
	}
	if t.FragmentSample <= 0 {
		t.FragmentSample = d.FragmentSample
	}
	if t.MinIdenticalDocFreq <= 0 {
		t.MinIdenticalDocFreq = d.MinIdenticalDocFreq
	}
	if t.MinIndependentLife <= 0 {
		t.MinIndependentLife = d.MinIndependentLife
	}
	return t
}

// SetThresholds 替换碎片判据的门槛，立即对后续查询生效。
//
// 零值字段补默认值：调用方只改它关心的一两个，其余不漂。
func (g *Graph) SetThresholds(t Thresholds) {
	n := t.normalized()
	g.thr.Store(&n)
}

// Thresholds 返回当前生效的门槛。
func (g *Graph) Thresholds() Thresholds {
	return *g.thr.Load()
}

// defaultCooccurSample 是算共现时抽样篇数的出厂值（运行时可 tune）。
//
// 2000 的依据：倒排按时间/地址排序而非相关性，前 2000 篇对 14 万篇语料
// 是有代表性的一批。代价是冷查时要物化这批文档的 token（≈100 万 token），
// 实测这就是冷查 5.7 秒的全部来源——所以它必须可调，不能写死。
const defaultCooccurSample = 2000
