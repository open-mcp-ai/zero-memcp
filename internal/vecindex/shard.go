package vecindex

// 分片向量缓存：与记忆树同构的目录，每个目录一个文件。
//
// # 为什么不是一个大文件
//
// 旧版把全部向量写进 vectors.bin（本机实测 74,851 条 × 1024 维 = 148 MB），
// 外加一份含全部 ID 的 manifest.json（8.2 MB）。问题不在体积，在**写放大**：
// 新增一条记忆也要重写这 156 MB。日常写记忆是常态，于是每一次增量索引
// 都在做一次全量落盘。
//
// # 布局
//
//	vectors/bge-m3/manifest.json
//	vectors/bge-m3/BlackEggAI/weft@main.record/record/2026-11-29.vec
//	vectors/bge-m3/BlackEggAI/zero@main/thought/2026-11-03.vec
//
// 分片键是「项目/分支/目录」：一个 .vec 装该目录下所有切片（通常十几到
// 几百条）。于是新增一条只重写它所在目录的那一个文件（几 KB）。
//
// 为什么不是「每个切片一个文件」：那样写侧最理想，但加载要 open 七万多次
// （APFS 上 3–10 秒），把代价从写挪到了每次启动。分片是折中：写入只碰
// 一个目录，加载的文件数降两个数量级。
//
// # 一致性
//
// 每个分片自带 magic/version/dim 与条目数，单独损坏只丢一个目录——
// 单文件损坏则意味着全部重算。

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	shardMagic   = uint32(0x5a4d5653) // "ZMVS"
	shardVersion = 1
	shardExt     = ".vec"
	// rootShardName 是「切片就在项目/分支根下」时的文件名。
	// 用一个不可能出现在真实路径里的名字，避免和目录撞车。
	rootShardName = "_root"

	// shardBuckets 是每个目录内的固定分桶数。
	//
	// 只按目录切不够：实测 `weft/main.record/thought/2026-11-11` 一天就有
	// 六千多条，单独一个分片 24 MB——「新增一条只写一个分片」在那样的目录
	// 里等于重写 24 MB，跟初衷差了一个数量级。
	//
	// 桶数**固定**而不是「按条目数动态决定」：动态桶数会让路径随规模漂移
	// （从 4 桶变 5 桶时旧文件既不该留、又没法命名），而读写两侧必须对
	// 同一个 id 算出同一个文件，这是硬约束。固定 8 桶把最肥的分片压到
	// 1/8，代价是文件数 ×8（本机 160 → 1,280 个小文件），仍远小于
	// 「每条一个文件」的七万级。
	shardBuckets = 8

	// loadWorkers 是加载分片时的并发度。
	//
	// 取 8：本机 1,031 个分片，串行 5.4 秒、8 路并行约 0.7 秒；
	// 再往上受 APFS 与小文件读取的限制，收益迅速变平。
	loadWorkers = 8
)

// shardEntry 是一条记录：ID、向量、内容指纹。
type shardEntry struct {
	id  string
	vec []float32
	fp  string
}

// shardKeyFor 把块 ID 映射到分片键「项目/分支/目录」。
//
// ID 形如 project@branch:path（新语法）或 project@branch/path（旧语法）。
// 解析规则与 memory.SplitID 一致；vecindex 不能 import memory（那是上层），
// 所以这里复刻同一条规则，并由 TestShardKeyMatchesSplitID 锁住两者不漂移。
func shardKeyFor(id string) (string, bool) {
	at := strings.Index(id, "@")
	if at <= 0 {
		return "", false
	}
	project := id[:at]
	rest := id[at+1:]
	var branch, path string
	if c := strings.Index(rest, ":"); c >= 0 {
		branch, path = rest[:c], rest[c+1:]
	} else if s := strings.Index(rest, "/"); s >= 0 {
		branch, path = rest[:s], rest[s+1:]
	} else {
		branch = rest
	}
	if branch == "" {
		return "", false
	}
	dir := ""
	if path != "" {
		if i := strings.LastIndex(path, "/"); i >= 0 {
			dir = path[:i]
		}
	}
	key := project + "/" + branch
	if dir != "" {
		key += "/" + dir
	} else {
		key += "/" + rootShardName
	}
	// 目录内固定分桶：同一个 id 永远落在同一个桶里，
	// 与条目数、写入顺序、并发都无关。
	return key + "/" + strconv.Itoa(shardBucketOf(id)), true
}

// shardBucketOf 用 FNV-1a 把 id 映射到 [0, shardBuckets)。
//
// 不用 Go 的 maphash：它每个进程换一次种子，重启后分桶会整体错位，
// 增量写就会把同一个分片写到另一个文件里。分桶函数必须跨进程稳定。
func shardBucketOf(id string) int {
	var h uint32 = 2166136261
	for i := 0; i < len(id); i++ {
		h ^= uint32(id[i])
		h *= 16777619
	}
	return int(h % shardBuckets)
}

// shardFile 是分片键对应的文件路径（键里的 / 就是目录层级）。
func shardFile(root, key string) string {
	return filepath.Join(root, filepath.FromSlash(key)) + shardExt
}

// writeShard 原子写出一个分片：先写 .tmp，再 rename。
//
// 原子替换的代价只在这一个文件上，所以中途崩溃不会留下半个分片。
// 每次整片重写（一个目录通常几十条），比打补丁简单也更快。
func writeShard(path string, dim int, entries []shardEntry) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	size := 16
	for _, e := range entries {
		size += 4 + len(e.id) + dim*4 + 4 + len(e.fp)
	}
	buf := make([]byte, size)
	off := 0
	binary.LittleEndian.PutUint32(buf[off:], shardMagic)
	off += 4
	binary.LittleEndian.PutUint32(buf[off:], shardVersion)
	off += 4
	binary.LittleEndian.PutUint32(buf[off:], uint32(dim))
	off += 4
	binary.LittleEndian.PutUint32(buf[off:], uint32(len(entries)))
	off += 4
	for _, e := range entries {
		binary.LittleEndian.PutUint32(buf[off:], uint32(len(e.id)))
		off += 4
		copy(buf[off:], e.id)
		off += len(e.id)
		for d := 0; d < dim; d++ {
			var v float32
			if d < len(e.vec) {
				v = e.vec[d]
			}
			binary.LittleEndian.PutUint32(buf[off:], math.Float32bits(v))
			off += 4
		}
		binary.LittleEndian.PutUint32(buf[off:], uint32(len(e.fp)))
		off += 4
		copy(buf[off:], e.fp)
		off += len(e.fp)
	}

	// 临时名必须唯一。
	//
	// 固定成 path+".tmp" 时，两个进程内写者对同一路径并发写就会共用
	// 同一个临时文件：一方 rename 装上去的可能是两边的混合字节，而且
	// 「magic/version/dim 都对、条目错位」的分片能通过 readShard 的边界
	// 校验——静默返回错向量，比直接报错糟得多。
	tmpFile, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := tmpFile.Name()
	defer func() { _ = os.Remove(tmp) }() // rename 成功后这里是 no-op
	if _, err := tmpFile.Write(buf); err != nil {
		tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// errShardBad 表示一个分片读不了；调用方跳过该目录。
var errShardBad = fmt.Errorf("shard unreadable")

// readShard 读回一个分片。
func readShard(path string) ([]shardEntry, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(raw) < 16 {
		return nil, errShardBad
	}
	off := 0
	if binary.LittleEndian.Uint32(raw[off:]) != shardMagic {
		return nil, errShardBad
	}
	off += 4
	if binary.LittleEndian.Uint32(raw[off:]) != shardVersion {
		return nil, errShardBad
	}
	off += 4
	dim := int(binary.LittleEndian.Uint32(raw[off:]))
	off += 4
	n := int(binary.LittleEndian.Uint32(raw[off:]))
	off += 4
	if dim <= 0 || n < 0 {
		return nil, errShardBad
	}
	// n 必须在文件能容纳的范围内。
	//
	// 头部只占 16 字节，一个被写坏的 n（比如 0x0FFFFFFF）会让下一行的
	// make 直接申请上百 GB —— 那是 fatal OOM，recover 不了，而且发生在
	// 任何逐条校验之前。最小条目 = 4(idLen)+0(id)+dim*4+4(fpLen)，
	// 用最保守的下界算，不必精确。
	if minEntry := 8 + dim*4; minEntry > 0 && n > (len(raw)-16)/minEntry {
		return nil, errShardBad
	}
	entries := make([]shardEntry, 0, n)
	for i := 0; i < n; i++ {
		if off+4 > len(raw) {
			return nil, errShardBad
		}
		idLen := int(binary.LittleEndian.Uint32(raw[off:]))
		off += 4
		if idLen < 0 || off+idLen > len(raw) {
			return nil, errShardBad
		}
		id := string(raw[off : off+idLen])
		off += idLen
		if off+dim*4 > len(raw) {
			return nil, errShardBad
		}
		vec := make([]float32, dim)
		for d := 0; d < dim; d++ {
			vec[d] = math.Float32frombits(binary.LittleEndian.Uint32(raw[off:]))
			off += 4
		}
		if off+4 > len(raw) {
			return nil, errShardBad
		}
		fpLen := int(binary.LittleEndian.Uint32(raw[off:]))
		off += 4
		if fpLen < 0 || off+fpLen > len(raw) {
			return nil, errShardBad
		}
		fp := string(raw[off : off+fpLen])
		off += fpLen
		entries = append(entries, shardEntry{id: id, vec: vec, fp: fp})
	}
	return entries, nil
}

// loadShards 遍历目录读入全部分片，返回条目与分片数。
//
// 并行读：分桶之后分片数上了一千，串行 os.ReadFile 实测要 5.4 秒——
// 那点时间全花在等待上，不是在算。按路径顺序合并，保证同一份磁盘内容
// 每次加载得到同样的槽位排列（排查问题时不会「重启一次顺序就变了」）。
func loadShards(root string) ([]shardEntry, int, error) {
	var paths []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, shardExt) {
			return nil
		}
		paths = append(paths, p)
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if len(paths) == 0 {
		return nil, 0, nil
	}
	sort.Strings(paths)

	results := make([][]shardEntry, len(paths))
	sem := make(chan struct{}, loadWorkers)
	var wg sync.WaitGroup
	for i, p := range paths {
		wg.Add(1)
		go func(i int, p string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			entries, rerr := readShard(p)
			if rerr != nil {
				// 只丢这个目录，但必须留痕：静默丢弃会让「向量比文档
				// 少几个目录」变成查不出来的现象。
				warnf("vecindex: shard %s unreadable, skipped: %v", p, rerr)
				return
			}
			results[i] = entries
		}(i, p)
	}
	wg.Wait()

	shards := 0
	total := 0
	for _, e := range results {
		if e != nil {
			shards++
			total += len(e)
		}
	}
	all := make([]shardEntry, 0, total)
	for _, e := range results {
		all = append(all, e...)
	}
	return all, shards, nil
}

// shardManifest 是分片格式下的 manifest。
//
// 刻意**不**含 IDs/Prints：那两份东西正是旧格式写放大的来源。
// 分片里每条自带 id 与指纹，manifest 只留「这是谁的向量空间」+ 总量。
type shardManifest struct {
	Magic    uint32            `json:"magic"`
	Version  int               `json:"version"`
	Dim      int               `json:"dim"`
	Model    string            `json:"model"`
	ModelRev string            `json:"model_rev,omitempty"`
	ModelKey string            `json:"model_key,omitempty"`
	Count    int               `json:"count"`
	Shards   int               `json:"shards"`
	Sharded  bool              `json:"sharded"`
	Heads    map[string]string `json:"heads,omitempty"`
}

func writeShardManifest(dir string, m shardManifest) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	// 同上：唯一临时名，避免两个写者互相踩。
	f, err := os.CreateTemp(dir, "manifest.*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "manifest.json"))
}

func readShardManifest(dir string) *shardManifest {
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil
	}
	var m shardManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return &m
}

// groupByShard 把条目按分片键分组，并返回排好序的键。
func groupByShard(entries []shardEntry) (map[string][]shardEntry, []string) {
	groups := map[string][]shardEntry{}
	for _, e := range entries {
		key, ok := shardKeyFor(e.id)
		if !ok {
			continue
		}
		groups[key] = append(groups[key], e)
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		sort.Slice(groups[k], func(i, j int) bool { return groups[k][i].id < groups[k][j].id })
	}
	return groups, keys
}
