package server

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

//go:embed static/index.html static/app.css static/i18n.js static/app.js
var uiFS embed.FS

// uiStaticTypes 是 /ui/static/ 能提供的文件。白名单，不是前缀匹配：
// 前缀匹配会把 embed 里将来任何一个文件都暴露出去，而「哪些文件该被
// 浏览器直接取到」是一个应该显式回答的问题。
var uiStaticTypes = map[string]string{
	"app.css": "text/css; charset=utf-8",
	"i18n.js": "application/javascript; charset=utf-8",
	"app.js":  "application/javascript; charset=utf-8",
}

// handleUIStatic 提供面板的样式与脚本。
//
// 缓存策略与 index.html 一致：no-cache + ETag。
//
// 为什么不给长缓存 + 内容哈希文件名：那要在构建时改名并改写 index.html
// 里的引用，为一个本地面板引入一套资源流水线不划算。而 no-cache 的代价
// 只是每次多一个 304——ETag 让「回源校验」不重传内容。
//
// 踩过的坑（2026-11-29）：整页原先什么缓存头都不发，浏览器按启发式规则
// 缓存了它，于是「改了前端、服务也重启了，用户看到的还是旧页面」。
// 拆文件之后同样的坑会在每个文件上各出现一次，所以三个文件都显式设头。
func (s *Server) handleUIStatic(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/ui/static/")
	ctype, ok := uiStaticTypes[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	data, err := uiFS.ReadFile("static/" + name)
	if err != nil {
		http.Error(w, "admin panel assets are missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "no-cache, must-revalidate")
	sum := sha256.Sum256(data)
	etag := `"` + hex.EncodeToString(sum[:12]) + `"`
	w.Header().Set("ETag", etag)
	if match := r.Header.Get("If-None-Match"); match == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}

// validDayKey 只接受 YYYY-MM-DD。
//
// 它会被拼进路径匹配，所以必须先证明形状正确——不接受任意字符串。
func validDayKey(s string) bool {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return false
	}
	for i, c := range s {
		if i == 4 || i == 7 {
			continue
		}
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// daySegment 报告某条路径是否落在这一天的目录下。
//
// 匹配「/YYYY-MM-DD/」或路径本身以它开头：记忆的日期总是一个完整目录段，
// 用子串匹配会把 2026-11-28foo/ 这类误收进来。
func daySegment(path, date string) bool {
	return strings.HasPrefix(path, date+"/") ||
		strings.Contains(path, "/"+date+"/")
}

// dayLayer 返回这条记录属于哪一层（thought / record / fact / root…）。
func dayLayer(path, date string) string {
	i := strings.Index(path, date)
	if i <= 0 {
		return "root"
	}
	prefix := strings.TrimSuffix(path[:i], "/")
	if j := strings.LastIndex(prefix, "/"); j >= 0 {
		return prefix[j+1:]
	}
	return prefix
}

// handleIndex 提供极简、零外部依赖的记忆监控与检索面板。
//
// 面板只是观察窗口，不做任何写操作：记忆的所有权归服务端与仓库，
// 一个网页不该成为第二条修改通道。
func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	data, err := uiFS.ReadFile("static/index.html")
	if err != nil {
		http.Error(w, "admin panel assets are missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// 面板是入口文档，必须每次校验，不能进启发式缓存。
	//
	// 实测（2026-11-29）：这里原先什么缓存头都不发，浏览器于是按启发式
	// 规则缓了整页。结果是「改了前端、服务端也重启了，用户看到的还是旧页面」——
	// 用户连续报了几次「还是巨慢/还是不对」，而服务端每次都在 1ms 内返回新内容。
	// 面板的 CSS/JS 全内联在这一个文档里，所以入口本身不能缓存。
	//
	// no-cache 不等于不缓存：允许存，但每次使用前必须回源校验。
	// 对本地面板这是正确取舍——多一次 304 的成本远小于「改了看不见」。
	w.Header().Set("Cache-Control", "no-cache, must-revalidate")

	// ETag 让「每次回源校验」变成一次 304：内容没变就不重传 38 KB。
	//
	// no-cache 解决的是「改了看不见」，但如果每次刷新都重传整页，
	// 那就把缓存的意义也一起丢了。两者要一起用：允许存、必须校验、
	// 没变就 304。
	sum := sha256.Sum256(data)
	etag := `"` + hex.EncodeToString(sum[:12]) + `"`
	w.Header().Set("ETag", etag)
	if match := r.Header.Get("If-None-Match"); match == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}

// buildTreeLayer 只返回 parent 这一层的**直接子项**，不递归。
//
// # 为什么要有它
//
// 2026-11-29 实测：/api?action=tree 全量返回 11,499,072 字节
// （26,000+ 条）。浏览器把它整个建成 DOM，页面直接卡死。目录树该是
// 「看得见的才取」——只答一层，子目录带 lazy 标记，点开时再取。
//
// # 每个节点都自带 branch 与 path
//
// 前端点开目录时要发 `action=tree&branch=…&path=…`。让每个节点自己
// 带这两个字段，前端就不用从祖先继承——继承要在渲染时把上下文往下传，
// 漏一层就是取错分支的错，而那种错看上去树的形状是对的。
//
// # addr 仍然是完整地址
//
// 文件节点的 addr 必须是 <project>@<branch>:<path>：前端 openFile 直接用它，
// 缺项目或分支时 read 只能靠「全仓库唯一同名」兜底，多项目同名就报歧义。
func buildTreeLayer(branchLabel string, blocks []memory.Block, parent string) []map[string]any {
	type entry struct {
		isDir bool
		size  int64
	}
	seen := map[string]*entry{}
	var order []string

	prefix := ""
	if parent != "" {
		prefix = parent + "/"
	}
	for _, b := range blocks {
		if !strings.HasPrefix(b.Path, prefix) {
			continue
		}
		rest := b.Path[len(prefix):]
		if rest == "" {
			continue
		}
		seg, _, hasTail := strings.Cut(rest, "/")
		e := seen[seg]
		if e == nil {
			e = &entry{}
			seen[seg] = e
			order = append(order, seg)
		}
		if hasTail {
			e.isDir = true
		} else {
			e.size = b.Size
		}
	}

	out := make([]map[string]any, 0, len(order))
	for _, seg := range order {
		e := seen[seg]
		full := seg
		if parent != "" {
			full = parent + "/" + seg
		}
		if e.isDir {
			out = append(out, map[string]any{
				"name":   seg,
				"type":   "dir",
				"branch": branchLabel,
				"path":   full,
				"lazy":   true,
			})
			continue
		}
		out = append(out, map[string]any{
			"name":   seg,
			"type":   "file",
			"branch": branchLabel,
			"path":   full,
			"size":   e.size,
			"addr":   branchLabel + ":" + full,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i]["name"].(string) < out[j]["name"].(string)
	})
	return out
}

// handleAPI 是 Agent 通道上的数据接口（Bearer 鉴权）。
//
// 管理台不用它——面板走 handleAPIAsUI，判据是会话。
// 两者共用同一段读取逻辑，但身份来源必须分开：一旦共用一个
// 鉴权函数，「本机免签降级成 root」就会顺着管理面漏进来。
func (s *Server) handleAPI(w http.ResponseWriter, r *http.Request) {
	caller, authErr := s.authenticate(r)
	if authErr != nil {
		w.Header().Set("WWW-Authenticate", `Bearer realm="zero-memcp"`)
		http.Error(w, authErr.Error(), http.StatusUnauthorized)
		return
	}
	s.serveAPI(w, r, caller)
}

// handleAPIAsUI 用管理台身份提供同一批数据。
//
// 管理台是所有者视角，所以身份是 root——但这不等于「可以绕过一切」：
// 它仍然只做读（recent / tree / read），没有任何写路径。
//
// 用户身份必须取配置里真实存在的 root 用户，不能自己编一个名字。
//
// 踩过的坑：这里原先把 User 写死成 "ui"，而配置里只有 zero/chat。
// allowed() 最后会走到 config.Check → Explain，那里查不到这个用户，
// 于是每次在面板里点开一个切片都得到：
//
//	Read failed: user "ui" does not exist
//
// 而 Caller.Root 为真并不能绕过这一步：root 只跳过「项目未声明」那一层，
// 已声明的项目仍然要查配置。所以直接复用 rootCaller()——它已经在
// 做「找配置里第一个 root 用户」这件事，身份标识也带上了 endpoint。
func (s *Server) handleAPIAsUI(w http.ResponseWriter, r *http.Request) {
	c := s.rootCaller()
	c.Identity = "webui"
	s.serveAPI(w, r, c)
}

func (s *Server) serveAPI(w http.ResponseWriter, r *http.Request, caller Caller) {
	w.Header().Set("Content-Type", "application/json")

	switch r.URL.Query().Get("action") {
	case "recent":
		var list []map[string]any
		for _, tr := range s.treeList() {
			if !s.allowed(caller, tr.Project, tr.Branch, configBitRead) {
				continue
			}
			name := caller.Mount.ToVirtual(tr.Project, tr.Branch, "")
			if name == "" {
				name = tr.Project
			}
			label := name + "@" + tr.Branch
			for _, b := range tr.Blocks {
				// 搜索结果也要能被点开：addr 用 read 唯一接受的形式。
				list = append(list, map[string]any{
					"addr":    label + ":" + b.Path,
					"size":    b.Size,
					"time":    time.Unix(b.Time, 0).Format("2006-01-02 15:04"),
					"modTime": b.Time,
				})
			}
		}

		sort.Slice(list, func(i, j int) bool {
			return list[i]["modTime"].(int64) > list[j]["modTime"].(int64)
		})
		if len(list) > 25 {
			list = list[:25]
		}
		_ = json.NewEncoder(w).Encode(list)

	case "tree":
		// 分层返回，一次只有一层。
		//
		//	branch 缺省 → 只回分支根（不带子项），前端点开时再取
		//	branch=X   → 回 X 的第一层（path 缺省时）
		//	branch=X&path=thought → 回 thought 下的直接子项
		//
		// 旧行为是一次把整棵树全量序列化：实测 11,499,072 字节
		// （26,000+ 条），浏览器建成 DOM 后直接卡死。
		wantBranch := r.URL.Query().Get("branch")
		parent := r.URL.Query().Get("path")

		var roots []map[string]any
		groupNodes := map[string]map[string]any{}
		var groupOrder []string
		for _, tr := range s.treeList() {
			if !s.allowed(caller, tr.Project, tr.Branch, configBitRead) {
				continue
			}
			name := caller.Mount.ToVirtual(tr.Project, tr.Branch, "")
			if name == "" {
				name = tr.Project
			}
			// 树是（项目, 分支）粒度的，但名字只用了项目名——于是一个有
			// 五条分支的项目在面板上出现五次，每次内容不同，却完全看不出
			// 哪棵是哪条分支。旧模型里 main.record 和 main 同时存在时，
			// 用户会看到两个 "weft"，一个装着 me/，另一个装着 record/。
			//
			// 根节点的名字带上分支。叶子节点的 addr 由 buildTreeLayer
			// 拼成完整的 project@branch:path——这是 /api?action=read 能直接
			// 接受的唯一形式，也是用户从树上点开文件时唯一正确的地址。
			label := name + "@" + tr.Branch
			if wantBranch != "" && wantBranch != label {
				continue
			}
			if wantBranch == "" {
				// 根层也要**是树**，不是一行拼好的标签。
				//
				// label 形如 "BlackEggAI/weft@main.record"：它内部带 /，
				// 但直接当一个名字渲染就是平的——最外层看着不像树的一部分。
				// 这里按最后一个 / 拆成「项目 → 分支」两层，分支节点才带
				// branch/path（点开时用它请求）。
				group, shortName := "", label
				if i := strings.LastIndex(label, "/"); i >= 0 {
					group, shortName = label[:i], label[i+1:]
				}
				node := map[string]any{
					"name":   shortName,
					"type":   "dir",
					"branch": label,
					"path":   "",
					"lazy":   true,
				}
				if group == "" {
					roots = append(roots, node)
					continue
				}
				// 同一个项目下的分支归到一个组节点里。组节点本身不加载
				// （它的 children 就在这一次响应里），所以不带 lazy。
				if g, ok := groupNodes[group]; ok {
					g["children"] = append(g["children"].([]map[string]any), node)
				} else {
					gn := map[string]any{
						"name":     group,
						"type":     "dir",
						"path":     "",
						"group":    true,
						"children": []map[string]any{node},
					}
					groupNodes[group] = gn
					groupOrder = append(groupOrder, group)
				}
				continue
			}
			roots = append(roots, map[string]any{
				"name":     label,
				"type":     "dir",
				"branch":   label,
				"path":     parent,
				"children": buildTreeLayer(label, tr.Blocks, parent),
			})
		}
		// 组节点接在直接根之后；组内与组间都按名字排序，
		// 让同一份数据每次渲染的顺序一致（否则面板刷新一次换一个顺序）。
		sort.Slice(groupOrder, func(i, j int) bool { return groupOrder[i] < groupOrder[j] })
		for _, g := range groupOrder {
			gn := groupNodes[g]
			kids := gn["children"].([]map[string]any)
			sort.Slice(kids, func(i, j int) bool {
				return kids[i]["name"].(string) < kids[j]["name"].(string)
			})
			gn["children"] = kids
			roots = append(roots, gn)
		}
		_ = json.NewEncoder(w).Encode(roots)

	case "day":
		// 某一天的全部记录，跨目录聚合。
		//
		// 为什么需要它：记忆按层存放（thought / record / fact / 根目录…），
		// 而「这一天干了什么」是一个跨层的问题。面板只反映磁盘结构时，
		// 人点开根目录的 2026-11-28/ 看到 1 个文件，就以为数据没同步过来——
		// 实际当天有 1423 条，散在四个父目录下。
		//
		// 这是只读视图，不改存储结构：路径仍然是真路径。
		wantBranch := r.URL.Query().Get("branch")
		date := strings.TrimSpace(r.URL.Query().Get("date"))
		if !validDayKey(date) {
			http.Error(w, "date must be YYYY-MM-DD", http.StatusBadRequest)
			return
		}
		var out []map[string]any
		for _, tr := range s.treeList() {
			name := caller.Mount.ToVirtual(tr.Project, tr.Branch, "")
			if name == "" {
				name = tr.Project
			}
			label := name + "@" + tr.Branch
			if wantBranch != "" && label != wantBranch {
				continue
			}
			if !s.allowed(caller, tr.Project, tr.Branch, configBitRead) {
				continue
			}
			for _, b := range tr.Blocks {
				if !daySegment(b.Path, date) {
					continue
				}
				// addr 必须是 project@branch:path ——/api?action=read 只认这一种。
				// 用虚拟路径（/ 分隔）点开就是 404，界面上表现为「读了没反应」。
				out = append(out, map[string]any{
					"addr":   label + ":" + b.Path,
					"branch": label,
					"path":   b.Path,
					"layer":  dayLayer(b.Path, date),
					"size":   b.Size,
					"name":   strings.TrimPrefix(b.Path[strings.Index(b.Path, date):], date+"/"),
				})
			}
		}
		sort.Slice(out, func(i, j int) bool {
			return out[i]["path"].(string) < out[j]["path"].(string)
		})
		_ = json.NewEncoder(w).Encode(out)

	case "read":
		addr := r.URL.Query().Get("addr")
		// Never build a DSL line out of request data.
		//
		// `"read " + addr` looks harmless until addr contains a newline:
		// the remainder is executed as another verb under this caller's
		// identity, so a read-only caller could reach a write verb. The
		// project rule is that payloads travel in vars/args and are never
		// concatenated into the command line; this endpoint has to obey the
		// same rule it demands of agents.
		text, err := s.readAddr(addr, caller)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"content": text})

	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
	}
}

// readAddr 按调用者身份读取一个地址，不经过 DSL 解析。
//
// 这是 /api?action=read 的实现。它直接走 resolveAddr + allowed + repo.Read，
// 与 read 动词共用同一套判定，但入口不接受命令文本——地址就是地址。
//
// 复用动词实现看似省事，代价是把「参数」和「命令」混成一层：
// 地址里出现换行或空格时，后半段会变成另一个动词，而权限判定发生在
// 动词解析之后，于是调用者能借自己的读权限触发写路径。
func (s *Server) readAddr(addr string, c Caller) (string, error) {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return "", errors.New("addr is required")
	}
	// 地址是单个 token，出现空白说明它本来就不是一个地址。
	if strings.ContainsAny(addr, " \t\r\n") {
		return "", errors.New("addr must not contain whitespace")
	}

	proj, br, path, err := s.resolveAddr(addr, c)
	if err != nil {
		return "", err
	}
	if !s.allowed(c, proj, br, configBitRead) {
		return "", errors.New(s.denyReason(c, proj, br, configBitRead))
	}
	repo, err := s.projects.Get(proj)
	if err != nil {
		return "", err
	}
	d, err := repo.Read(br, path)
	if err != nil {
		return "", err
	}
	nowUnix := time.Now().Unix()
	s.weights.Bump(memory.MakeID(proj, br, path), nowUnix)
	return string(d), nil
}
