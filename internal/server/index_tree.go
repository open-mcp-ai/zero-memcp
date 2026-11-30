package server

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/gitstore"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
	"github.com/open-mcp-ai/zero-memcp/internal/vecindex"
)

// indexTreeBranch 是存放「索引结果清单」的专用分支。
//
// 为什么单开分支，而不是写进主记录的 blob 里：
//
//	① 主记录内容必须与模型无关。把 model_name 塞进记忆正文，换一次模型
//	   等于 38,000 个 blob 全部变脸，同步时立刻判定为全库冲突。
//	② 单开一条 tree，主历史依然干干净净；而当你要排错时——「这条切片
//	   到底是用哪版权重、哪天算出来的、指纹是什么」——这棵树里有全部
//	   答案，且自带 diff，不需自造一套 log 格式。
//	③ 写完触发一次 publishTreeChange，订阅了这棵树的 Agent 上下文会
//	   异步收到通知：「某模型的索引刚刚追平」。
const indexTreeBranch = "meta.index"

// indexTreeManifest 是 <modelKey>/manifest.json：只描述「这是谁的索引 + 总量」。
//
// 早先这里是**一个** `<modelKey>.json`，装着全项目所有切片的指纹
// （本机实测 9.0 MB）。每次构建全量重写，Git 里于是积累了一串 9 MB 的
// 相邻版本——而实际变化的往往只有几条。
//
// 原话：「我是说你弄一个大 json 那个……整了吗？」
type indexTreeManifest struct {
	Model   string    `json:"model"`
	Rev     string    `json:"model_rev,omitempty"`
	Dim     int       `json:"dim"`
	Count   int       `json:"count"`
	Shards  int       `json:"shards"`
	BuiltAt time.Time `json:"built_at"`
}

// indexTreeShard 是 `/<modelKey>/<branch>/<dir>.json`：一个目录的切片指纹。
//
// 与记忆树同构——「新增一条」只改它所在目录的那一个文件，其余目录的
// blob 内容不变，Git 的对象寻址自动去重，diff 里也只看得到那一个目录。
type indexTreeShard struct {
	// Slices 是「目录内路径 -> 喂给嵌入器的内容指纹」。
	// 不放 float32 矩阵本身：几十 MB 浮点进 Git 会让 repack 爆炸，
	// 而「哪个模型在什么时候覆盖了哪些切片」靠指纹就足够排错。
	Slices map[string]string `json:"slices"`
}

// treeShardPath 是某目录分片在索引树里的路径。
//
// 分支名直接当目录层级（main.record 不含斜杠）；目录为空时用 _root，
// 保证「就在分支根下的切片」也有确定的落点。
func treeShardPath(modelKey, branch, dir string) string {
	if dir == "" {
		dir = "_root"
	}
	// 分支名里的 / 必须转义：(branch="main/record", dir="thought") 与
	// (branch="main", dir="record/thought") 否则会落到同一个文件上，
	// 后写覆盖前写、manifest 的 Count 还会重复计数。分支可以带层级。
	branch = strings.ReplaceAll(branch, "/", "%2F")
	return modelKey + "/" + branch + "/" + dir + ".json"
}

// publishIndexTree 把本轮建好的向量索引摘要，按项目写入各自的 meta.index 分支，
// 并向订阅者异步投递通知。
//
// 全程进工作层（不强制 commit），于是不会往历史里刷一堆「index updated」噪声，
// 同时工作层同步会把它一起带去其他节点。
func (s *Server) publishIndexTree(model, rev string, dim int, prints map[string]string) {
	if len(prints) == 0 {
		return
	}
	// 按 项目 → 分支+目录 分组，与记忆树同构。
	type shardKey struct{ branch, dir string }
	byProj := map[string]map[shardKey]map[string]string{}
	for id, fp := range prints {
		proj, br, path, ok := memory.SplitID(id)
		if !ok || proj == "" {
			continue
		}
		dir := ""
		if i := strings.LastIndex(path, "/"); i >= 0 {
			dir = path[:i]
		}
		if byProj[proj] == nil {
			byProj[proj] = map[shardKey]map[string]string{}
		}
		sk := shardKey{branch: br, dir: dir}
		if byProj[proj][sk] == nil {
			byProj[proj][sk] = map[string]string{}
		}
		byProj[proj][sk][path] = fp
	}

	key := vecindex.ModelKeyFor(model, rev)
	now := time.Now().UTC()

	projs := make([]string, 0, len(byProj))
	for p := range byProj {
		projs = append(projs, p)
	}
	sort.Strings(projs)

	for _, proj := range projs {
		repo, err := s.projects.Get(proj)
		if err != nil {
			continue
		}
		groups := byProj[proj]
		// 分片路径排序，保证每次写入顺序稳定（日志、测试都可复现）。
		keys := make([]shardKey, 0, len(groups))
		for sk := range groups {
			keys = append(keys, sk)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].branch != keys[j].branch {
				return keys[i].branch < keys[j].branch
			}
			return keys[i].dir < keys[j].dir
		})

		total := 0
		written := 0
		for _, sk := range keys {
			slices := groups[sk]
			raw, err := json.MarshalIndent(indexTreeShard{Slices: slices}, "", "  ")
			if err != nil {
				continue
			}
			raw = append(raw, '\n')
			file := treeShardPath(key, sk.branch, sk.dir)
			if err := repo.Write(indexTreeBranch, file, raw, gitstore.ModeContent); err != nil {
				s.logf("semantic: write index shard %s@%s:%s failed: %v", proj, indexTreeBranch, file, err)
				continue
			}
			total += len(slices)
			written++
		}

		man, err := json.MarshalIndent(indexTreeManifest{
			Model: model, Rev: rev, Dim: dim,
			Count: total, Shards: written, BuiltAt: now,
		}, "", "  ")
		if err != nil {
			continue
		}
		man = append(man, '\n')
		manifestPath := key + "/manifest.json"
		if err := repo.Write(indexTreeBranch, manifestPath, man, gitstore.ModeContent); err != nil {
			s.logf("semantic: write index manifest %s@%s:%s failed: %v", proj, indexTreeBranch, manifestPath, err)
			continue
		}

		// 旧的单文件整份清单：迁到分片之后删掉，否则每台机器上
		// 那 9 MB 会一直摆着，而且读的人会以为它还是权威。
		_ = repo.Delete(indexTreeBranch, key+".json")

		// 已消失目录的分片也要删。
		//
		// 不删的话，某个目录的切片被删光之后，树上还留着它上一次的
		// JSON——读的人（和 agent）会以为那些切片仍被索引覆盖。
		// 只在全量扫描时做：一次 List 换来「树与索引一致」。
		if existing, lerr := repo.List(indexTreeBranch); lerr == nil {
			live := make(map[string]bool, written+1)
			for _, sk := range keys {
				live[treeShardPath(key, sk.branch, sk.dir)] = true
			}
			live[manifestPath] = true
			for _, e := range existing {
				if !strings.HasPrefix(e.Path, key+"/") || live[e.Path] {
					continue
				}
				_ = repo.Delete(indexTreeBranch, e.Path)
			}
		}

		// 每个项目通知一次（而不是每个分片一次）。
		s.publishTreeChange(proj, indexTreeBranch, manifestPath, "", "",
			EventOrigin{Identity: "semantic:" + strings.TrimSpace(model), Endpoint: s.instanceID()})
	}
}
