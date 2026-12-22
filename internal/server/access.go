package server

import (
	"fmt"
	"sort"
	"strings"

	"github.com/open-mcp-ai/zero-memcp/internal/config"
	"github.com/open-mcp-ai/zero-memcp/internal/memory"
)

// allowed 判定这个调用者对某个项目能否做 perm。
//
// 三层，取交集，任一层拒绝即拒绝：
//
//  1. 服务端授权表（acl.json）：这条分支对这个身份开没开
//  2. 凭证层（cap + mount）：这张 token 最远能干到哪
//  3. 配置层（TOML mode/owner/group）：这个人一般被允许做什么
//
// ACL 命中就不再走凭证挂载表，这是刻意的不对称：
//
// 挂载表写在 JWT 里，改它就得重签、重发、重启客户端。而「再加一条共享分支」
// 是一次随时会发生的日常动作，不该触发换钥匙。所以一旦服务端表对
// (身份, 项目, 分支) 有明确说法，就不再看挂载表——凭证退化成身份证明。
//
// 但 cap （能力位天花板）仍然生效：挂载表管「能看哪」，cap 管「能做什么」。
// 一张只有 r 的凭证即使 ACL 给了 rwx，也写不进去。
func (s *Server) allowed(c Caller, project, branch string, perm uint8) bool {
	// 分支锁：锁住的分支只留「不受限的 root」。
	//
	// 对读写一视同仁：锁的目的是「停下来让 root 处理」，
	// 一个还能继续读的分支不算停下来。
	//
	// 这里必须用 rootUnrestricted 而不是 c.Root：
	// root 给分身签的派生凭证，Sub 仍然是 root（是 root 签的），
	// Root 因此为真——只看 Root 就等于所有分身都能绕过锁，
	// 而锁恰恰是为了拦住它们。判定标准是「这张凭证有没有被收窄」。
	if !s.rootUnrestricted(c) && s.branchLocked(project, branch) {
		return false
	}

	// 最后一道闸：凭证天花板。**任何路径都必须过它**。
	//
	// 这条曾经只写在「挂载表」那条分支里，而 ACL 命中时会直接 return——
	// 于是 ACL 成了绕过凭证的通道：一张只挂了 branch-a 的 token，被
	// `acl put` 开了 branch-b 之后就能读 branch-b。
	//
	// 语义统一成「token 是选择范围，其它层只能在里面挑」之后：
	//   - 想保留「随时给凭证开新分支」的便利，就把该分支（或 "*"）写进
	//     挂载表——那本来就是这张凭证的意图声明；
	//   - 想把子 agent 收窄，用 role（见 acl/role.go），role 只能减不能加。
	//
	// 放在最底层而不是最上层：ACL 与 config 的判定逻辑一个字都不用动，
	// 它们继续各自回答「这一格开没开」，天花板只负责最后说「不行」。
	if !s.tokenCeiling(c, project, branch, perm) {
		return false
	}

	// 服务端授权表：命中即权威（含「凭证没挂这条分支」的情形）
	if s.aclActive() {
		// 主体是**凭证身份**（claims.name），不是用户。
		//
		// 为什么：zero 和 zero-dev 两张凭证的 sub 都是 zero（同一个持钥方），
		// 但它们的权限必须不同——按 user 记规则，等于把两个分身的权限
		// 搅成同一份，「dev 只读、主体可写」这类要求无从表达。
		if granted, ok := s.acl.Lookup(c.Identity, project, branch); ok {
			return permLetterHas(granted, string(capBit(perm)))
		}
	}

	// 配置层
	if s.cfgIndex() == nil {
		return true
	}
	// 磁盘上存在但配置里没声明的项目：root 直接放行。
	//
	// 这条规则来自「放进去就有」：往 <data>/repos/ 里扔一个裸仓库，
	// 它就该能读能写，不需要再回服务器改配置重启。
	// 非 root 仍按配置走——自动发现的项目默认不给别人开门。
	if !s.cfgIndex().Declared(project) {
		return c.Root
	}
	if !config.Check(s.cfgIndex(), c.User, project, branch, perm) {
		return false
	}
	return true
}

// tokenCeiling 是凭证本身允许的上限：挂载表可见 + cap（含挂载点 cap）
// + Gated 二次授权。
//
// 它是权限判定的**最后一道闸**，不是「其中一层」：任何别的层（ACL、
// TOML、将来的 role）都只能在它之内挑，谁也不能把它顶宽。
// 三条各自收窄，且都不接受「调用方自报」的输入——cap 与 mount 都在
// 签发的 token 里（有签名），Gated 的放行来自管理台。
func (s *Server) tokenCeiling(c Caller, project, branch string, perm uint8) bool {
	// ① 挂载表：这张凭证能看哪些项目/分支。
	if !c.Mount.Visible(project, branch) {
		return false
	}
	// ② 能力上限：凭证级 cap 与挂载点 cap 取交集，于是「写自己的仓库、
	//    别处只读」用一张凭证就能表达。
	effective := c.Cap
	if pc := c.Mount.CapOf(project, branch); pc != "" {
		effective = intersectCap(c.Cap, pc)
	}
	bit := capBit(perm)
	if !hasCap(effective, bit) {
		return false
	}
	// ③ 被按住的位要靠临时授权打开。
	//
	// 判定顺序是「先问这个位在不在上限里，再问它此刻有没有被放行」，
	// 而不是「有授权就给这个位」——后者会让授权变成绕开 cap 的通道。
	if gatedHas(c.Gated, bit) && !s.grantAllows(c, project, branch, bit) {
		return false
	}
	// ④ role 收窄（调用方通过 MCP role 字段 / X-Memcp-Role 头声明）。
	//    纯减法：role 只可能让结果从 true 变 false。
	if !s.roleAllows(c, project, branch, perm) {
		return false
	}
	return true
}

// permLetterHas 把 perm 位映射到授权字母上。
func permLetterHas(granted string, bit string) bool {
	for _, r := range bit {
		if !strings.ContainsRune(granted, r) {
			return false
		}
	}
	return bit != ""
}

// projectWritableFor 报告凭证是否至少能写该项目的一条已存在分支。
func (s *Server) projectWritableFor(c Caller, project string) bool {
	repo, err := s.projects.Get(project)
	if err != nil {
		branch := s.defaultBranch
		return s.allowed(c, project, branch, configBitWrite)
	}
	refs, err := repo.Refs("refs/heads/")
	if err != nil {
		return false
	}
	if len(refs) == 0 {
		branch := s.defaultBranch
		return s.allowed(c, project, branch, configBitWrite)
	}
	for _, ref := range refs {
		branch := strings.TrimPrefix(ref, "refs/heads/")
		if s.allowed(c, project, branch, configBitWrite) {
			return true
		}
	}
	return false
}

// requireRootAccess 把「管理身份」与「本次凭证权限」分开检查。
// root 是 root-only 管理动词的必要条件，但 token 的 cap/mount 仍是上限，
// 不能因为主体是 root 就绕过它们。
func (s *Server) requireRootAccess(c Caller, project, branch string, perm uint8) error {
	if err := s.requireRoot(c); err != nil {
		return err
	}
	if !s.allowed(c, project, branch, perm) {
		return fmt.Errorf("%s", s.denyReason(c, project, branch, perm))
	}
	return nil
}

// requireRootCap 用于全局管理资源（如配置文件），它们没有项目挂载路径，
// 但仍受签发时的凭证能力上限约束。
func (s *Server) requireRootCap(c Caller, bit rune) error {
	if err := s.requireRoot(c); err != nil {
		return err
	}
	if !hasCap(c.Cap, bit) {
		return fmt.Errorf("credential capability denied (missing %c permission)", bit)
	}
	return nil
}

// requireRootGlobal 用于没有项目路径的全局管理资源（配置、用户、密钥库、reload）。
//
// 与 requireRootCap 的差别就是多一条「这张凭证没被限制过」：
// 一张只读某个项目某分支的凭证，主体仍然是 root 用户，只查 Root+cap
// 就会让它列密钥名、读全局配置——而它被签发时那条限制的本意，
// 就是「这张纸只管那一摊」。项目内的管理动词走 requireRootAccess，
// 那里挂载本来就是判定的一部分，不受这条影响。
func (s *Server) requireRootGlobal(c Caller, bit rune) error {
	if err := s.requireRootCap(c, bit); err != nil {
		return err
	}
	// 第二条出口：ACL 里显式授予的 admin。
	//
	// 为什么需要它：老规则要求「挂载表为空」才能管实例，于是任何被
	// 收窄过的凭证（也就是所有 agent 实际在用的那些）都永远无法通过
	// MCP 配置实例，只能靠 SSH 上机器改文件。把管理权做成一条可撤销
	// 的授权记录，既保住了「收窄的凭证不能自己提权」，又不必为了
	// 一次配置动作去重签一张全权凭证。
	if s.aclActive() && s.acl.IsAdmin(c.Identity) {
		return nil
	}
	if !c.Mount.Empty() {
		return fmt.Errorf("this is a restricted credential (mounts are limited); global administration verbs require either an unrestricted credential or an admin grant in the ACL")
	}
	return nil
}

// denyReason 给出拒绝理由。
func (s *Server) denyReason(c Caller, project, branch string, perm uint8) string {
	// 锁的理由必须排在第一位。
	//
	// 否则调用者会看到「不在这张凭证的可见范围内」——而它明明挂载着
	// 这个项目，于是去怀疑配置、怀疑 token，查很久才想到锁。
	if !s.rootUnrestricted(c) && s.branchLocked(project, branch) {
		return fmt.Sprintf("%s@%s is locked by root; read and write access for non-root credentials is suspended", project, branch)
	}
	if !c.Mount.Visible(project, branch) {
		return fmt.Sprintf("project %q is outside this credential's visible scope", project)
	}
	effective := c.Cap
	if pc := c.Mount.CapOf(project, branch); pc != "" {
		effective = intersectCap(c.Cap, pc)
	}
	bit := capBit(perm)
	if !hasCap(effective, bit) {
		// 与 roleDenyError 同一件事：光说「缺 x」不提它管哪类动词，
		// 调用方只会去查 ACL、换凭证（issue #23）。
		hint := ""
		if perm == configBitExecute && hasCap(effective, 'w') {
			hint = "; this credential has w but not x — `write <project>@<branch>/<path>` needs w instead"
		}
		return fmt.Sprintf("credential or mount capability denied (missing %s permission: %s)%s",
			string(bit), permBitWords(perm), hint)
	}
	if gatedHas(c.Gated, bit) && !s.grantAllows(c, project, branch, bit) {
		return fmt.Sprintf("%s access to %s@%s is not active (this credential holds that bit until the admin panel grants it)", string(bit), project, branch)
	}
	// role 收窄必须出现在理由里。
	//
	// 不写的后果：一次被 role 拒绝的调用会落到下面的 config.Explain，
	// 输出「root」之类的解释——调用方于是去查配置、去换凭证，
	// 而真相只是它声明了一个更窄的档案。理由指错地方比不说更费时间。
	if !s.roleAllows(c, project, branch, perm) {
		allowed := "(denies everything on this branch)"
		if role, ok := s.activeRole(c); ok {
			var parts []string
			for _, e := range role.Entries {
				b := e.Branch
				if b == "" {
					b = "*"
				}
				p := ""
				if e.Path != "" {
					p = ":" + e.Path
				}
				parts = append(parts, e.Project+"@"+b+p+" "+e.Perm)
			}
			if len(parts) > 0 {
				allowed = strings.Join(parts, ", ")
			}
		}
		return fmt.Sprintf("%s@%s: role %q allows %s for %s (a role can only narrow, never widen)",
			project, branch, c.Role, allowed, permBitWords(perm))
	}
	if s.cfgIndex() == nil {
		return "access denied"
	}
	// 这一层只剩配置（TOML 的 mode/owner/group）。
	// 早先这里还有一段「被角色挡住」的判定，逐请求切换身份的
	// 机制删掉之后它就永远不可达了——留着只会让人以为还有角色。
	return config.Explain(s.cfgIndex(), c.User, project, branch, perm)
}

// rootUnrestricted 报告这是否是一张没有被收窄过的 root 凭证。
//
// 「root」是用户的属性，「这张纸有没有被限制」是凭证的属性。
// 派生出去的凭证（给分身用的那些）主体仍是 root，但它被挂载表
// 或被挂载表收窄过——那它就不是全权凭证，管理动作与分支锁都不该让它过。
func (s *Server) rootUnrestricted(c Caller) bool {
	return c.Root && c.Mount.Empty() &&
		hasCap(c.Cap, 'r') && hasCap(c.Cap, 'w') && hasCap(c.Cap, 'x')
}

// branchLocked 报告某条分支是否被 lock 锁住。
//
// 仓库打开失败时返回 false：锁是「额外的拒绝理由」，
// 不是「拒绝的唯一理由」。仓库都打不开时，后面的判定自然会拒绝，
// 这里再报一次错只会掩盖真正的原因。
func (s *Server) branchLocked(project, branch string) bool {
	repo, err := s.projects.Get(project)
	if err != nil {
		return false
	}
	locked, _ := repo.BranchLocked(branch)
	return locked
}

// callMayInject 报告本次调用是否声明了一个带 inject 列表的 role。
//
// 没声明 role（或 role 里没写 inject）就不注入。管理身份没有宪法——
// 它管实例，不干活。
func (s *Server) callMayInject(c Caller) bool {
	role, ok := s.activeRole(c)
	return ok && len(role.Inject) > 0
}

// injectBlock 判断这个块要不要注入本次调用的系统提示。
//
// 两个条件：role 的 inject 列表覆盖这个路径，且这张凭证读得到它。
// 后者不能省——注入是「把内容交给调用方」，读不到的东西不能因为
// 写了 inject 就递过去。
func (s *Server) injectBlock(c Caller, b memory.Block) bool {
	role, ok := s.activeRole(c)
	if !ok {
		return false
	}
	if !role.Injects(b.Project, b.Branch, b.Path) {
		return false
	}
	return s.allowed(c, b.Project, b.Branch, configBitRead)
}

const (
	configBitRead    uint8 = 4
	configBitWrite   uint8 = 2
	configBitExecute uint8 = 1
)

// capBit 把权限位映射成能力字符。
//
//	r 读内容 · w 写指定路径 · x 自动落盘（服务端选落点）
func capBit(perm uint8) rune {
	switch perm {
	case configBitRead:
		return 'r'
	case configBitWrite:
		return 'w'
	case configBitExecute:
		return 'x'
	}
	return 0
}

// capNothing 是「空集」的哨兵：两个非空能力集取交集可能为空，
// 而空串在整套代码里表示「不额外限制」。同一个值承担两种含义，
// 结果就是「不相交的交集」反而得到最宽的结果——
// 只读凭证配上只写挂载点，反而拿到写权限（已实测复现）。
//
// 哨兵不含任何 rwx 字符，所以 hasCap 对每一位都判假，
// 而它非空，又不会退化成「不限制」。
const capNothing = "-"

// intersectCap 取两个能力串的交集。
//
// 空串表示「不额外限制」，等价于 rwx。所以 intersect("", "r") = "r"，
// 而 intersect("rw", "r") = "r"——凭证只能收窄，这个函数是它的实现。
//
// 两个非空集完全不相交时返回 capNothing，不是空串。
func intersectCap(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	var out []rune
	for _, ch := range "rwx" {
		if strings.ContainsRune(a, ch) && strings.ContainsRune(b, ch) {
			out = append(out, ch)
		}
	}
	if len(out) == 0 {
		return capNothing
	}
	return string(out)
}

// rootCaller 返回一个配置中真实 root 用户的 Caller，没有则退回 "root"。
func (s *Server) rootCaller() Caller {
	name := "root"
	if s.cfgIndex() != nil {
		for _, u := range s.cfgIndex().Users() {
			if u.Root {
				name = u.Name
				break
			}
		}
	}
	node := name
	if s.cfg.Endpoint != "" {
		node = s.cfg.Endpoint
	}
	return Caller{User: name, Identity: node, Root: true, Cap: "rwx"}
}

// cfg 返回当前的配置索引，可能为 nil（无配置文件时）。
//
// 所有读配置的地方都走它，而不是直接碰字段：
// reload 会原子替换指针，直接读字段会绕过 atomic 的可见性保证。
func (s *Server) cfgIndex() *config.Lookup {
	return s.cfgLookup.Load()
}

// grantAllows 报告某张凭证在 (project, branch) 上是否被临时授予了某个能力位。
//
// 每次判定都读盘，不缓存——与吊销名单同一个理由：权限回收必须是即时的。
// 缓存会让「刚收回的权限还能用一会儿」，而那一会儿足够写进不该写的东西。
func (s *Server) grantAllows(c Caller, project, branch string, bit rune) bool {
	if s.grants == nil || c.JTI == "" {
		return false
	}
	return s.grants.Allowed(c.JTI, project, branch, bit)
}

// gatedHas 报告某个能力位是否在这张凭证被按住的集合里。
func gatedHas(gated string, bit rune) bool {
	return strings.ContainsRune(gated, bit)
}

// namesDeclaredProject 报告 addr 是否直接以某个已声明的项目名开头。
//
// 判据要包含 "@"：写入目标常见的形态是 project@branch，
// 它同样属于「调用方已经写明真实项目」，不该再被挂载表翻译一次。
func (s *Server) namesDeclaredProject(addr string) bool {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return false
	}
	for _, p := range s.declaredProjects() {
		if addr == p || strings.HasPrefix(addr, p+"/") || strings.HasPrefix(addr, p+"@") {
			return true
		}
	}
	return false
}

// visibleBranches 列出这张凭证在某个项目里能读的分支（字典序，稳定输出）。
func (s *Server) visibleBranches(c Caller, project string) []string {
	repo, err := s.projects.Get(project)
	if err != nil {
		return nil
	}
	var out []string
	for _, b := range repo.Branches() {
		if s.branchVisible(c, project, b) && s.allowed(c, project, b, configBitRead) {
			out = append(out, b)
		}
	}
	sort.Strings(out)
	return out
}
