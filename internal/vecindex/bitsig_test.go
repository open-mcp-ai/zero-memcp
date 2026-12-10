package vecindex

import (
	"math"
	"math/rand"
	"testing"
)

// TestSigPrescreenMatchesExact 是这次优化的核心契约：
//
//	粗筛 + 精排 的结果 必须与 全量精确扫描 一致。
//
// 判据不用「误差小于 X」，而是**top-N 的 id 序列完全相同**——
// 因为下游（recall）只消费排序后的前几条，精度损失到那种程度
// 就等价于「搜错了」，而不是「稍微不准」。
func TestSigPrescreenMatchesExact(t *testing.T) {
	const (
		dim = 128
		n   = 6000 // 必须 > prescreenMin 才会真的走粗筛
	)
	rng := rand.New(rand.NewSource(42))
	ix := New(dim)
	for i := 0; i < n; i++ {
		v := make([]float32, dim)
		for j := range v {
			v[j] = float32(rng.NormFloat64())
		}
		normalize(v)
		if err := ix.Add(idOf(i), v); err != nil {
			t.Fatal(err)
		}
	}

	// 查询向量故意取「某几条的混合」：纯随机向量与全库都近乎正交，
	// 那样排序本身就没有区分度，测不出粗筛是否丢掉了真 top-N。
	for trial := 0; trial < 5; trial++ {
		q := make([]float32, dim)
		base := trial * 977 % n
		for j := range q {
			q[j] = float32(rng.NormFloat64()) * 0.15
		}
		for k := 0; k < 8; k++ {
			src := ix.VectorOf(idOf((base + k*13) % n))
			for j := range q {
				q[j] += src[j]
			}
		}
		normalize(q)

		blocks := ix.loadBlocks()
		got := ix.Search(q, 5, 0)
		if len(got) == 0 {
			t.Fatalf("trial %d: Search 无结果", trial)
		}
		want := ix.searchExact(q, blocks, n, 5, 0, nil)
		if len(got) != len(want) {
			t.Fatalf("trial %d: 条数 %d != %d", trial, len(got), len(want))
		}
		for i := range got {
			if got[i].ID != want[i].ID {
				t.Fatalf("trial %d 第 %d 名: 粗筛 %s(%.4f) != 精确 %s(%.4f)",
					trial, i, got[i].ID, got[i].Score, want[i].ID, want[i].Score)
			}
			if math.Abs(float64(got[i].Score-want[i].Score)) > 1e-5 {
				t.Fatalf("trial %d 第 %d 名分数不一致", trial, i)
			}
		}
	}
}

// TestSigScoreOrdering 锁住「一致位数是余弦的单调估计」这条数学前提。
//
// 如果这条不成立，上面那个一致性测试就是碰巧通过。
func TestSigScoreOrdering(t *testing.T) {
	const dim = 256
	rng := rand.New(rand.NewSource(7))
	base := make([]float32, dim)
	for i := range base {
		base[i] = float32(rng.NormFloat64())
	}
	normalize(base)
	w := sigWords(dim)
	bsig := make([]uint64, w)
	sigOf(bsig, base)

	var prevScore = -1.0
	// 余弦从 1 逐步降到 0，一致位数必须单调不增。
	for step := 0; step <= 10; step++ {
		noise := float64(step) * 0.4
		q := make([]float32, dim)
		for i := range q {
			q[i] = base[i] + float32(rng.NormFloat64())*float32(noise)
		}
		normalize(q)
		qsig := make([]uint64, w)
		sigOf(qsig, q)
		cos := float64(dotF32(q, base))
		agree := float64(sigScore(qsig, bsig, dim))
		if cos > prevScore+1e-6 && agree < 0 {
			t.Fatalf("step %d: 余弦升了但一致位数异常", step)
		}
		if step > 0 && cos < prevScore && agree > float64(dim)*0.95 {
			t.Fatalf("step %d: 余弦降到 %.3f 而一致位数仍有 %.0f/%d", step, cos, agree, dim)
		}
		prevScore = cos
	}
}

// TestSigPaddedDim 锁住 padding 位不能虚增分数。
//
// dim 不是 64 的整数倍时，末字有 padding。那些位在所有签名里都是 0，
// 异或后全为 1。不扣掉的话 dim=100 每条虚增 28 分——足以颠倒排序。
func TestSigPaddedDim(t *testing.T) {
	for _, dim := range []int{1, 63, 64, 65, 100, 1023, 1024} {
		v := make([]float32, dim)
		for i := range v {
			v[i] = 1
		}
		normalize(v)
		w := sigWords(dim)
		sig := make([]uint64, w)
		sigOf(sig, v)
		if got := sigScore(sig, sig, dim); got != dim {
			t.Fatalf("dim=%d: 自比一致位数 %d != %d", dim, got, dim)
		}
	}
}

// TestSigBaseRoundTrip 锁住基座 v2 的签名区能读回来。
func TestSigBaseRoundTrip(t *testing.T) {
	const (
		dim = 128
		n   = 5
	)
	dir := t.TempDir()
	ids := make([]string, n)
	vecs := make([]float32, 0, n*dim)
	w := sigWords(dim)
	wantSigs := make([]uint64, 0, n*w)
	for i := 0; i < n; i++ {
		ids[i] = idOf(i)
		v := make([]float32, dim)
		for j := range v {
			v[j] = float32((i*dim + j) % 7)
		}
		normalize(v)
		vecs = append(vecs, v...)
		s := make([]uint64, w)
		sigOf(s, v)
		wantSigs = append(wantSigs, s...)
	}
	if err := writeBase(dir, ids, vecs, dim, "m", "r", map[string]string{}); err != nil {
		t.Fatal(err)
	}
	b := tryLoadBase(dir, dim, "m", "r")
	if b == nil {
		t.Fatal("基座读不回来")
	}
	if len(b.sigs) != n*w {
		t.Fatalf("签名区长度 %d != %d", len(b.sigs), n*w)
	}
	for i := range wantSigs {
		if b.sigs[i] != wantSigs[i] {
			t.Fatalf("签名第 %d 个字不符", i)
		}
	}
}

func normalize(v []float32) {
	var s float64
	for _, x := range v {
		s += float64(x) * float64(x)
	}
	if s == 0 {
		return
	}
	inv := float32(1 / math.Sqrt(s))
	for i := range v {
		v[i] *= inv
	}
}

func dotF32(a, b []float32) float32 {
	var s float32
	for i := range a {
		s += a[i] * b[i]
	}
	return s
}

func idOf(i int) string {
	const hex = "0123456789abcdef"
	var b [8]byte
	for k := 7; k >= 0; k-- {
		b[k] = hex[i&0xf]
		i >>= 4
	}
	return "doc-" + string(b[:])
}
