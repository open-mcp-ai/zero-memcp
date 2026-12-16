package gitstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// 工作层（dirty overlay）：干净 Git tree 之上，按目录做的一层覆盖。
//
//	历史层  objects/ + refs/    不可变、内容寻址、外部 git 工具直接可读
//	工作层    dirty/<branch>/…    每个被改过的目录一个文件，改了就落盘
//	提交    工作层折叠成 tree 对象 → 推 ref → 记折叠水位（工作层不动）
//	回收    按水位删掉「已在历史层里」的工作层文件（独立动作，见 ReapSealedWorkLayer）
//
// 为什么工作层文件的名字用「目录路径」而不是「干净 tree 对象的 SHA」：
//   - 内容寻址意味着两个不同目录若内容相同，就共享同一个 tree 对象。
//     按 SHA 命名会让它们的工作层文件撞在同一个名字上——改一个等于改两个，
//     而且完全不报错。
//   - 新建的目录在历史层没有任何对象，也就没有 SHA 可以拼名字。
//   - 路径本身是唯一可靠的名字。前面加 dirty/ 之后与 objects/ 彻底分离，
//     git gc / git fsck / 外部 clone 都看不见它，不会被误伤也不会被打包。
//
// 命名规则：目录 d 的工作层文件是 `dirty/<branch>/@<d>.dirty`，根是 `@.dirty`。
// 于是目录 "a" 是文件 `@a.dirty`，目录 "a/b" 是 `@a/b.dirty`：一个是文件
// 一个是目录，永不冲突；前缀 @ 与后缀 .dirty 都是常量，反解析唯一。
const (
	dirtyDirName  = "dirty"
	dirtyPrefix   = "@"
	dirtySuffix   = ".dirty"
	dirtyMagic    = "zmd1"
	dirtyOpSet    = 'S' // 改动/新增：这一条要覆盖历史层
	dirtyOpBase   = 'B' // 基线：从历史层复制来的原值，只为可读性与诊断
	dirtyOpDelete = 'D' // 墓碑：这一条要从历史层去掉
)

// dirtyEntry 是工作层里的一条目录项。
type dirtyEntry struct {
	Mode Mode
	SHA  string
}

// dirtyNode 是一个目录的覆盖。
//
// set/del 是**事实**：折叠时只认它们。base 是**参考**：这个目录第一次
// 被改动时，从历史层复制来的原值。为什么两者要分开：
//
//   - 「复制干净节点 → 在工作层节点上 append」是这一层的语义，所以基线
//     必须留在文件里——cat 一个工作层文件就能看出「原来是什么、改成了什么」。
//   - 但折叠绝不能按基线覆盖：从写入到提交之间，外部可能 push 或
//     直接 git commit 推进了同一个目录。以基线为准就会把别人的新内容
//     静默盖回旧内容。只认 set/del，未提及的名字永远以历史层为准，
//     这类覆盖在结构上就不可能发生。
//
// 删除必须单独记：历史层里那条还在，不记就等于没删。
type dirtyNode struct {
	set  map[string]dirtyEntry
	base map[string]dirtyEntry
	del  map[string]bool

	// disk 是「磁盘上那份内容」的镜像，用来算增量。
	//
	// nil 表示不知道磁盘上是什么（新文件、或刚被外部删掉）→ 必须整体重写。
	// 非 nil 表示文件内容恰好等价于 disk 这份状态 → 可以只 append 差量。
	//
	// 为什么需要它：工作层文件是逐行可回放的（后写覆盖先写），所以
	// 「再写一条」本来就能表达成「append 一行」。早先每写一条都要
	// 读整个文件 + 整体重写，成本随条目数线性增长——实测同目录连写
	// 3000 条，单条从 0.46ms 涨到 1.99ms，累计 O(n²)。
	// 低频提交（小时级/天级）会让工作层攒下几千条，那条曲线就是写入延迟。
	disk *dirtySnapshot
	// diskLines 是磁盘文件当前的行数，用来判断该不该压缩。
	diskLines int
	sealed    bool // 已进入历史的快照不再覆盖后续推进的 ref。
}

// dirtySnapshot 是一份「文件内容等价于什么」的判定依据。
type dirtySnapshot struct {
	set map[string]dirtyEntry
	del map[string]bool
}

func newDirtyNode() *dirtyNode {
	return &dirtyNode{
		set:  map[string]dirtyEntry{},
		base: map[string]dirtyEntry{},
		del:  map[string]bool{},
	}
}

// clone 复制一份可写的节点。
//
// 为什么要复制：节点一旦进了 dirtyCache 就是**共享**的——读路径
// （ReadPathSHA / List / DirtyChanges / 折叠）会直接遍历 n.set 和
// n.del，而它们只持有全局读闸门。写路径虽然还拿了「按目录令牌」，
// 但那个令牌只在写者之间互斥，挡不住读者。
//
// 于是「读者一边 range、写者一边 insert」就成了必然：Go 的 map
// 对这种并发是运行时直接杀进程（concurrent map iteration and map
// write），不是返回错误。实测 -race 稳定复现两处。
//
// 修法沿用本仓库别处（vecindex / semantic）的同一形状：
// **已发布的节点不可变**。写者复制 → 改副本 → 落盘 → 把副本发布出去。
//
// 只复制会被改的两张表。base 和 disk 在发布之后不再变动
// （base 只在 startDirtyNode / decode 里写，disk 每次都是新快照），
// 所以可以共享——省掉一次几千条的拷贝。
func (n *dirtyNode) clone() *dirtyNode {
	c := &dirtyNode{
		set:       make(map[string]dirtyEntry, len(n.set)+1),
		del:       make(map[string]bool, len(n.del)+1),
		base:      n.base,
		disk:      n.disk,
		diskLines: n.diskLines,
	}
	for k, v := range n.set {
		c.set[k] = v
	}
	for k := range n.del {
		c.del[k] = true
	}
	return c
}

// markPersisted 记下「磁盘上现在等价于当前状态」。
func (n *dirtyNode) markPersisted(lines int) {
	snap := &dirtySnapshot{
		set: make(map[string]dirtyEntry, len(n.set)),
		del: make(map[string]bool, len(n.del)),
	}
	for k, v := range n.set {
		snap.set[k] = v
	}
	for k := range n.del {
		snap.del[k] = true
	}
	n.disk = snap
	n.diskLines = lines
}

// deltaFromDisk 返回「从 disk 状态变到当前状态」需要追加的日志行。
//
// 只增不减：磁盘上已有的内容不会被撤销，所以增量永远是「再写一条覆盖」
// 或「再加一条墓碑」（回放时后写的赢）。这正是 append-only 的关键。
func (n *dirtyNode) deltaFromDisk() []dirtyOp {
	if n.disk == nil {
		return nil
	}
	var ops []dirtyOp
	for name, e := range n.set {
		if old, ok := n.disk.set[name]; ok && old == e {
			continue
		}
		ops = append(ops, dirtyOp{kind: dirtyOpSet, name: name, entry: e})
	}
	for name := range n.del {
		if n.disk.del[name] {
			continue
		}
		// 发布一条墓碑，同时撤掉磁盘上那条 set 的效果（回放顺序保证）。
		ops = append(ops, dirtyOp{kind: dirtyOpDelete, name: name})
	}
	// 顺序必须确定：同一份状态每次算出的增量一致，便于测试与排查。
	sort.Slice(ops, func(i, j int) bool {
		if ops[i].kind != ops[j].kind {
			return ops[i].kind < ops[j].kind
		}
		return ops[i].name < ops[j].name
	})
	return ops
}

// dirtyOp 是一条待追加的日志操作。
type dirtyOp struct {
	kind  byte
	name  string
	entry dirtyEntry
}

// encodeOps 把操作编码成日志行（与 decodeDirtyNode 的格式完全一致）。
func encodeOps(ops []dirtyOp) []byte {
	var b strings.Builder
	for _, op := range ops {
		switch op.kind {
		case dirtyOpDelete:
			fmt.Fprintf(&b, "%c\t%s\n", dirtyOpDelete, op.name)
		default:
			fmt.Fprintf(&b, "%c\t%s\t%s\t%s\n",
				dirtyOpSet, op.entry.Mode, op.entry.SHA, op.name)
		}
	}
	return []byte(b.String())
}

// count 是这个目录里**待折叠的改动数**（不含基线）。
func (n *dirtyNode) count() int { return len(n.set) + len(n.del) }

// dirtyDirPath 返回某分支的工作层根目录。
func (r *Repo) dirtyDirPath(ref string) string {
	return filepath.Join(r.Path, dirtyDirName, normalizeRef(ref))
}

// dirtyFilePath 返回某分支某目录的工作层文件路径。dir 是树内斜杠路径，根为 ""。
func (r *Repo) dirtyFilePath(ref, dir string) string {
	dir = strings.Trim(dir, "/")
	name := dirtyPrefix + dir + dirtySuffix
	return filepath.Join(r.dirtyDirPath(ref), filepath.FromSlash(name))
}

// dirtyDirFromFile 把工作层文件名反解析成树内目录路径。
func dirtyDirFromFile(rel string) (string, bool) {
	rel = filepath.ToSlash(rel)
	if !strings.HasPrefix(rel, dirtyPrefix) || !strings.HasSuffix(rel, dirtySuffix) {
		return "", false
	}
	body := strings.TrimSuffix(strings.TrimPrefix(rel, dirtyPrefix), dirtySuffix)
	return strings.TrimPrefix(body, "/"), true
}

// encodeDirtyNode 序列化成文本。可 cat、可 diff，出问题直接看文件就知道。
func encodeDirtyNode(n *dirtyNode) ([]byte, error) {
	var b strings.Builder
	b.WriteString(dirtyMagic + "\n")
	for _, line := range encodeEntries(dirtyOpSet, n.set) {
		b.WriteString(line)
	}
	for _, line := range encodeEntries(dirtyOpBase, n.base) {
		b.WriteString(line)
	}
	var dels []string
	for name := range n.del {
		dels = append(dels, name)
	}
	sort.Strings(dels)
	for _, name := range dels {
		if strings.ContainsAny(name, "\t\n") {
			return nil, fmt.Errorf("dirty layer entry name contains a tab or newline: %q", name)
		}
		fmt.Fprintf(&b, "%c\t%s\n", dirtyOpDelete, name)
	}
	return []byte(b.String()), nil
}

// encodeEntries 把一组条目排好序输出。
func encodeEntries(op byte, m map[string]dirtyEntry) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]string, 0, len(names))
	for _, name := range names {
		e := m[name]
		out = append(out, fmt.Sprintf("%c\t%s\t%s\t%s\n", op, string(e.Mode), e.SHA, name))
	}
	return out
}

// decodeDirtyNode 解析工作层文件。
//
// 语义降级之后（put 只承诺「已投递」，不承诺落盘）工作层文件可能是半截的：
// 没有 fsync 就没有「要么完整、要么没有」的保证。所以这里遇到坏行
// **跳过而不是报错**——半截行最多丢掉一条改动，而报错会让整棵分支的
// 工作层不可读，症状从「少一条记忆」变成「这个仓库打不开」。
func decodeDirtyNode(data []byte) *dirtyNode {
	n := newDirtyNode()
	header, data, ok := bytes.Cut(data, []byte{'\n'})
	if !ok || strings.TrimSpace(string(header)) != dirtyMagic {
		return n
	}
	for len(data) > 0 {
		raw, rest, complete := bytes.Cut(data, []byte{'\n'})
		if !complete {
			break
		} // 未换行的尾部可能只是名字的前缀。
		data = rest
		line := strings.TrimSuffix(string(raw), "\r")
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 2 || len(fields[0]) != 1 {
			continue
		}
		switch fields[0][0] {
		case dirtyOpDelete:
			if len(fields) != 2 || !validTreeName(fields[1]) {
				continue
			}
			n.del[fields[1]] = true
			delete(n.set, fields[1])
			delete(n.base, fields[1])
		case dirtyOpSet, dirtyOpBase:
			if len(fields) != 4 {
				continue
			}
			mode, sha, name := Mode(fields[1]), fields[2], fields[3]
			if !validTreeName(name) || !validTreeMode(string(mode)) || validSHA(sha) != nil || sha == zeroOID || (fields[0][0] == dirtyOpSet && mode != ModeContent && mode != ModeRule) {
				continue
			}
			e := dirtyEntry{Mode: mode, SHA: sha}
			if fields[0][0] == dirtyOpSet {
				n.set[name] = e
				delete(n.del, name)
				continue
			}
			n.base[name] = e
		}
	}
	return n
}

// loadDirtyNode 返回不可变快照，写入前必须 clone。
func (r *Repo) loadDirtyNode(ref, dir string) (*dirtyNode, error) {
	n, err := r.loadDirtySnapshot(ref, dir, nil)
	if n != nil && n.sealed {
		return nil, nil
	}
	return n, err
}

// readDirtyFileWithRetry 读工作层文件，Windows 上撞到共享冲突时短暂重试。
//
// 为什么需要：Commit 拿的是分支提交令牌 + 工作层读闸门，两者都不排斥
// 单目录写者（写者走 lockDirtyFile 的目录令牌）。Windows 上 os.ReadFile
// 打开的句柄不允许写者同时 rename/append，撞上就是 ERROR_SHARING_VIOLATION
// ——读侧立刻失败会把一次正常提交变成丢掉整条写者队列。冲突是微秒级的，
// 重试几次就过去了。
func (r *Repo) readDirtyFileWithRetry(path string) ([]byte, error) {
	var lastErr error
	for i := 0; i < 8; i++ {
		data, err := r.FS().ReadFile(path)
		if err == nil {
			return data, nil
		}
		if !isTransientReadErr(err) {
			return nil, err
		}
		lastErr = err
		time.Sleep(time.Duration(i+1) * time.Millisecond)
	}
	return nil, lastErr
}

// 目录扫描共享一份水位，避免反复解析整张表。
func (r *Repo) loadDirtySnapshot(ref, dir string, seal *sealRecord) (*dirtyNode, error) {
	key := normalizeRef(ref) + "\x00" + dir
	if v, ok := r.dirtyCache.Load(key); ok {
		return v.(*dirtyNode), nil
	}
	data, err := r.readDirtyFileWithRetry(r.dirtyFilePath(ref, dir))
	if err != nil {
		if isNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	n := decodeDirtyNode(data)
	if seal == nil {
		rec, _ := r.readSeal(ref)
		seal = &rec
	}
	if want := seal.Files[r.sealKey(ref, dir)]; want != "" {
		n.sealed = hashBytes(data) == want
	}
	// 坏头或截断尾行不能追加，否则下一条操作也无法回放。
	header, _, ok := bytes.Cut(data, []byte{'\n'})
	if ok && strings.TrimSpace(string(header)) == dirtyMagic && data[len(data)-1] == '\n' {
		n.markPersisted(bytes.Count(data, []byte{'\n'}))
	}
	// LoadOrStore 而不是 Store：并发下可能有人已经发布了更新的版本
	// （写者复制-改-发布的窗口里）。用旧值盖上去等于把刚写的改动丢掉，
	// 而磁盘上已经有了——内存与磁盘从此不一致，直到重启。
	actual, _ := r.dirtyCache.LoadOrStore(key, n)
	return actual.(*dirtyNode), nil
}

// saveDirtyNode 写一个目录的工作层覆盖。
//
// 临时文件 + rename，不 fsync：put 的承诺是「已投递」，不是「已落盘」。
// rename 保证读者永远只看到完整的旧版或完整的新版；掉电最多退回上一版，
// 那正是那条承诺允许的后果。
// saveDirtyNode 把目录覆盖落盘。
//
// 两条路径：
//   - **增量追加**：磁盘状态已知且代价更低时，只 append 变化的行。
//     工作层文件格式天然支持这个——逐行回放，后写的覆盖先写的。
//   - **整体重写**：磁盘状态未知（新文件、被外部删改），
//     或日志已经太长（压缩回「每名字一条」）。
//
// 为什么增量很重要：提交是低频的（小时/天级），工作层会攒下几千条。
// 整体重写是 O(条目数)，累计就是 O(n²)——实测同目录 3000 条，
// 单条写入成本从 0.46ms 涨到 1.99ms。
func (r *Repo) saveDirtyNode(ref, dir string, n *dirtyNode) error {
	err := r.saveDirtyNodeLocked(ref, dir, n)
	// 发布：把这份不可变节点换进缓存。
	//
	// 无论写盘成功与否都要发布——在内存里，这条改动**已经发生**了
	// （blob 已写、调用方会看到它）。写盘失败由调用方重试，
	// 而不是让缓存倒退回去，那会让「刚写完就能读到」变成时有时无。
	if err != nil {
		n.disk = nil
	} // append 可能只写了半行，重试须整体重写。
	if n.count() > 0 {
		r.putDirtyNode(ref, dir, n)
	}
	return err
}

func (r *Repo) saveDirtyNodeLocked(ref, dir string, n *dirtyNode) error {
	if n.count() == 0 {
		return r.deleteDirtyNode(ref, dir)
	}
	path := r.dirtyFilePath(ref, dir)
	if err := r.FS().MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}

	// 增量路径：只有「磁盘状态已知」才走。
	if n.disk != nil {
		ops := n.deltaFromDisk()
		if len(ops) > 0 {
			// 压缩阈值：日志行数超过活跃条目数的 3 倍且过千，就整体重写。
			// 不压缩的话，反复改同一个名字会把日志撑成无限长。
			active := n.count()
			if n.diskLines+len(ops) <= 1000 || n.diskLines+len(ops) <= active*3 {
				if err := r.FS().Append(path, encodeOps(ops), 0o600); err == nil {
					n.markPersisted(n.diskLines + len(ops))
					r.markDirtyForSync(path)
					return nil
				}
				// append 失败就退回整体重写：宁可慢，不能丢。
			}
		} else if n.diskLines <= n.count()*3 {
			// 内容没变，且日志不长：什么都不用做。
			return nil
		}
	}

	data, err := encodeDirtyNode(n)
	if err != nil {
		return err
	}
	// 整体重写用原子 rename：崩溃时要么是旧文件、要么是新文件，
	// 不会读到半个。fsync 同样交给批量刷盘。
	if err := r.FS().WriteAtomic(path, data, 0o600); err != nil {
		return err
	}
	n.markPersisted(bytes.Count(data, []byte{'\n'}))
	r.markDirtyForSync(path)
	return nil
}

// putDirtyNode 把节点放回缓存（写路径用过之后调）。
func (r *Repo) putDirtyNode(ref, dir string, n *dirtyNode) {
	r.dirtyCache.Store(normalizeRef(ref)+"\x00"+dir, n)
}

// dropDirtyCache 清掉某条分支的全部缓存节点（提交清空工作层后必须调）。
func (r *Repo) dropDirtyCache(ref string) {
	prefix := normalizeRef(ref) + "\x00"
	var keys []any
	r.dirtyCache.Range(func(k, _ any) bool {
		if s, ok := k.(string); ok && len(s) >= len(prefix) && s[:len(prefix)] == prefix {
			keys = append(keys, k)
		}
		return true
	})
	for _, k := range keys {
		r.dirtyCache.Delete(k)
	}
}

// deleteDirtyNode 删一个目录的工作层覆盖。不存在不算错。
func (r *Repo) deleteDirtyNode(ref, dir string) error {
	r.dirtyCache.Delete(normalizeRef(ref) + "\x00" + dir)
	if err := r.FS().Remove(r.dirtyFilePath(ref, dir)); err != nil && !isNotExist(err) {
		return err
	}
	return nil
}

// listDirtyDirs 列出某分支所有**有待折叠改动**的目录（含根 ""），按深度升序。
//
// 只写了基线、没有实际改动的目录不算——那种文件是中间态，折叠它等于
// 把历史层原地抄一遍。
// listDirtyNodes 扫出工作层里**非空**的目录及其节点。
//
// 这是所有「读工作层」路径的唯一入口。返回节点而不只是目录名：每个
// 调用方接下来都要用节点（列条目、算墓碑、折叠、计数），早先它们
// 各自再 loadDirtyNode 一遍，同一批目录被读两三次。
func (r *Repo) listDirtyNodes(ref string) (map[string]*dirtyNode, error) {
	root := r.dirtyDirPath(ref)
	out := map[string]*dirtyNode{}
	seal, _ := r.readSeal(ref)
	err := r.FS().WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if isNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return nil
		}
		dir, ok := dirtyDirFromFile(rel)
		if !ok {
			return nil
		}
		n, lerr := r.loadDirtySnapshot(ref, dir, &seal)
		if lerr != nil {
			return lerr
		}
		if n == nil || n.count() == 0 {
			return nil
		}
		out[dir] = n
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// sortedDirNames 把目录→节点映射压成有序的目录名，按深度升序。
func sortedDirNames(nodes map[string]*dirtyNode) []string {
	if len(nodes) == 0 {
		return nil
	}
	out := make([]string, 0, len(nodes))
	for dir := range nodes {
		out = append(out, dir)
	}
	sortDirtyDirs(out)
	return out
}

// unsealedNodes 返回**还没折叠**的目录及其节点。
//
// 这是「有没有东西等着提交」的唯一判据。折叠之后工作层文件仍然在
// （书签不消费主体），所以「工作层非空」不再等于「有未提交改动」——
// 差别全在这里：文件内容与水位一致 ⇒ 它的内容已经在 base 提交里了。
//
// 返回节点而不只是目录名，是因为每个调用方都要节点（计数、折叠、列清单）。
// 早先它们各自再 loadDirtyNode 一遍，同一批目录被扫两三次。
func (r *Repo) unsealedNodes(ref string) (map[string]*dirtyNode, error) {
	nodes, err := r.listDirtyNodes(ref)
	if err != nil || len(nodes) == 0 {
		return nil, err
	}
	for dir := range nodes {
		if r.isSealedOnDisk(ref, dir) {
			delete(nodes, dir)
		}
	}
	if len(nodes) == 0 {
		return nil, nil
	}
	return nodes, nil
}

// isSealedOnDisk 按当前水位与盘上工作层文件判断该目录是否已折叠。
//
// 不能只看缓存节点上的 sealed 标记：同一数据目录可能被另一个 Repo
// 实例提交并写水位（服务端自己持有一个、调用方又 Open 了一个），
// 缓存里的 bool 看不见那次变化，Pending() 会永远报 1。
func (r *Repo) isSealedOnDisk(ref, dir string) bool {
	rec, err := r.readSeal(ref)
	if err != nil {
		return false
	}
	want := rec.Files[r.sealKey(ref, dir)]
	if want == "" {
		return false
	}
	raw, err := r.readDirtyFileWithRetry(r.dirtyFilePath(ref, dir))
	if err != nil {
		return false
	}
	return hashBytes(raw) == want
}

// unsealedDirs 是 unsealedNodes 的目录名视图（按深度升序）。
func (r *Repo) unsealedDirs(ref string) ([]string, error) {
	nodes, err := r.unsealedNodes(ref)
	return sortedDirNames(nodes), err
}

// sortDirtyDirs 按深度升序排（浅的在前）。
func sortDirtyDirs(dirs []string) {
	sort.Slice(dirs, func(i, j int) bool {
		di, dj := strings.Count(dirs[i], "/"), strings.Count(dirs[j], "/")
		if di != dj {
			return di < dj
		}
		return dirs[i] < dirs[j]
	})
}

// clearDirtyRef 删掉某分支的整个工作层（含水位）。
//
// 现在只有「世界被换掉了」的动作才用它：fork 复制完、archive 收分支。
// commit 不再调用它——书签不消费主体。
func (r *Repo) clearDirtyRef(ref string) error {
	defer r.dropDirtyCache(ref)
	if err := r.FS().RemoveAll(r.dirtyDirPath(ref)); err != nil {
		return fmt.Errorf("clean up dirty layer: %w", err)
	}
	return nil
}

// workLayerBranches 列出 dirty/ 下存在的分支目录名。
//
// 分支的**存在**与「有没有待提交改动」是两件事：commit 之后工作层文件
// 仍然在，所以任何以「目录存在」为判据的地方都必须再问一次水位。
func (r *Repo) workLayerBranches() ([]string, error) {
	root := filepath.Join(r.Path, dirtyDirName)
	seen := map[string]bool{}
	err := r.FS().WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			if isNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if branch, ok := strings.CutSuffix(rel, "/"+sealFileName); ok {
			seen[branch] = true
		} else if branch, _, ok := strings.Cut(rel, "/"+dirtyPrefix); ok && strings.HasSuffix(rel, dirtySuffix) {
			seen[branch] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out, nil
}

// unsealedRefs 列出**还有未折叠改动**的分支。
//
// 与「工作层目录存在」的区别是书签语义的核心：commit 之后工作层文件仍然
// 在，但它们的内容已经在历史层里（水位认得出），不该再被当成「待提交」——
// 否则归档掉的分支会靠一份已折叠的工作层文件复活，而 Pending 永远不为零。
func (r *Repo) unsealedRefs() ([]string, error) {
	branches, err := r.workLayerBranches()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(branches))
	for _, name := range branches {
		nodes, derr := r.unsealedNodes(name)
		if derr != nil || len(nodes) > 0 {
			// 读失败时保守地算它有待提交：漏报会让改动永远不被折叠。
			out = append(out, name)
		}
	}
	return out, nil
}

// lockDirtyFile 取得某个工作层目录的文件级令牌。
func (r *Repo) lockDirtyFile(ref, dir string) (func(), error) {
	leave, err := r.reap.enter()
	if err != nil {
		return nil, err
	}
	unlock, err := r.Locker().LockNode(ref, dir)
	if err != nil {
		leave()
		return nil, err
	}
	return func() { unlock(); leave() }, nil
}

// startDirtyNode 新建一个目录的覆盖，并把历史层的原值记成基线。
func startDirtyNode(clean []treeItem) *dirtyNode {
	n := newDirtyNode()
	for _, it := range clean {
		n.base[it.name] = dirtyEntry{Mode: Mode(it.mode), SHA: it.sha}
	}
	return n
}

// applyDirty 把待折叠改动叠到干净条目上：set 覆盖同名项，del 移除。
//
// 基线不参与——它是参考，不是意图。
func applyDirty(items []treeItem, n *dirtyNode) []treeItem {
	if n == nil {
		return items
	}
	byName := make(map[string]treeItem, len(items)+len(n.set))
	for _, it := range items {
		byName[it.name] = it
	}
	for name, e := range n.set {
		byName[name] = treeItem{mode: string(e.Mode), name: name, sha: e.SHA}
	}
	for name := range n.del {
		delete(byName, name)
	}
	out := make([]treeItem, 0, len(byName))
	for _, it := range byName {
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}

// cleanItemsAt 从给定根树里读出某个目录的条目。路径不存在时返回空。
func (r *Repo) cleanItemsAt(rootTree, dir string) ([]treeItem, error) {
	sha, err := treeAtSHA(r, rootTree, dir)
	if err != nil {
		return nil, err
	}
	if sha == "" {
		return nil, nil
	}
	return r.treeItems(sha)
}

// DirtyChange 是一条未提交的改动。
type DirtyChange struct {
	// Path 是树内路径（相对树根，用 / 分隔）。
	Path string
	// Deleted 为真表示这是一条墓碑（提交后该路径消失）。
	Deleted bool
	// Mode 与 SHA 只在 Deleted 为假时有意义。
	Mode Mode
	SHA  string
}

// DirtyChanges 返回某分支全部未提交改动的清单，按路径排序。
//
// 为什么需要它：Pending() 只给条数。调用方要「把这批改动归纳成什么」
// 就必须先知道是哪些文件——没有清单就只能全量重读或者猜。
//
// 它不认识任何业务概念：不知道谁是人格层、谁是流水、哪条该被归纳。
// 归纳的策略归调用方，这里只回答「哪些路径还没进 commit」。
func (r *Repo) DirtyChanges(ref string) ([]DirtyChange, error) {
	normRef := normalizeRef(ref)
	if err := r.syncDirtyWriter(); err != nil {
		return nil, err
	}

	leave, err := r.beginWorkLayerRead()
	if err != nil {
		return nil, err
	}
	defer leave()
	return r.dirtyChanges(normRef)
}

func (r *Repo) dirtyChanges(normRef string) ([]DirtyChange, error) {
	nodes, err := r.unsealedNodes(normRef)
	if err != nil {
		return nil, err
	}
	var out []DirtyChange
	for dir, n := range nodes {
		prefix := ""
		if dir != "" {
			prefix = dir + "/"
		}
		for name, e := range n.set {
			out = append(out, DirtyChange{
				Path:    prefix + name,
				Mode:    e.Mode,
				SHA:     e.SHA,
				Deleted: false,
			})
		}
		for name := range n.del {
			out = append(out, DirtyChange{Path: prefix + name, Deleted: true})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// ── 折叠水位：书签不消费工作层 ────────────────────────────────
//
// 迁移前的语义是「折叠 = 搬进历史层 + 删掉工作层」（Commit 第 ⑤ 步
// clearDirtyRef）。那套语义让读者必须和写者互斥——因为文件会在读者
// 眼皮底下消失——于是有了 rwGate 那个没有上界的读写闸。
//
// 现在的语义是 checkpoint：commit 给工作层拍一张照（写 commit、
// 推 ref），再记一份**折叠水位**：哪些文件、当时的内容哈希。
// 工作层一个字节都不动。
//
//	工作层   dirty/<branch>/@<dir>.dirty      主体，随时可写
//	水位     dirty/<branch>/.sealed.json      {"base":"<commit>","files":{"<rel>":"<sha256>"}}
//
// 回收（reap）是独立动作，按预算触发，只删「内容与水位一致」的文件——
// 也就是**保证已经在 base 里**的那些。内容变过的文件哈希不匹配，
// 留着等下一次折叠，所以回收永远不会丢写。
//
// 这同时解决三件事：
//   - 读者不再需要等写者（没有「文件正在消失」的时刻，除了回收；
//     而回收只删已在历史层的内容，读者读到的旧 base 是过去某个合法状态）；
//   - 崩溃恢复变简单（ref 前进但文件还在是**正常态**，不再是需要清掉的残留）；
//   - 「工作层是主体」在磁盘上成立，而不只是文档里的说法。

const sealFileName = ".sealed.json"

// sealRecord 是一次折叠的水位：折到哪个提交、折的时候各文件是什么内容。
type sealRecord struct {
	Base  string            `json:"base"`
	Files map[string]string `json:"files"`
}

// sealPath 返回某分支的水位文件路径。
func (r *Repo) sealPath(ref string) string {
	return filepath.Join(r.dirtyDirPath(ref), sealFileName)
}

// sealKey 是水位表里的键：工作层文件相对 dirty/<branch>/ 的路径。
//
// 读侧（判断「折没折过」）与写侧（记「折了什么」）必须用同一个键，
// 所以它只有这一份实现。
func (r *Repo) sealKey(ref, dir string) string {
	rel, err := filepath.Rel(r.dirtyDirPath(ref), r.dirtyFilePath(ref, dir))
	if err != nil {
		return ""
	}
	return filepath.ToSlash(rel)
}

// workLayerFile 读一个工作层文件，并判断它是否已经被折叠。
//
// 「已折叠」= 盘上这份内容与水位记的哈希一致 = 它的内容就在 base 提交里。
// 读侧与回收共用这一份判断：各写一遍迟早会对同一个文件给出不同答案，
// 而那种分歧的症状是「读得到但被回收掉」或「读不到但没被回收」。
// raw 为 nil 表示文件不在盘上。
func (r *Repo) workLayerFile(root, rel, want string) (raw []byte, sealed bool) {
	raw, err := r.FS().ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return nil, false
	}
	if want == "" {
		return raw, false // 水位里没有这个文件：从来没折过
	}
	return raw, hashBytes(raw) == want
}

// readSeal 读水位。文件不存在返回空记录（还没折叠过）。
func (r *Repo) readSeal(ref string) (sealRecord, error) {
	var rec sealRecord
	raw, err := r.FS().ReadFile(r.sealPath(ref))
	if err != nil {
		if isNotExist(err) {
			return rec, nil
		}
		return rec, err
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		// 水位坏了不是数据坏了：丢掉它只会让回收不发生，工作层照旧可读。
		return sealRecord{}, nil
	}
	if rec.Files == nil {
		rec.Files = map[string]string{}
	}
	return rec, nil
}

// writeSeal 落一次水位。原子替换：读到的要么是上一版、要么是这一版。
func (r *Repo) writeSeal(ref string, rec sealRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	path := r.sealPath(ref)
	if err := r.FS().MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	return r.FS().WriteAtomic(path, append(raw, '\n'), 0o600)
}

// hashBytes 是水位用的内容指纹。用它而不是 mtime：mtime 粒度粗、
// 会被工具重置，而内容哈希与「折进去的是不是现在这份」是同一件事。
func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// sameWorkLayer 判断两份节点在折叠语义上是否等价（只看 set/del 事实）。
func sameWorkLayer(a, b *dirtyNode) bool {
	if a == nil || b == nil {
		return a == b
	}
	if len(a.set) != len(b.set) || len(a.del) != len(b.del) {
		return false
	}
	for k, v := range a.set {
		w, ok := b.set[k]
		if !ok || w.SHA != v.SHA || w.Mode != v.Mode {
			return false
		}
	}
	for k := range a.del {
		if !b.del[k] {
			return false
		}
	}
	return true
}

// sealFolded 记录「这一次折叠消费了哪些文件、盘上当时是什么内容」。
//
// folded 是折叠时用到的节点（dir → 节点）。落水位前**重新读一次盘**并比对：
// 折叠期间可能又有人 append 了（工作层是追加日志），那种文件不能标水位——
// 它的新内容还没进 base，标了就会被回收掉，等于丢写。
func (r *Repo) sealFolded(ref, baseCommit string, folded map[string]*dirtyNode) error {
	prev, _ := r.readSeal(ref)
	files := make(map[string]string, len(prev.Files)+len(folded))
	for rel, h := range prev.Files {
		files[rel] = h // 上一轮折过、这一轮没动的，水位保持不变
	}
	// 这一轮动过的目录，先撤掉旧水位：base 已经前进了，旧哈希不再对应
	// base 里的内容。撤掉只会让它们被当成「待折叠」（多折一次），
	// 而留着可能让「内容恰好回到旧哈希」的文件被误判成已折叠。
	for dir := range folded {
		delete(files, r.sealKey(ref, dir))
	}
	for dir, used := range folded {
		key := r.sealKey(ref, dir)
		if key == "" {
			continue
		}
		raw, err := r.FS().ReadFile(r.dirtyFilePath(ref, dir))
		if err != nil {
			continue // 文件没了：没有可标水位的
		}
		if !sameWorkLayer(used, decodeDirtyNode(raw)) {
			continue // 折叠期间又变了：留给下一次
		}
		files[key] = hashBytes(raw)
	}
	if len(files) == 0 {
		// 没有任何文件能标水位：留着上一版会让它自称折到了某个
		// 早已不是 tip 的提交，删掉更诚实（代价只是下次多折一次）。
		if err := r.FS().Remove(r.sealPath(ref)); err != nil && !isNotExist(err) {
			return err
		}
		return nil
	}
	if err := r.writeSeal(ref, sealRecord{Base: baseCommit, Files: files}); err != nil {
		return err
	}
	// 只替换本次折叠实际用过的版本，不覆盖并发发布的新节点。
	for dir, n := range folded {
		if files[r.sealKey(ref, dir)] != "" {
			sealed := *n
			sealed.sealed = true
			r.dirtyCache.CompareAndSwap(normalizeRef(ref)+"\x00"+dir, n, &sealed)
		}
	}
	return nil
}

// ReapSealedWorkLayer 回收已折叠的工作层文件。
//
// 只删「内容与水位一致」的那些：它们的内容已经在 base 提交里，
// 删掉不改变任何读取结果。内容变过（折叠后又写过）的文件保留，
// 那才是真正待提交的部分。
//
// 与迁移前的 clearDirtyRef 的根本差别：那是一次 RemoveAll（分支级、
// 与 commit 同步、必须独占），这是按文件、按哈希、可以随时被打断的清理。
func (r *Repo) ReapSealedWorkLayer() (int, error) {
	release, ok := r.reap.beginReap()
	if !ok {
		// 有读者在飞，或另一个回收已经在跑：本轮跳过。
		// 回收可以推迟，读者不能——这正是这把门与旧 rwGate 的分界线。
		return 0, nil
	}
	defer release()

	branches, err := r.workLayerBranches()
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, ref := range branches {
		rec, serr := r.readSeal(ref)
		if serr != nil || len(rec.Files) == 0 {
			continue
		}
		n, rerr := r.reapBranch(ref, rec)
		removed += n
		if n > 0 {
			r.dropDirtyCache(ref)
		}
		if rerr != nil {
			return removed, rerr
		}
	}
	return removed, nil
}

func (r *Repo) reapBranch(ref string, rec sealRecord) (int, error) {
	root := r.dirtyDirPath(ref)
	removed := 0
	left := map[string]string{}
	vacated := map[string]bool{}
	for rel, want := range rec.Files {
		raw, sealed := r.workLayerFile(root, rel, want)
		if raw == nil {
			continue // 已经不在了：水位里这条也没意义了
		}
		if !sealed {
			left[rel] = want // 折叠后又改过：留给下一次折叠
			continue
		}
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := r.FS().Remove(path); err != nil && !isNotExist(err) {
			return removed, err
		}
		removed++
		vacated[filepath.Dir(path)] = true
	}
	// 同一目录下删掉多个文件时只扫一次（而不是每个文件都自底向上走一遍）。
	for dir := range vacated {
		_ = r.pruneEmptyDirs(ref, dir)
	}
	if removed == 0 {
		return 0, nil
	}
	// 水位缩到剩下的那些；全空了就把水位文件也删掉。
	if len(left) == 0 {
		if err := r.FS().Remove(r.sealPath(ref)); err != nil && !isNotExist(err) {
			return removed, err
		}
		return removed, nil
	}
	return removed, r.writeSeal(ref, sealRecord{Base: rec.Base, Files: left})
}

// pruneEmptyDirs 自底向上删空目录，止于工作层根（root 本身保留）。
func (r *Repo) pruneEmptyDirs(ref, dir string) error {
	root := r.dirtyDirPath(ref)
	for {
		if dir == root || dir == filepath.Dir(dir) || !strings.HasPrefix(dir, root) {
			return nil
		}
		items, err := r.FS().ReadDir(dir)
		if err != nil || len(items) > 0 {
			return nil
		}
		if err := r.FS().Remove(dir); err != nil {
			return nil // 删不掉不是错误：下次回收再来
		}
		dir = filepath.Dir(dir)
	}
}

// WorkLayerSealed 报告某分支的水位（供 status 与测试查看）。
func (r *Repo) WorkLayerSealed(ref string) (base string, files int) {
	rec, err := r.readSeal(normalizeRef(ref))
	if err != nil {
		return "", 0
	}
	return rec.Base, len(rec.Files)
}

// reapGate 保护「回收删文件」与「读者读文件」不重叠。
//
// 它**不是**原来那把 rwGate：那把的语义是「折叠独占，读者共享」，
// 而折叠路径上全是磁盘 I/O，等待没有上界——写者一卡，所有读跟着卡。
//
// 这里的语义窄得多：
//   - 只有回收（ReapSealedWorkLayer）需要独占，它删的都是**已在历史层里**
//     的文件，正常一轮几毫秒；
//   - 读者只在「正好撞上回收」时等，等待有上界（reapGateTimeout）；
//   - 回收等不到安静窗口就**放弃本轮**，下一秒再来——回收可以推迟，读者不能。
//
// 为什么仍然需要一个窗口：读者读到的工作层节点与它读到的 base 必须来自
// 同一时刻。回收删掉一个文件后，读者若还拿着 fold 之前的 base，就会
// 看到「这个目录什么都没改」而实际内容已经前进了——一次静默的旧读。
type reapGate struct {
	inflight atomic.Int64
	reaping  atomic.Bool
}

// reapGateTimeout 是读写者撞上回收时的等待上界。
const reapGateTimeout = 2 * time.Second

// enter 登记一次工作层读取。返回的 release 必须调用。
func (g *reapGate) enter() (func(), error) {
	deadline := time.Now().Add(reapGateTimeout)
	for {
		if !g.reaping.Load() {
			g.inflight.Add(1)
			// 二次检查：与 beginReap 的窗口握手。
			// 先 Add 再确认「回收没开始」，回收侧则先置位再确认「没有在飞读者」，
			// 两边各让一步，中间那个瞬间一定有一方看得见另一方。
			if !g.reaping.Load() {
				return func() { g.inflight.Add(-1) }, nil
			}
			g.inflight.Add(-1)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("work layer: 回收正在进行，等待超过 %v", reapGateTimeout)
		}
		time.Sleep(500 * time.Microsecond)
	}
}

// beginReap 尝试独占删除窗口。拿不到就返回 false（本轮不回收）。
func (g *reapGate) beginReap() (func(), bool) {
	if !g.reaping.CompareAndSwap(false, true) {
		return nil, false
	}
	// 回收是可选操作，已有读写者时让路，避免嵌套读和写队列互等。
	if g.inflight.Load() != 0 {
		g.reaping.Store(false)
		return nil, false
	}
	return func() { g.reaping.Store(false) }, true
}

// beginWorkLayerRead 是读侧的入口。err 只在撞上长时间回收时出现。
func (r *Repo) beginWorkLayerRead() (func(), error) {
	return r.reap.enter()
}
