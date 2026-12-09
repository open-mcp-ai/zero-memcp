# 架构总览

这份文档描述**代码当前的实际形态**，供后续维护使用。

设计与取舍的理由在 `DESIGN.md`（存储/持久化/权限）、`DESIGN-WORKLAYER.md`（工作层）、`DESIGN-MEMORY-LAYOUT.md`（目录布局）里。本文只回答三个问题：

1. 有哪些部件，各自的边界在哪
2. 一次查询 / 一次写入的数据流经过什么
3. 哪些不变式必须成立，破了会怎样

> 维护纪律：**改代码时同步改这里**。仓库里最贵的一类坑不是 bug，是「注释/文档描述的行为与代码实际行为不符」——它让下一个改代码的人按错误的模型推理。

---

## 一、部件与边界

```
┌─────────────────────────────────────────────────────────┐
│ cmd/zero-memcp          CLI 入口：serve / daemon / …      │
└────────────────────────┬────────────────────────────────┘
                         │
┌────────────────────────▼────────────────────────────────┐
│ internal/server         编排层（93 文件，最大）             │
│  · MCP 工具与 DSL 动词（recall/grep/ls/read/put/round…）    │
│  · HTTP：/mcp、/recall、WebUI、git 传输                     │
│  · 索引生命周期：扫描 → 建 → 发布 → 快照 → 增量刷新          │
│  · 语义索引维护、词图、权限点、同步                         │
└──┬────────┬────────┬────────┬────────┬────────┬─────────┘
   │        │        │        │        │        │
┌──▼──┐ ┌──▼──┐ ┌───▼───┐ ┌──▼───┐ ┌──▼──┐ ┌──▼────┐
│git  │ │index│ │vecindex│ │embed │ │word │ │acl/   │
│store│ │     │ │        │ │      │ │graph│ │config │
└─────┘ └─────┘ └────────┘ └──────┘ └─────┘ └───────┘
  │
  │ 真相层（Git 裸仓库）
```

### 各包职责

| 包 | 职责 | 关键点 |
|---|---|---|
| `gitstore` | Git 裸仓库读写：commit / tree / blob / 分支 / 合并 | 真相只有这一层 |
| `index` | 倒排索引：mem 层 + mmap base 层 | 索引是缓存，丢了只是慢 |
| `vecindex` | 向量索引：分片、落盘、mmap | 本机缓存，不进 Git |
| `embed` | 嵌入后端：HTTP / 本地 ONNX / static | 可降级 |
| `wordgraph` | 词关联图：共现邻居 + 语义邻居 | 联想词，只读缓存 |
| `acl` | 分支级授权 + role 门槛覆盖 | 权限归项目不归文件 |
| `config` | TOML 解析与校验 | 热重载但失败不覆盖 |
| `memory` | 记忆块与树的数据结构 | `MakeID(project, branch, path)` |
| `manifest` | SKILL.md 声明解析 | 规则注入 |
| `guard` | 编译期门禁：禁止 `sync.Mutex` | 无锁是硬约束 |

### 为什么 `server` 这么大

它不是「一层薄编排」，而是**所有协议与策略的落地处**：DSL 解析、动词实现、MCP 协议、HTTP 路由、索引生命周期、权限判定全在这里。拆包的代价是这些逻辑彼此高度耦合（一个 recall 要同时碰索引、语义、词图、权限、tune 门槛）。

已知代价：`server.go` 单文件 5126 行，混了服务装配、索引构建、动词实现三件事。这是技术债，不是设计。

---

## 二、数据流

### 2.1 读：`recall` 一次查询

```
recall <query>
  │
  ├─ 门槛：tuningNow(c) → RecallTop / RecallPool / MinCoverage / SemanticMinScore
  │
  ├─ 词法路  idx.SearchCovered(query, pool, floor, minCoverage)
  │            └─ mem 层（sync.Map）+ base 层（mmap zmb2）合并读
  │
  ├─ 语义路  semanticSearchAll(query, semanticMinScore)
  │            └─ 查询文本嵌入（远程 HTTP）→ 向量近邻
  │
  ├─ RRF 融合（k=60，按名次不按分数——两路量纲不可比）
  │
  ├─ preview 席位：preview_seats 条给正文，其余只给地址+摘要
  │
  └─ 联想词  RelatedWordsFor → NeighborsCached
               └─ 只读缓存；miss 就跳过 + fillAsync 后台补算
```

**为什么 RRF 而不是分数相加**：词法分数随语料规模漂移，语义是余弦（0..1）。直接比大小等于拿米比公斤。

**为什么联想词只读缓存**：实测冷词现算 4.5–16 秒，命中缓存 0.16 秒。联想词是参考信息，一条正文结果都不依赖它——让参考行把查询卡十几秒是本末倒置。

### 2.2 写：`put`

```
put
  ├─ 解析地址（project@branch:path）
  ├─ 权限：acl 判分支可写
  ├─ 写工作层（未折叠的改动，见 DESIGN-WORKLAYER.md）
  ├─ 增量索引：idx.AddWithTime(id, body, stamp)
  └─ 异步：折叠提交、向量补齐、快照（维护环）
```

写入**不等待**派生物（向量、快照、词图）。派生物永远不在写入热路径上。

### 2.3 启动：索引从哪来

三条路径，优先级从高到低：

```
1. 快照命中    index-head.gob + index-data.<代>.bin → mmap 挂基座   ≈ 0.5s
2. 冷建        DiskBuilder 直接写 zmb2 → 挂基座                      ≈ 100-270s
3. 失败        phase=failed，服务照跑（ls/read/put 走 git，不依赖倒排）
```

**冷建不进内存索引**：早先 `AddBatch` 边建边搜，峰值 2058 MB（3578 万条倒排 + 5944 万 token），而那全是「写出去就完事」的中间态，从没被查询读过。现在分词结果直接进溢出文件，峰值约 50 MB。

---

## 三、必须成立的不变式

破了这些，症状往往不报错——那才是最贵的。

### 3.1 索引层

| 不变式 | 破了会怎样 |
|---|---|
| 快照头部的 `Docs/Terms` 与数据文件同源 | 差一篇就整份作废，代价是分钟级冷建 |
| zmb2 写端与读端的表顺序完全一致 | 不报错，把倒排当 token 读，返回别的文档的词 |
| 词表字典序 | 二分查找漏词，「某些词永远搜不到」 |
| `Docs() = base + mem − 墓碑` | 三项缺一都会让计数与可搜索集合静默不一致 |
| 空与「还没建完」必须可区分 | 空结果被当成「库里没有」——污染结论本身 |

### 3.2 存储层

| 不变式 | 破了会怎样 |
|---|---|
| Git 是唯一真相 | 索引/向量丢了必须能重建，不能反向依赖 |
| 工作层覆盖 base，折叠后转正 | 见 DESIGN-WORKLAYER.md |
| 表外完全不可见 | 权限边界 |

### 3.3 门槛

**所有阈值必须经 `tuningNow(c)` 读**，不许用包级常量。

理由：这些数只能读真实输出才能定，必须能在会话里 `tune set` 改、改完立刻生效。写死等于把调参权从使用者手里拿走。

当前 tune 键全集：

```
top pool min_coverage preview_ratio preview_seats related_per_word
semantic_min ls_max grep_files pipe_lines
frag_ratio frag_sample frag_min_docfreq frag_min_life frag_dependent frag_cooccur
```

三层覆盖：出厂 `DefaultTuning()` → 配置 `[search]` → role 覆盖（`RoleTuning`）。

### 3.4 并发

**禁止 `sync.Mutex` / `RWMutex` / `Cond`**（`internal/guard` 编译期门禁）。

替代：`sync.Map`（按 key 独立）、`atomic.Pointer`（整表原子发布）、单写者 goroutine + channel。

后果：任何一个「借了资源没还」的路径都可能造成永久阻塞，所以基线借用（`baseReaders`）有上限等待而不是无界自旋。

---

## 四、磁盘布局

```
<dataDir>/
├── repos/<project>/<repo>.git/     真相：Git 裸仓库
├── sessions/                       会话数据（旧布局遗留）
├── data/
│   ├── vectors/<model>/            向量分片（本机缓存）
│   └── wordgraph.nb                邻居表（本机缓存）
└── system/
    ├── roles.json                  角色与门槛覆盖
    ├── indexsnap/
    │   ├── index-head.gob          头部：Heads / Docs / Terms / DataFile
    │   ├── index-data.<代>.bin     zmb2 倒排（mmap）
    │   └── index-trees.gob         树结构快照
    └── heap.pprof                  堆剖面（诊断）
```

**换代写法**：快照每次写新文件名，头部指向它。因为旧文件正被 mmap 着，Windows 拒绝改名覆盖有映射的文件。

---

## 五、扩展点

| 想加什么 | 改哪里 | 注意 |
|---|---|---|
| 新动词 | `server/term_verbs.go` 的 switch + `help_details.go` | 门槛走 tune；自由文本参数要进 `freeTextVerbs` |
| 新门槛 | `tuning.go` 的 `tuneKeys` + `RoleTuning` + `applyTuneKV` + `normalized` | 四处都要加，漏一处就静默归零 |
| 新嵌入后端 | `embed` 包实现 `Embedder` | 索引维度变了要换 vectors 目录 |
| 新权限粒度 | `acl` 包 | 权限归项目归分支，不归文件 |

### 加门槛的完整清单

这是最容易漏的一处（踩过：`frag_dependent` 加了字段但没进 `normalized`，导致 `tune set` 一次就把它抹成 0，静默回到包级常量）：

1. `Tuning` 结构体加字段
2. `DefaultTuning()` 给默认值
3. `normalized()` 补零值（漏了就会被 set 清零）
4. `tuneKeys` 加键名
5. `applyTuneKV` 加解析与区间校验
6. `tuningLine` 加回显
7. `RoleTuning`（`acl/role.go`）加字段
8. `roleTuning()` / `roleTuningOf()` / `mergeTuning()` 三处映射

---

## 六、已知技术债

按影响排序，都是**结构性的**，不是待修的 bug 列表。

### 6.1 `server.go` 单文件 5126 行

混了三件事：服务装配、索引生命周期、动词实现。

建议动作：把索引生命周期（`Reload` 及其调用链，约 950–1240 行）抽到 `indexbuild.go`；它现在和动词实现交错，改一处要读上下文五百行。

### 6.2 注释与代码实际行为不符

历次改造（边建边搜 → 只走盘上、record 层剥离 → sessions 布局）留下了大量描述旧行为的注释。典型：`Reload` 里还写着「keeping the in-memory index」，而代码已经没有内存索引可回退。

建议动作：改一处代码时顺手改那一处的注释；新写的注释只解释**为什么**，不复述**做了什么**（做什么读代码就知道，为什么只有写的人知道）。

### 6.3 `internal/index` 双路径等价性

`DiskBuilder`（冷建）与 `AddBatch + WriteV2Merged`（增量/旧路径）产出的索引必须等价，否则同一个查询在两台机器上给不同答案。

当前靠三个测试钉住：

- `TestDiskBuilderMatchesInMemory`（6 篇）：逐词倒排 + 逐篇 token + 时间戳，含空文档与中英混排。
- `TestDiskBuilderMatchesInMemoryLarge`（3000 篇 / 5000 词）：词数远超分桶数，跑到**桶内归并**那条路径（小语料里每桶最多一个词，根本测不到）。分段计时 1.25s，可以进常规测试。
- `TestDiskBuilderTermsSorted` / `TestDiskBuilderCleansUp`：词表字典序、临时文件清理。

剩余风险：真实语料 41 万词、538 MB，测试规模是它的 1%。数字上的偏差（例如 uint32 溢出）只有真实规模才暴露。建议做一个可选的「用真库跑一遍盘上建、与 mmap 基座逐词比对」的离线工具，而不是加进 CI。

### 6.4 快照 564 MB 的磁盘占用

`index-data.<代>.bin` 每次保存写新代，旧代在新基座挂上后删除。异常退出会留下孤儿文件。

当前靠启动时扫目录清理。手机上（SD 卡）这是持续磨损。

### 6.5 门槛默认值缺少数据支撑

`semantic_min=0.35`、`frag_dependent=0.9`、`frag_cooccur=2000` 这些值的来源是「实测过几次看着合理」，没有系统的标注集。

这是**功能性问题**而不是代码问题：调参需要真实查询集 + 相关性标注。

---

## 七、诊断入口

| 想知道 | 怎么做 |
|---|---|
| 索引状态 | `status` → `index: ready (N blocks)` / `building x/y` / `failed` |
| 堆分布 | `status` 的 heap 段（分项：index / base / semantic / trees） |
| 详细堆 | `go tool pprof -top -inuse_space data/system/heap.pprof` |
| 门槛现值 | `tune` |
| 慢查询 | 服务日志 + `recall --json` 的 `tookMs` |
| 词图 | 日志 `wordgraph: neighbor table on disk: nbStore(N words)` |
