// The front end only renders and forwards. Every permission decision is
// server-side: /api and /ui/api/* require a session cookie and reject Bearer.
let currentAddr = "";
// 展开状态用「展开集合」而不是「折叠集合」。
//
// 原来是 collapsed: 默认空的 Set 意味着**所有目录都是展开的**——
// 于是 renderNode 递归把整棵树的每一个叶子都建成 DOM。3060 上
// /api?action=tree 返回 11 MB（26,000+ 条），几万个节点一次性塞进
// innerHTML，浏览器当场卡死。实测：tree=11,499,072 字节，recent=3,241。
//
// 反过来记：只有用户点开过的目录才展开，根层永远展开（否则什么都看不到）。
const expanded = new Set();
let searching = false;
// filterMode 说明 #tree 现在显示的是什么：null=目录树，search=搜索结果，day=某天。
//
// 只有 searching 一个布尔不够：切语言要重画，而重画必须知道画哪个视图，
// 否则「在搜索里切语言」会跳回目录树。
let filterMode = null;

// 语言切换后要重画的动态区域，一律从这些内存快照来。
//
// 为什么不重新 fetch：切个语言不该顺带刷新数据，更不该把用户正在看的
// 那一屏弄丢（远端慢的时候会先白一下再回来）。快照在手就重画。
let lastHits = null;      // 搜索结果
let lastDay = null;       // {date, rows} 某天视图
let lastOverview = null;  // 概览
let lastStats = null;     // 头部统计
let lastTokens = null;    // 凭证表
let lastGrants = null;    // 临时授权表
let lastACL = null;       // ACL 表
// 请求序号：搜索、树加载、打开文件各自一个。
//
// 没有它的时候存在两个真实的错乱：
//   ① 搜索请求未返回时按 Esc，clearSearch 先把树画出来，随后过期的
//      搜索响应把 #tree 覆盖成命中列表，而标题还写着 "Directory tree"。
//   ② 连续点两篇文件，先发的响应后到，正文与标题对不上。
// 「先发后到」在本地几乎看不见，一上远端就是常态。
let treeSeq = 0;
let searchSeq = 0;
let fileSeq = 0;
let authed = false;

function $(id){ return document.getElementById(id); }
function showErr(msg){ $("gate-err").textContent = msg || ""; }

function showGate(mode){
  $("gate").style.display = "flex";
  authed = false;
  const login = $("gate-login"), change = $("gate-change"), setup = $("gate-setup");
  if(mode === "setup"){
    $("gate-title").textContent = t("setup.title");
    $("gate-hint").textContent = t("setup.hint");
    login.style.display = "none"; change.style.display = "none";
    setup.style.display = "flex";
    $("setup-done").style.display = "none";
    return;
  }
  setup.style.display = "none";
  if(mode === "change"){
    $("gate-title").textContent = t("gate.change.title");
    $("gate-hint").textContent = t("gate.change.hint");
    login.style.display = "none"; change.style.display = "flex";
    change.style.flexDirection = "column";
    change.style.gap = "9px";
    $("pw-old").value = ""; $("pw-new").value = ""; $("pw-new2").value = "";
  }else{
    $("gate-title").textContent = "zero-memcp admin";
    $("gate-hint").textContent = t("gate.login.hint");
    login.style.display = "flex"; change.style.display = "none";
    login.style.flexDirection = "column";
    login.style.gap = "9px";
    $("pw").value = "";
  }
}
function hideGate(){ $("gate").style.display = "none"; authed = true; showErr(""); }

async function doLogin(){
  const pw = $("pw").value;
  if(!pw){ showErr(t("gate.err.needpw")); return; }
  try{
    const r = await fetch("/ui/login", {
      method:"POST", headers:{"Content-Type":"application/json"},
      body: JSON.stringify({password: pw})
    });
    if(!r.ok){ showErr(await r.text()); return; }
    const d = await r.json();
    if(d.must_change){ showGate("change"); $("pw-old").value = pw; return; }
    hideGate();
    boot();
  }catch(e){ showErr(t("gate.err.signin", {err:e})); }
}

async function doChangePassword(){
  const oldPw = $("pw-old").value, a = $("pw-new").value, b = $("pw-new2").value;
  if(a.length < 8){ showErr(t("gate.err.short")); return; }
  if(a !== b){ showErr(t("gate.err.mismatch")); return; }
  try{
    const r = await fetch("/ui/password", {
      method:"POST", headers:{"Content-Type":"application/json"},
      body: JSON.stringify({old: oldPw, new: a})
    });
    if(!r.ok){ showErr(await r.text()); return; }
    hideGate();
    boot();
  }catch(e){ showErr(t("gate.err.changefail", {err:e})); }
}

async function doLogout(){
  try{ await fetch("/ui/logout", {method:"POST"}); }catch(e){}
  location.reload();
}

function showTab(name){
  for(const n of ["files","settings","admin"]){
    $("page-"+n).classList.toggle("on", n === name);
    $("tab-"+n).classList.toggle("on", n === name);
  }
  if(name === "admin") loadAdmin();
  if(name === "settings") loadSettings();
}



// -- 初始化引导 ---------------------------------------------
//
// 三格：你是谁、口令、第一个记忆仓库。
//
// 为什么只有三格：引导页上每一格都是「不填就走不下去」的负担。
// 数据目录、监听地址、索引开关、联想阈值全都有正确答案可推断，
// 或者可以晚点再说——它们在设置页里改，而它们不影响「能不能用」。

function renderSetup(st){
  // 用户名与仓库名不由表单收集，但必须**显示出来**——
  // 它们会出现在每条记忆地址的前缀里，用户看不到就会以为是随手编的。
  //
  // 只填文字、不重建节点：早先这里是 innerHTML 拼整句，结果把
  // #su-who 自己替换掉了，下一行取 textContent 就炸在 null 上。
  // 分成三个 span 之后语序由 i18n 决定，而节点始终是同一批。
  $("su-who").textContent = st.user || "";
  $("su-where").textContent = st.project || "";
  if(st.user) $("su-user").placeholder = st.user;
  if(st.project) $("su-project").placeholder = st.project;
  if(st.dataDir) $("su-data").placeholder = st.dataDir;
  if(st.listen) $("su-listen").placeholder = st.listen;
  if(st.configPath){
    $("su-path").textContent = st.configPath;
    $("su-path-row").style.display = "";
  }
}

async function doSetup(){
  const err = $("setup-err");
  err.textContent = "";
  const body = {
    password: $("su-pass").value,
    // 高级里留空就表示「用默认值」，由服务端决定默认是什么
    // （系统用户名 / memory 仓库）。前端复制一份默认值只会两边不一致。
    user: $("su-user").value.trim(),
    project: $("su-project").value.trim(),
    dataDir: $("su-data").value.trim(),
    listen: $("su-listen").value.trim(),
  };
  if(body.password.length < 8){ err.textContent = t("setup.need.pass"); return; }
  const btn = $("setup-go");
  btn.disabled = true;
  try{
    const r = await fetch("/ui/setup", {
      method:"POST", headers:{"Content-Type":"application/json"},
      body: JSON.stringify(body),
    });
    const text = await r.text();
    if(!r.ok){ err.textContent = text; btn.disabled = false; return; }
    // 初始化完成后数据面才启动，索引还要建一会儿。
    // 给一句话说明，否则用户看到一片空白会以为失败了。
    $("setup-form").style.display = "none";
    $("setup-done").style.display = "";
  }catch(e){
    err.textContent = t("gate.err.unreachable", {err:e});
    btn.disabled = false;
  }
}

// -- settings -----------------------------------------------
//
// 设置页的取向：**能改的少，但每一项都改得对**。
//
// 这个页面上只出现「第一次用的人真的会想调」的几项。ACL、用户、
// 项目、远端同步一律只读展示——它们手写更清楚，也更该进版本管理，
// 放到网页上被误点掉的代价远大于省下的那点麻烦。

let SETTINGS = null;

// 表单描述：与后端 uiManagedScalarKeys 一一对应。
//
// 每项写清「改了会发生什么」，因为这一页最容易犯的错是
// 用户以为改完立刻生效——而实际上磁盘上的配置要重启才读。
// SET_FIELDS 是设置页的字段表。分三组，顺序就是「该操心的顺序」。
//
// # 为什么分组（2026-12-10 用户反馈「太复杂」）
//
// 上一版把 9 个字段平铺成一列：数据目录、监听地址、节点名、开不开索引、
// 开不开后台建、开不开联想、联想门槛、要不要预热。问题是这些字段的
// **改动频率差三个数量级**——
//
//	装一次就不动的：dataDir / listen / endpoint（改了要重启，还可能连不上）
//	偶尔要动的：    索引开不开、联想开不开（这是功能开关，人人会碰）
//	基本不用动的：  后台建索引、联想门槛、预热（调优旋钮，动了也看不出）
//
// 平铺之后它们长得一模一样，用户必须逐个读提示才知道哪个能碰。
// 分组之后，第一组直接收起，第三组折在「高级」里，屏幕上默认只剩
// 两行开关——那才是用户真正要回答的问题：「我要不要语义搜索」。
//
// # 高级组为什么是折叠而不是删掉
//
// 删掉的话，调优就得回去手改 TOML，而这几项恰恰是「配错了不报错、
// 只是效果差一点」的那类，手改最容易写错单位。折叠保留可配，只是不占
// 默认视野。
const SET_FIELDS = [
  // 功能开关：屏幕上默认只有这两行
  { grp:"feature", key:"indexEnabled", type:"bool", i18n:"set.index",
    hint:"set.index.hint" },
  { grp:"feature", key:"wordGraphEnabled", type:"bool", i18n:"set.wg",
    hint:"set.wg.hint" },

  // 高级：能配，但默认收起
  { grp:"adv", key:"indexAsync", type:"bool", i18n:"set.indexasync",
    hint:"set.indexasync.hint" },
  { grp:"adv", key:"wordGraphMinIDF", type:"num", i18n:"set.wgidf",
    hint:"set.wgidf.hint" },
  { grp:"adv", key:"wordGraphWarm", type:"bool", i18n:"set.wgwarm",
    hint:"set.wgwarm.hint" },

  // 位置：装好基本不动，默认收起；改了要重启
  { grp:"where", key:"dataDir", type:"text", i18n:"set.data",
    hint:"set.data.hint", restart:true },
  { grp:"where", key:"listen", type:"text", i18n:"set.listen",
    hint:"set.listen.hint", restart:true },
  { grp:"where", key:"endpoint", type:"text", i18n:"set.endpoint",
    hint:"set.endpoint.hint", restart:true },
];

// 提交时用的字段名：只发用户真的动过的项。
//
// 这条是必须的：后端把「没发的字段」当成「没改」。如果每次都发全量，
// 一个没渲染出来的开关就会被当成 false 写回去，用户会发现
// 「我明明没动联想，保存一次它自己关了」。
const SET_DIRTY = new Set();

async function loadSettings(){
  const box = $("set-form");
  box.innerHTML = '<div class="set-loading">' + esc(t("shell.connecting")) + '</div>';
  let r;
  try{ r = await fetch("/ui/api/settings"); }
  catch(e){ box.innerHTML = '<div class="set-err">' + esc(String(e)) + '</div>'; return; }
  if(r.status === 401){ showGate("login"); return; }
  if(!r.ok){ box.innerHTML = '<div class="set-err">' + esc(await r.text()) + '</div>'; return; }
  SETTINGS = await r.json();
  SET_DIRTY.clear();
  renderSettings();
}

// 分组的标题与说明。顺序即渲染顺序。
const SET_GROUPS = [
  { id:"feature", title:"set.grp.feature", hint:"set.grp.feature.hint", open:true },
  { id:"adv",     title:"set.grp.adv",     hint:"set.grp.adv.hint",     open:false },
  { id:"where",   title:"set.grp.where",   hint:"set.grp.where.hint",   open:false },
];

function renderSettings(){
  const v = SETTINGS.editable || {};
  const box = $("set-form");
  box.innerHTML = "";
  for(const g of SET_GROUPS){
    const fields = SET_FIELDS.filter(f => f.grp === g.id);
    if(!fields.length) continue;
    // 用 <details>：折叠是浏览器原生行为，不需要一段 JS 管开关，
    // 也不需要自己维护 aria-expanded（原生元素自带）。
    const det = document.createElement("details");
    det.className = "set-group";
    det.open = g.open;
    const sum = document.createElement("summary");
    sum.className = "set-group-sum";
    const tt = document.createElement("span");
    tt.className = "set-group-title";
    tt.textContent = t(g.title);
    sum.appendChild(tt);
    const hh = document.createElement("span");
    hh.className = "set-group-hint";
    hh.textContent = t(g.hint);
    sum.appendChild(hh);
    det.appendChild(sum);

    const body = document.createElement("div");
    body.className = "set-group-body";
    for(const f of fields) body.appendChild(setRow(f, v));
    det.appendChild(body);
    box.appendChild(det);
  }
  renderProviders();
  renderReadOnly();
  renderStatus();
}

// setRow 画一行「标签 + 控件 + 提示」。
function setRow(f, v){
  const row = document.createElement("div");
  row.className = "set-row";
  const lab = document.createElement("label");
  lab.className = "set-label";
  lab.textContent = t(f.i18n);
  const ctl = document.createElement("div");
  ctl.className = "set-ctl";
  let input;
  if(f.type === "bool"){
    input = document.createElement("input");
    input.type = "checkbox";
    input.checked = !!v[f.key];
  }else if(f.type === "num"){
    input = document.createElement("input");
    input.type = "number";
    input.step = "0.1";
    input.value = v[f.key];
  }else{
    input = document.createElement("input");
    input.type = "text";
    input.value = v[f.key] == null ? "" : v[f.key];
  }
  input.id = "set-" + f.key;
  input.oninput = input.onchange = () => {
    SET_DIRTY.add(f.key);
    $("set-msg").textContent = "";
  };
  ctl.appendChild(input);
  if(f.hint){
    const h = document.createElement("div");
    h.className = "set-hint";
    h.textContent = t(f.hint);
    ctl.appendChild(h);
  }
  // 「改了要重启」标在字段旁边，而不是等保存后才在角落说一句：
  // 用户改完地址就会去连新地址，连不上时得先知道这是预期行为。
  if(f.restart){
    const r = document.createElement("div");
    r.className = "set-hint set-restart";
    r.textContent = t("set.needsRestart");
    ctl.appendChild(r);
  }
  row.appendChild(lab);
  row.appendChild(ctl);
  return row;
}

function renderProviders(){
  const box = $("set-form");
  const list = (SETTINGS.editable || {}).semanticProviders || [];
  const row = document.createElement("div");
  row.className = "set-row";
  const lab = document.createElement("label");
  lab.className = "set-label";
  lab.textContent = t("set.embed");
  const ctl = document.createElement("div");
  ctl.className = "set-ctl";
  if(list.length === 0){
    const d = document.createElement("div");
    d.className = "set-hint set-warn";
    d.textContent = t("set.embed.none");
    ctl.appendChild(d);
  }else{
    for(const p of list){
      const d = document.createElement("div");
      d.className = "set-provider";
      const tag = p.source === "discovered" ? t("set.embed.auto")
                : p.source === "env" ? "env" : "config";
      d.innerHTML = '<span class="pv-tag">' + esc(tag) + '</span>'
        + '<code>' + esc(p.label || "-") + '</code> '
        + '<span class="pv-dim">' + esc(String(p.endpoint || "")) + '</span> '
        + '<code>' + esc(p.model || "-") + '</code> '
        + '<span class="pv-dim">' + (p.dim || 0) + 'd</span>';
      ctl.appendChild(d);
    }
    const h = document.createElement("div");
    h.className = "set-hint";
    h.textContent = t("set.embed.hint");
    ctl.appendChild(h);
  }
  row.appendChild(lab);
  row.appendChild(ctl);
  box.appendChild(row);
}

function renderStatus(){
  const st = SETTINGS.status || {};
  const box = $("set-status");
  box.innerHTML = "";
  const rows = [
    ["set.st.index", st.index, SETTINGS.status && SETTINGS.status.docs],
    ["set.st.semantic", st.semantic, SETTINGS.status && SETTINGS.status.vectors],
    ["set.st.wordgraph", st.wordGraph, SETTINGS.status && SETTINGS.status.graphWords],
  ];
  for(const [label, line, count] of rows){
    if(!line) continue;
    const d = document.createElement("div");
    d.className = "set-st set-st-" + line.state;
    const dot = document.createElement("span");
    dot.className = "st-dot";
    const name = document.createElement("span");
    name.className = "st-name";
    name.textContent = t(label);
    const detail = document.createElement("span");
    detail.className = "st-detail";
    detail.textContent = line.detail;
    d.appendChild(dot); d.appendChild(name); d.appendChild(detail);
    box.appendChild(d);
  }
}

function renderReadOnly(){
  const box = $("set-readonly");
  const list = SETTINGS.readOnly || [];
  box.innerHTML = "";
  if(list.length === 0){
    box.innerHTML = '<div class="set-hint">' + esc(t("set.readonly.none")) + '</div>';
    return;
  }
  for(const it of list){
    const d = document.createElement("div");
    d.className = "set-ro";
    d.innerHTML = '<div class="ro-head"><code>' + esc("[" + it.section + "] " + it.key)
      + '</code> <span class="ro-val">' + esc(it.value) + '</span></div>'
      + '<div class="set-hint">' + esc(it.why) + '</div>';
    box.appendChild(d);
  }
}

async function saveSettings(){
  const body = {};
  for(const f of SET_FIELDS){
    if(!SET_DIRTY.has(f.key)) continue;
    const el = $("set-" + f.key);
    if(!el) continue;
    if(f.type === "bool") body[f.key] = el.checked;
    else if(f.type === "num") body[f.key] = Number(el.value);
    else body[f.key] = el.value;
  }
  const msg = $("set-msg");
  if(Object.keys(body).length === 0){
    msg.textContent = t("set.nothing");
    msg.className = "set-msg";
    return;
  }
  msg.textContent = t("shell.connecting");
  msg.className = "set-msg";
  const r = await fetch("/ui/api/settings/save", {
    method:"POST", headers:{"Content-Type":"application/json"},
    body: JSON.stringify(body),
  });
  const text = await r.text();
  if(!r.ok){
    msg.textContent = text;
    msg.className = "set-msg set-msg-bad";
    return;
  }
  let res = {};
  try{ res = JSON.parse(text); }catch(e){}
  // 改的是磁盘上的配置，运行中的实例不会自己去读它。
  // 这句话必须说出来：不说的话，用户改完看到状态区没变会以为保存失败。
  msg.textContent = (res.restartRequired ? t("set.saved.restart") : t("set.saved"))
    + (res.changed && res.changed.length ? "  (" + res.changed.join(", ") + ")" : "");
  msg.className = "set-msg set-msg-ok";
  SET_DIRTY.clear();
  await loadSettings();
}

async function reloadSettings(){
  const r = await fetch("/ui/api/settings/reload", { method:"POST" });
  if(!r.ok){ $("set-msg").textContent = await r.text(); return; }
  await loadSettings();
}

// -- file browsing ------------------------------------------
async function refreshStats(){
  try{
    const r = await fetch("/ui/api/overview");
    if(r.status === 401){ showGate("login"); return; }
    const d = await r.json();
    lastStats = d;
    renderStats(d);
  }catch(e){}
}

// renderStats 从快照画头部统计。
function renderStats(d){
  $("stats").innerHTML = `<b>${esc(String(d.docs))}</b> ${esc(t("shell.blocks"))} &middot; <b>${esc(String(d.terms))}</b> ${esc(t("shell.terms"))} &middot; v${esc(String(d.version))}`;
}

// 全局 Esc 退出过滤态。
//
// 早先只有搜索框自己的 onkeydown 处理 Esc——「某天」视图里焦点不在
// 那个输入框上（用户刚点完日期），按 Esc 什么也不会发生。
// 绑在 document 上，不管焦点在哪都能退。
document.addEventListener("keydown", e => {
  if(e.key !== "Escape") return;
  if(!searching) return;
  // Esc 在输入框里也常见于「清空当前输入」，别抢它。
  // day-q 以前是唯一的放行例外（那时它是原生 date 控件，没法自己处理
  // Esc）。现在它是普通 text input，和搜索框一样有自己的 onkeydown，
  // 所以这个例外不需要了——留着反而会让人误以为它特殊。
  const el = e.target;
  if(el && (el.tagName === "INPUT" || el.tagName === "TEXTAREA")) return;
  clearSearch();
});

// doDay 列出某一天的全部记录，跨 thought / record / fact / 根目录。
//
// 记忆按层存放，而「这一天干了什么」是跨层的问题。直接点根目录的
// 2026-11-28/ 只会看到 1 个文件——当天的 1423 条散在四个父目录下。
// renderDay 画某天视图。同样抽出来供语言切换重画。
function renderDay(rows){
  const el = $("tree");
  if(!rows || !rows.length){ el.innerHTML = '<div class="empty">' + esc(t("tree.day.none")) + '</div>'; return; }
  // 按 分支 → 层 分组，全部展开（这是查看视图，不涉及树的懒加载状态）
  const groups = new Map();
  for(const x of rows){
    const k = (x.branch || "?") + " · " + (x.layer || "root");
    if(!groups.has(k)) groups.set(k, []);
    groups.get(k).push(x);
  }
  let html = "";
  for(const [k, list] of groups){
    html += `<div class="day-group">${esc(k)} (${list.length})</div>`;
    html += list.map(x => `
      <div class="node hit" data-addr="${esc(x.addr)}" data-tp="${esc(x.addr)}" data-kind="file">
        <span class="icon">&#128196;</span>
        <span class="nm">${esc(x.name || x.path)}</span>
        <span class="sz">${x.size > 1024 ? (x.size/1024).toFixed(1)+"K" : x.size+"B"}</span>
      </div>`).join("");
  }
  el.innerHTML = html;
}

async function doDay(){
  closeCal();
  const el = $("tree");
  const date = $("day-q").value.trim();
  if(!date){ el.innerHTML = '<div class="empty">' + esc(t("tree.day.nodate")) + '</div>'; return; }
  searching = true; filterMode = "day";  // 复用搜索态：阻止 loadTree 覆盖这块区域
  $("tree-head-label").innerText = t("tree.day.head", {date});
  $("tree-back").classList.remove("hidden");
  el.innerHTML = '<div class="empty">' + esc(t("common.loading")) + '</div>';
  try{
    const r = await fetch("/api?action=day&date=" + encodeURIComponent(date));
    if(r.status === 401){ showGate("login"); return; }
    if(!r.ok){ el.innerHTML = '<div class="empty">' + esc(await r.text()) + '</div>'; return; }
    const rows = await r.json();
    lastDay = {date, rows};
    renderDay(rows);
  }catch(e){ el.innerHTML = '<div class="empty">' + esc(String(e)) + '</div>'; }
}

// renderHits 画搜索结果。抽出来是为了语言切换时能重画同一批数据。
function renderHits(hits){
  const el = $("tree");
  if(!hits || !hits.length){ el.innerHTML='<div class="empty">' + esc(t("tree.nomatch")) + '</div>'; return; }
  // 搜索结果也渲染进 #tree，所以同一个委托监听就能点开——
  // 不再拼 inline onclick（地址里的引号会把属性截断）。
  el.innerHTML = hits.map(h => `
    <div class="node hit" data-addr="${esc(h.addr)}" data-tp="${esc(h.addr)}" data-kind="file">
      <span class="icon">&#128196;</span>
      <span class="nm">${esc(h.addr)}</span>
      <span class="score">${(h.score||0).toFixed(1)}</span>
    </div>`).join("");
}

async function doSearch(){
  const seq = ++searchSeq;
  const q = $("q").value.trim();
  if(!q){ clearSearch(); return; }
  searching = true; filterMode = "search";
  const el = $("tree");
  $("tree-head-label").innerText = t("tree.searching");
  $("tree-back").classList.remove("hidden");
  el.innerHTML = '<div class="empty">' + esc(t("tree.searching.now")) + '</div>';
  try{
    // Admin search uses the admin API so it never shares the agent channel credentials.
    const r = await fetch("/ui/api/search?q=" + encodeURIComponent(q));
    if(seq !== searchSeq || !searching) return;   // 已被 Esc/新搜索取代
    if(!r.ok){ el.innerHTML = '<div class="empty">' + esc(t("tree.searchfail", {err: await r.text()})) + '</div>'; return; }
    const d = await r.json();
    if(seq !== searchSeq || !searching) return;
    const hits = d.hits || [];
    lastHits = hits;
    renderHits(hits);
  }catch(e){ el.innerHTML = '<div class="empty">' + esc(t("tree.searchfail", {err: e})) + '</div>'; }
}

// clearSearch 退出「搜索 / 某天」视图，回到目录树。
//
// 两个视图共用 #tree 与 searching 标志，所以退出也必须是同一个动作：
// 分开写迟早会有一个漏掉某个标志位，症状是「树回来了但点不动」。
function clearSearch(){
  $("q").value = ""; searching = false; filterMode = null;
  $("tree-head-label").innerText = t("tree.head");
  $("tree-back").classList.add("hidden");
  loadTree();
}

// 目录树是**懒加载**的：一次只取一层。
//
// 首屏只拿分支根（几个节点），点开某个目录才去取它的子项。
// 旧实现一次要 /api?action=tree 全量 11 MB（26,000+ 条），
// 浏览器把每个叶子都建成 DOM，页面直接卡死。
//
// 每个节点自带 branch 与 path（服务端给的），所以这里不用从祖先
// 继承上下文——少一层传参就少一处「树看着对、请求取错分支」的错。
let treeData = null;

// 渲染出来的 DOM 里只有 treePath，拿不到节点对象本身。
// 索引一层，点开目录时用它找回节点（节点身上带着 branch/path，
// 也就是请求这一层所需的全部信息）。
const nodeIndex = new Map();

function indexNodes(nodes, prefix){
  for(const n of nodes){
    const p = prefix ? prefix + "/" + n.name : n.name;
    nodeIndex.set(p, n);
    if(n.children && n.children.length) indexNodes(n.children, p);
  }
}

// rootsSeen 记住哪些分支根已经「默认展开过」一次。
//
// 根层要默认展开（否则打开面板只看到几个折起来的名字），但又不能
// 强制展开——用户点了折叠就该折。所以初次见到时展开一次，之后只认
// expanded。展开意味着**同时**要把它这一层取回来（懒加载）。
const rootsSeen = new Set();

function renderRoots(){
  const el = $("tree");
  const roots = treeData;
  if(!roots || !roots.length){ el.innerHTML='<div class="empty">' + esc(t("common.empty")) + '</div>'; return; }
  nodeIndex.clear();
  indexNodes(roots, "");
  el.innerHTML = roots.map(x => renderNode(x, "", 0, true)).join("");
}

function toggleDir(treePath, el){
  const node = nodeIndex.get(treePath);
  return toggle(treePath, node);
}

// 树的点击全部走这一个监听（事件委托）。
//
// 为什么不用每个节点自己的 onclick：
//   1. 用户内容（文件名/路径）拼进 onclick 的字符串字面量，一个单引号
//      就能截断属性，整行 HTML 错位——表现就是「点击错乱，点 A 打开 B」；
//   2. 每次 renderRoots 都重建 innerHTML，逐个绑定既慢又容易漏。
// 委托一次绑在容器上，节点怎么重建都不用管。
function initTreeClicks(){
  const tree = $("tree");
  if(!tree || tree.dataset.clickBound === "1") return;
  tree.dataset.clickBound = "1";
  tree.addEventListener("click", function(e){
    const el = e.target.closest(".node");
    if(!el) return;
    const tp = el.dataset.tp;
    if(el.dataset.kind === "dir"){
      toggleDir(tp, el);
      return;
    }
    if(el.dataset.addr) openFile(el.dataset.addr, tp);
  });
}

// primeNodes 把首次见到的节点展开一次；分支节点同时取回它那一层。
//
// 只做一次：之后用户点折叠就真的折叠，不会再被自动展开。
// 组节点（项目）本身没有 branch、也不 lazy，它的 children 就在响应里，
// 所以这里只往下走一层、不请求。
async function primeNodes(nodes, prefix){
  // 只处理两层：项目组 → 分支。**绝不往下递归**。
  //
  // 上一版这里无条件递归 children，于是加载完分支的第一层后，又把那些
  // 目录一个个展开、再去取它们的孩子……一路钻到叶子：
  // 首屏几百上千个请求，浏览器直接 ERR_INSUFFICIENT_RESOURCES。
  // 那不是懒加载，那是把「一次 11 MB」换成了「一千次请求」。
  //
  // 现在的规则：组节点（没有 branch）往下走一层；分支节点只取自己这一层，
  // 它下面的目录要等用户点开——这才是「看得见的才加载」。
  await Promise.all((nodes || []).map(async (n) => {
    const tp = prefix ? prefix + "/" + n.name : n.name;
    if(rootsSeen.has(tp)) return;
    rootsSeen.add(tp);
    if(n.lazy && n.branch){
      await loadLayer(n);
      if(n.loaded) expanded.add(tp);   // 取到了才展开，取不到保持折叠
      return;                          // 分支到此为止，不下钻
    }
    expanded.add(tp);                  // 组节点：直接展开
    if(n.children && n.children.length) await primeNodes(n.children, tp);
  }));
}

async function loadTree(){
  if(searching) return;
  const seq = ++treeSeq;
  try{
    const r = await fetch("/api?action=tree");
    if(seq !== treeSeq) return;            // 已经有更新的一次加载
    if(r.status === 401){ showGate("login"); return; }
    treeData = await r.json();
    // 重新加载 = 一棵全新的树，三份状态必须一起重置。
    //
    // 不清的后果（实测必现）：退出搜索后 treeData 换成没有 children 的
    // 新对象，而 expanded 里还记着「这些路径是展开的」——下一次点击
    // 命中「已展开」分支，把它删掉再渲染，用户看到的就是「点了没反应，
    // 要再点一下」。rootsSeen 不清则分支层再也不会被预取。
    expanded.clear();
    rootsSeen.clear();
    nodeIndex.clear();
    // 首次见到的节点：展开它；分支节点还要取回这一层（懒加载）。
    //
    // 根层现在是「项目 → 分支」两层，所以这里要递归下去，并且用
    // treePath（带父前缀）而不是 name 做键——不同项目下同名分支
    // 用 name 做键会互相顶掉。
    await primeNodes(treeData, "");
    renderRoots();
  }catch(e){ $("tree").innerHTML='<div class="empty">' + esc(t("tree.loadfailed")) + '</div>'; }
}

// loadLayer 取一个目录的直接子项，填进节点本身。
//
// 只在第一次点开时请求一次；之后展开/折叠都只重渲染内存里的数据。
// loading 是「请求进行中」的互斥标志，**由 loadLayer 自己设置**。
//
// 这里踩过一个自锁：toggle 为了先画出「正在取」，在调用前就设了
// node.loading = true，而 loadLayer 第一行正是拿它当「已经有请求在跑」
// 判据 —— 于是直接 return，子项永远不加载。表现是点击毫无反应。
//
// 正确分工：调用方只声明「我要它开着」，loading 与首次渲染由 loadLayer
// 负责（onStart 回调）。
async function loadLayer(node, onStart){
  if(!node || !node.lazy || node.loaded || node.loading) return;
  node.loading = true;
  if(onStart){ try{ onStart(); }catch(e){} }
  const q = "/api?action=tree&branch=" + encodeURIComponent(node.branch || "")
          + "&path=" + encodeURIComponent(node.path || "");
  try{
    const r = await fetch(q);
    if(r.status === 401){ showGate("login"); node.loading = false; return; }
    // 失败不设 loaded。
    //
    // loaded 的含义是「真的取到过」，用它表达失败会把一次 500 / 网络抖动
    // 固化成「这个目录永远是空的」：箭头朝下、里面没东西，而且再点也不
    // 重试（toggle 看 !node.loaded 才加载）。清 loading 就够了，下次点击
    // 自然会重试。
    if(!r.ok){ node.loading = false; return; }
    const roots = await r.json();
    const hit = (roots || []).find(x => (x.branch || "") === (node.branch || ""));
    node.children = (hit && hit.children) ? hit.children : [];
    node.loaded = true;
    // 服务端也可能告诉我们这里其实没有直接子项（空目录），
    // 那就当已经加载过，不要每次点开都再请求一遍。
  }catch(e){
    // 同上：异常不是「空目录」，保持未加载状态，允许重试。
  }finally{
    node.loading = false;
  }
}

// esc 转义要进 DOM 的文本与属性值。
//
// 名字是用户内容：记忆文件名可以是 `owner's-notes.md`、`<草稿>.md`。
// 这些字符直接拼进 HTML 会把标签结构撑坏——不是「显示得难看」，
// 而是后面的节点错位，于是点 A 打开 B。
function esc(v){
  return String(v == null ? "" : v).replace(/[&<>"']/g, c => (
    {"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[c]
  ));
}

function renderNode(n, pathPrefix, depth, isRoot){
  const treePath = pathPrefix ? pathPrefix + "/" + n.name : n.name;
  const pad = "padding-left:" + (8 + depth*14) + "px";
  if(n.type === "dir"){
    // 展开与否**只看 expanded**，不再给根节点特权。
    //
    // 上一版给根节点开了短路特权（深度为零就恒展开）：于是点它想折叠时，
    // 下一次渲染又强制展开——「点开后合不上」。
    // 默认展开由 rootsSeen 在首次出现时做一次，之后完全听用户的。
    // 展开 = 「用户要它开着」并且「内容在，或者正在取」。
    //
    // 只看 expanded 不够：加载失败时 expanded 为真、children 为空，
    // 箭头朝下却什么都没有。但只看 children 也不够：加载中的那一瞬
    // children 还没到，箭头会停在 ▶ ——用户看到的就是「点了没反应」，
    // 于是再点一下，而那一击正好把刚展开的折回去。
    // 这两半都踩过，所以条件必须同时容纳 loading。
    const isOpen = expanded.has(treePath) && (n.children !== undefined || n.loading === true);
    const isLoading = n.loading === true;
    // 不再写 inline onclick：那等于把用户内容拼进 JS 字符串字面量里，
    // 一个单引号就能让整个属性失效、后面的 DOM 跟着错位（点 A 打开 B）。
    // 改成 data 属性 + 事件委托（见 initTree Clicks）。
    let html = `<div class="node dir" style="${pad}" data-tp="${esc(treePath)}" data-kind="dir">
      <span class="caret">${isLoading ? "&#8230;" : (isOpen ? "&#9660;" : "&#9654;")}</span>
      <span class="icon">&#128193;</span><span class="nm">${esc(n.name)}</span></div>`;
    if(isOpen && n.children){ html += n.children.map(c => renderNode(c, treePath, depth+1, false)).join(""); }
    return html;
  }
  const tags = [];
  if(n.inject) tags.push('<span class="tg t-inj">inject</span>');
  if(n.index === false) tags.push('<span class="tg t-no">no index</span>');
  if(n.recall === false) tags.push('<span class="tg t-no">unreadable</span>');
  const tagHtml = tags.length ? `<span class="tags">${tags.join("")}</span>` : "";
  const size = n.size > 1024 ? (n.size/1024).toFixed(1)+"K" : n.size+"B";
  return `<div class="node ${currentAddr===n.addr?'active':''}" style="${pad}" data-addr="${esc(n.addr)}" data-tp="${esc(treePath)}" data-kind="file">
    <span class="caret"></span><span class="icon">&#128196;</span>
    <span class="nm">${esc(n.name)}</span>${tagHtml}<span class="sz">${size}</span></div>`;
}

async function toggle(treePath, node){
  if(expanded.has(treePath)){
    expanded.delete(treePath);
    renderRoots();
    return;
  }
  // 点下去就展开，并且立刻画出「正在取」的 ⋯；取到了再填内容，
  // 取不到就收回展开态。
  //
  // 这条路径被改过两次，两次都是错的，错法不同：
  //   ① 最初「先 add 再 await 但不在中途渲染」——状态已展开、DOM 还是旧的，
  //      用户看到没反应就再点一次，第二次进来 expanded 为真于是折回去。
  //   ② 后来改成「await 完才 add」——状态一致了，但加载期间**零反馈**，
  //      同样诱使用户连点；而连点的第二次点击正好把刚展开的折回去。
  // 正确的做法是让「一次点击」立刻产生可见的变化：先展开、先画 loading，
  // 内容到了再填。失败时回滚成折叠，不让箭头朝下却空着。
  if(node && node.lazy && !node.loaded){
    expanded.add(treePath);
    // loading 由 loadLayer 设置，这里只把「我要它开着」说清楚，
    // 并让它在设好标志之后立刻重画一次（那时箭头就能显示 ⋯）。
    await loadLayer(node, renderRoots);
    if(!node.loaded){
      expanded.delete(treePath); // 取不到就收回，别让箭头朝下却空着
    }
    renderRoots();
    return;
  }
  expanded.add(treePath);
  renderRoots();
}

async function openFile(path, shown){
  const seq = ++fileSeq;
  currentAddr = path;
  $("title").innerText = shown || path;
  $("viewer").innerText = t("viewer.reading");
  $("meta").innerHTML = "";
  try{
    const r = await fetch("/api?action=read&addr=" + encodeURIComponent(path));
    if(seq !== fileSeq) return;                 // 用户已经点了别的文件
    if(!r.ok){ $("viewer").innerText = t("viewer.readfail", {err: await r.text()}); markActiveNode(); return; }
    const d = await r.json();
    if(seq !== fileSeq) return;
    const parsed = parseFrontmatter(d.content);
    renderMeta(parsed.meta);
    $("viewer").innerText = parsed.body || t("viewer.empty")
  }catch(e){ $("viewer").innerText = t("viewer.readfail", {err: e}); }
  // 只更新高亮，**不重载树**。
  //
  // 这里原本调的是整树重载，等于每打开一篇文档就重新走一遍懒加载：
  // treeData 被换成一批没有 children 的新对象，isOpen 要求
  // 「children 存在」于是全部判为折叠——用户看到的现象就是
  // 「点开文档，树全收起来了」。而且每点一次文档还白跑一个请求。
  markActiveNode();
}

// 管理页表格的按钮全部走委托：表格只负责渲染行，动作由 data-act 声明。
//
// 为什么不能沿用 inline onclick：那等于把用户内容（身份、项目、分支、
// note）拼进 JS 字符串字面量，一个单引号就能截断属性——树视图踩过
// 「点 A 打开 B」，这里会「删掉错误的 ACL 规则」。esc() 又不能直接用在
// onclick 里（转义后引号语义就没了），所以属性与事件必须一起换。
function bindTableActions(){
  document.querySelectorAll("table").forEach(tb => {
    if(tb.dataset.bound === "1") return;
    tb.dataset.bound = "1";
    tb.addEventListener("click", e => {
      const btn = e.target.closest("button[data-act]");
      if(!btn) return;
      let args = [];
      try { args = JSON.parse(btn.dataset.args || "[]"); } catch(err) { return; }
      const fn = window[btn.dataset.act];
      if(typeof fn === "function") fn.apply(null, args);
    });
  });
}

// parseFrontmatter 拆出正文开头的 YAML 头。
//
// 记忆文件的第一段就是元数据（source / endpoint / created / session /
// layer），而面板此前把它当正文一起塞进 <pre> 里、#meta 那行永远是空的——
// 于是「这条属于哪个会话」只能靠人在正文里肉眼找。
//
// 双层是真实存在的形态（导入的切片有时带两层），所以循环剥。
function parseFrontmatter(text){
  const meta = {};
  let body = String(text == null ? "" : text);
  for (let i = 0; i < 2; i++){
    if (!body.startsWith("---\n")) break;
    const end = body.indexOf("\n---\n", 3);
    if (end < 0) break;
    for (const line of body.slice(4, end).split("\n")) {
      const c = line.indexOf(":");
      if (c > 0) {
        const k = line.slice(0, c).trim();
        const v = line.slice(c + 1).trim();
        if (k && !(k in meta)) meta[k] = v;
      }
    }
    body = body.slice(end + 5);
  }
  return { body, meta };
}

// renderMeta 把元数据摆到正文上方。session 单独高亮：它是「这条属于哪次
// 对话」的唯一线索。
function renderMeta(meta){
  const keys = Object.keys(meta);
  if (!keys.length) { $("meta").innerHTML = ""; return; }
  $("meta").innerHTML = keys.map(k => {
    const cls = k === "session" ? "kv session" : "kv";
    return `<span class="${cls}"><b>${esc(k)}</b>${esc(meta[k])}</span>`;
  }).join("");
}

// markActiveNode 把当前打开的文件在树上标出来。
//
// 直接改 class，不重渲染：搜索结果与展开状态都留在原处。
function markActiveNode(){
  document.querySelectorAll("#tree .node").forEach(el => {
    el.classList.toggle("active", el.dataset.addr !== undefined && el.dataset.addr === currentAddr);
  });
}

// -- permissions and credentials ----------------------------
async function loadAdmin(){
  await loadOverview();
  await loadTokens();
  await loadGrants();
  await loadACL();
}

async function loadACL(){
  try {
    const res = await fetch("/ui/api/acl");
    if(res.status === 401){ showGate("login"); return; }
    if(!res.ok){ $("acl").innerHTML = `<tr><td class="warn">${esc(t("acl.loadfailed", {err: await res.text()}))}</td></tr>`; return; }
    const d = await res.json();
    lastACL = d;
    renderACL(d);
  } catch(e){
    $("acl").innerHTML = `<tr><td class="warn">${esc(t("acl.loaderror", {err: e.message}))}</td></tr>`;
  }
}

// renderACL 从快照画 ACL 表。
function renderACL(d){
    if(d.error){ $("acl").innerHTML = `<tr><td class="muted">${esc(d.error)}</td></tr>`; return; }
    const rows = (d.rules||[]).map(r => {
      const br = r.branch ? `<code>${esc(r.branch)}</code>` : `<span class="muted">${esc(t("acl.all"))}</span>`;
      const adm = r.admin ? ` <span class="warn">${esc(t("acl.admin"))}</span>` : '';
      const note = r.note ? `<span class="muted" style="margin-left:6px">${esc(r.note)}</span>` : '';
      const brVal = r.branch || "";
      return `<tr>
        <td><code>${esc(r.user)}</code></td>
        <td><code>${esc(r.project)}</code></td>
        <td>${br}</td>
        <td><code>${esc(r.perm||"-")}${adm}</code></td>
        <td>${note}</td>
        <td><button class="btn-sm" data-act="aclRm" data-args="${esc(JSON.stringify([r.user, r.project, brVal]))}">${esc(t("acl.delete"))}</button></td>
      </tr>`;
    }).join("");
    $("acl").innerHTML = `<tr><th>${esc(t("acl.th.identity"))}</th><th>${esc(t("acl.th.project"))}</th><th>${esc(t("acl.th.branch"))}</th><th>${esc(t("acl.th.perm"))}</th><th>${esc(t("acl.th.note"))}</th><th></th></tr>`
      + (rows || `<tr><td colspan="6" class="muted">${esc(t("acl.none"))}</td></tr>`);
    bindTableActions();
}

async function aclPut(){
  const user = $("acl-user").value.trim();
  const proj = $("acl-project").value.trim();
  const branch = $("acl-branch").value.trim();
  const perm = $("acl-perm").value.trim();
  const note = $("acl-note").value.trim();
  const admin = $("acl-admin").checked;
  if(!user){ alert(t("acl.err.user")); return; }
  if(!admin && (!proj || !perm)){ alert(t("acl.err.projperm")); return; }
  $("acl-out").textContent = t("acl.saving");
  const r = await fetch("/ui/api/acl/put", {
    method:"POST", headers:{"Content-Type":"application/json"},
    body: JSON.stringify({user, project: proj || "*", branch, perm, admin, note})
  });
  if(!r.ok){ $("acl-out").textContent = t("acl.failed", {err: await r.text()}); return; }
  $("acl-out").textContent = t("acl.saved");
  setTimeout(() => { $("acl-out").textContent = ""; }, 2500);
  $("acl-branch").value = ""; $("acl-perm").value = ""; $("acl-note").value = ""; $("acl-admin").checked = false;
  await loadACL();
}

async function aclRm(user, project, branch){
  if(!confirm(t("acl.confirm", {user, project, branch: branch || "*"}))) return;
  const r = await fetch("/ui/api/acl/rm", {
    method:"POST", headers:{"Content-Type":"application/json"},
    body: JSON.stringify({user, project, branch})
  });
  if(!r.ok){ alert(t("acl.delfailed", {err: await r.text()})); return; }
  await loadACL();
}

async function loadOverview(){
  try{
    const d = await (await fetch("/ui/api/overview")).json();
    lastOverview = d;
    renderOverview(d);
  }catch(e){ $("overview").textContent = t("admin.loadfailed", {err: e}); }
}

// renderOverview 从快照画概览（语言切换时重画同一份数据）。
function renderOverview(d){
    const pend = Object.keys(d.pending || {});
    $("overview").innerHTML = `
      <div>${t("ov.line1", {version: d.version, listen: d.listen, branch: d.default_branch})}</div>
      <div>${t("ov.line2", {docs: d.docs, terms: d.terms, sessions: d.sessions, ttl: d.session_ttl})}</div>
      <div>${esc(t("ov.auth"))} <span class="${d.enforce_auth?'good':'warn'}">${esc(t(d.enforce_auth?'ov.on':'ov.off'))}</span>
        ${d.enforce_auth?'':'<span class="warn">- ' + esc(t("ov.loopback")) + '</span>'}</div>
      <div>${esc(t("ov.pending"))} ${pend.length? pend.map(p=>`<code>${esc(p)}</code>=${esc(String(d.pending[p]))}`).join(" ") : esc(t("ov.pending.none"))}</div>`;
}

async function loadTokens(){
  const r = await fetch("/ui/api/tokens");
  if(r.status === 401){ showGate("login"); return; }
  if(!r.ok){ $("tokens").innerHTML = `<tr><td class="bad">${esc(await r.text())}</td></tr>`; return; }
  const d = await r.json();
  lastTokens = d;
  renderTokens(d);
}

// renderTokens 从快照画凭证表。
function renderTokens(d){
  // 注意变量名是 tk 不是 t：t 是 i18n 的翻译函数。
  // 早先这里用 t 当 token 的循环变量，等于在回调里把翻译函数整个遮蔽掉——
  // 那种写法不报错，只会让 t("cred.unknown") 变成「把字符串当函数调」，
  // 或者在别的地方静默取到 token 的字段。名字必须分开。
  const rows = (d.tokens||[]).map(tk => {
    const cap = tk.cap_known ? `<code>${esc(tk.cap || t("cred.unrestricted"))}</code>` : `<span class="warn">${esc(t("cred.unknown"))}</span>`;
    const mount = tk.mount_known
      ? (tk.mount && tk.mount.length ? tk.mount.map(m=>`<code>${esc(m.project)}${m.branch?"@"+esc(m.branch):""}=${esc(m.at||"/")}${m.cap?":"+esc(m.cap):""}</code>`).join(" ") : `<span class="muted">${esc(t("cred.allns"))}</span>`)
      : `<span class="warn">${esc(t("cred.unknown"))}</span>`;
    const state = tk.revoked ? `<span class="bad">${esc(t("cred.revoked"))}</span>` : (tk.expired ? `<span class="warn">${esc(t("cred.expired"))}</span>` : `<span class="good">${esc(t("cred.valid"))}</span>`);
    const exp = tk.exp ? new Date(tk.exp*1000).toLocaleString() : t("cred.never");
    const act = tk.revoked
      ? `<button class="btn-sm" data-act="revokeToken" data-args="${esc(JSON.stringify([tk.jti, true]))}">${esc(t("cred.restore"))}</button>`
      : `<button class="btn-sm" data-act="revokeToken" data-args="${esc(JSON.stringify([tk.jti, false]))}">${esc(t("cred.revoke"))}</button>`;
    return `<tr>
      <td><code>${esc(tk.name)}</code>${tk.gated?` <span class="warn">${esc(t("cred.gated", {bits: tk.gated}))}</span>`:''}</td>
      <td>${esc(tk.sub)}</td><td>${cap}</td><td>${mount}</td>
      <td>${state}</td><td>${esc(exp)}</td>
      <td><code>${esc(tk.jti)}</code></td><td>${act}</td></tr>`;
  }).join("");
  $("tokens").innerHTML = `<tr><th>${esc(t("cred.th.cred"))}</th><th>${esc(t("cred.th.user"))}</th><th>${esc(t("cred.th.cap"))}</th><th>${esc(t("cred.th.mount"))}</th><th>${esc(t("cred.th.state"))}</th><th>${esc(t("cred.th.expires"))}</th><th>${esc(t("cred.th.jti"))}</th><th></th></tr>`
    + (rows || `<tr><td colspan="8" class="muted">${esc(t("cred.none"))}</td></tr>`);
  if(d.errors && d.errors.length){
    $("tokens").innerHTML += `<tr><td colspan="8" class="bad">${esc(d.errors.join("; "))}</td></tr>`;
  }
  const sel = $("gr-jti");
  sel.innerHTML = (d.tokens||[]).filter(tk=>tk.gated && !tk.revoked)
    .map(x=>`<option value="${esc(x.jti)}">${esc(x.name)} [${esc(t("cred.gated", {bits: x.gated}))}] (${esc(x.jti)})</option>`).join("")
    || `<option value="">${esc(t("cred.nogated"))}</option>`;
  bindTableActions();
}

async function mintToken(){
  // Structured mount fields, no shorthand parsing.
  //
  // The old free-text field tried to parse "project=/:rw@branch" and silently
  // mangled anything it did not expect - and an unparsed value became an empty
  // mount table, which the token model reads as "all namespaces". A typo must
  // never widen a credential.
  const mounts = collectMounts();
  if(mounts.length === 0){
    $("mint-out").textContent = t("cred.mint.needmount");
    return;
  }
  const body = {
    user: $("nt-user").value.trim(),
    name: $("nt-name").value.trim(),
    cap: $("nt-cap").value.trim(),
    expires_hours: parseInt($("nt-hours").value || "0", 10) || 0,
    gated: $("nt-gated").value.trim(),
    mounts: mounts,
  };
  const r = await fetch("/ui/api/tokens/mint", {
    method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify(body)
  });
  const txt = await r.text();
  if(!r.ok){ $("mint-out").textContent = t("cred.mint.failed", {err: txt}); return; }
  const d = JSON.parse(txt);
  $("mint-out").textContent = t("cred.mint.ok", {name: d.name, jti: d.jti, token: d.token});
  await loadTokens();
}

// 多挂载点：模板行 + 「+ add mount」复制一行。每一行是完整的挂载声明。
function addMountRow(){
  const tpl = document.querySelector("#nt-mount-rows");
  const tr = document.createElement("tr");
  tr.className = "mount-row";
  // 占位符走 t()：这些 input 是运行时建的，data-i18n 扫不到它们；
  // 写死英文会让「新加的那一行」在中文界面里单独变英文。
  tr.innerHTML = `
    <td><input class="mr-project" placeholder="${esc(t("cred.mount.ph.project"))}" style="width:200px"></td>
    <td><input class="mr-at" placeholder="${esc(t("cred.mount.ph.at"))}" style="width:160px"></td>
    <td><input class="mr-branch" placeholder="${esc(t("cred.mount.ph.branch"))}" style="width:200px"></td>
    <td><input class="mr-path" placeholder="${esc(t("cred.mount.ph.path"))}" style="width:260px"></td>
    <td><input class="mr-cap" placeholder="${esc(t("cred.mount.ph.cap"))}" style="width:110px"></td>
    <td><button onclick="this.closest('tr').remove()" style="width:auto">&#10005;</button></td>`;
  tpl.appendChild(tr);
}


// collectMounts 收集首行 + 模板行里所有填了 project 的挂载。
// 空 project 的行静默忽略；project 填了但为无效值的由后端校验报错。
function collectMounts(){
  const out = [];
  const first = $("nt-mount-project").value.trim();
  if(first){
    out.push({
      project: first,
      at: $("nt-mount-at").value.trim() || "/",
      branch: $("nt-mount-branch").value.trim(),
      path: $("nt-mount-path").value.trim(),
      cap: $("nt-mount-cap").value.trim(),
    });
  }
  document.querySelectorAll("#nt-mount-rows .mount-row").forEach(tr => {
    const p = tr.querySelector(".mr-project").value.trim();
    if(!p) return;
    out.push({
      project: p,
      at: tr.querySelector(".mr-at").value.trim() || "/",
      branch: tr.querySelector(".mr-branch").value.trim(),
      path: tr.querySelector(".mr-path").value.trim(),
      cap: tr.querySelector(".mr-cap").value.trim(),
    });
  });
  return out;
}

async function revokeToken(jti, undo){
  const r = await fetch("/ui/api/tokens/revoke", {
    method:"POST", headers:{"Content-Type":"application/json"},
    body: JSON.stringify({jti: jti, undo: !!undo})
  });
  if(!r.ok){ alert(t("grant.opfailed", {err: await r.text()})); }
  await loadTokens(); await loadGrants();
}

async function loadGrants(){
  const r = await fetch("/ui/api/grants");
  if(r.status === 401){ showGate("login"); return; }
  if(!r.ok){ $("grants").innerHTML = `<tr><td class="bad">${esc(await r.text())}</td></tr>`; return; }
  const d = await r.json();
  lastGrants = d;
  renderGrants(d);
}

// renderGrants 从快照画临时授权表。
function renderGrants(d){
  const rows = (d.grants||[]).map(g => {
    const exp = g.expires ? new Date(g.expires*1000).toLocaleString() : t("grant.noexpiry");
    const st = g.expired ? `<span class="warn">${esc(t("grant.expired"))}</span>` : `<span class="good">${esc(t("grant.active"))}</span>`;
    return `<tr><td><code>${esc(g.name||"?")}</code></td><td><code>${esc(g.jti)}</code></td>
      <td><code>${esc(g.project)}</code></td><td><code>${esc(g.branch)}</code></td>
      <td><code>${esc(g.cap)}</code></td><td>${st}</td><td>${esc(exp)}</td>
      <td><button class="btn-sm" data-act="revokeGrant" data-args="${esc(JSON.stringify([g.jti, g.project, g.branch]))}">${esc(t("grant.revoke"))}</button></td></tr>`;
  }).join("");
  $("grants").innerHTML = `<tr><th>${esc(t("grant.th.cred"))}</th><th>${esc(t("grant.th.jti"))}</th><th>${esc(t("grant.th.project"))}</th><th>${esc(t("grant.th.branch"))}</th><th>${esc(t("grant.th.bits"))}</th><th>${esc(t("grant.th.state"))}</th><th>${esc(t("grant.th.expires"))}</th><th></th></tr>`
    + (rows || `<tr><td colspan="8" class="muted">${esc(t("grant.none"))}</td></tr>`);
  bindTableActions();
}

async function addGrant(){
  const body = {
    jti: $("gr-jti").value,
    project: $("gr-proj").value.trim(),
    branch: $("gr-branch").value.trim(),
    cap: $("gr-cap").value.trim(),
    minutes: parseInt($("gr-min").value || "0", 10) || 0,
  };
  if(!body.jti || !body.project){ alert(t("grant.err.sel")); return; }
  if(!body.cap){ alert(t("grant.err.bits")); return; }
  const r = await fetch("/ui/api/grants/grant", {
    method:"POST", headers:{"Content-Type":"application/json"}, body: JSON.stringify(body)
  });
  if(!r.ok){ alert(t("grant.failed", {err: await r.text()})); return; }
  $("gr-proj").value = ""; $("gr-branch").value = ""; $("gr-cap").value = ""; $("gr-min").value = "";
  await loadGrants();
}

async function revokeGrant(jti, project, branch){
  const r = await fetch("/ui/api/grants/revoke", {
    method:"POST", headers:{"Content-Type":"application/json"},
    body: JSON.stringify({jti: jti, project: project, branch: branch})
  });
  if(!r.ok){ alert(t("grant.revokefailed", {err: await r.text()})); }
  await loadGrants();
}

async function runGC(){
  $("gc-out").textContent = t("admin.gc.running");
  let r;
  try {
    r = await fetch("/ui/api/gc", {method:"POST"});
  } catch(e){
    // 网络断/服务重启：不接住的话这里永远停在 "repacking..."，
    // 用户以为还在跑。失败必须落地成一个看得见的结果。
    $("gc-out").textContent = t("admin.gc.failed", {err: e});
    return;
  }
  if(r.status === 401){ showGate("login"); return; }
  if(!r.ok){ $("gc-out").textContent = t("admin.gc.failed", {err: await r.text()}); return; }
  const d = await r.json();
  $("gc-out").textContent = (d.results||[]).map(x =>
    x.error ? t("admin.gc.lineerr", {project: x.project, err: x.error})
            : t("admin.gc.line", {project: x.project, objects: x.objects, removed: x.removed})
  ).join("\n") || t("admin.gc.none");
}

// ---- 自绘日期选择器 ----
//
// 为什么不用 <input type="date">：Chrome 那个控件只跟浏览器自身的 UI
// 语言走，lang 属性完全不认（实测 en/zh-Hans/zh-Hant/ja/de 六种全渲染成
// 同一格式）。页面选英文、控件写「年/月/日」，靠属性修不掉，只能自己画。
//
// 但仍然保留手键：输入框是 text，用户可以照 YYYY-MM-DD 直接敲。
// 自绘控件是为了「看得懂」，不是为了强迫用户点。
let calCursor = null;   // 日历当前显示的年月 {y, m}（m 为 0-11）

const pad2 = n => String(n).padStart(2, "0");
const isoOf = d => d.getFullYear() + "-" + pad2(d.getMonth()+1) + "-" + pad2(d.getDate());

// 周一还是周日起始跟着语言走：中文习惯周一起，英文习惯周日起。
// 用 firstDayOffset 而不是把整个星期表反转，少一个出错点。
function weekStart(){
  return _lang === "en" ? 0 : 1;
}
function parseISO(v){
  const m = /^(\d{4})-(\d{2})-(\d{2})$/.exec(String(v||"").trim());
  if(!m) return null;
  const d = new Date(Number(m[1]), Number(m[2])-1, Number(m[3]));
  // 排掉 2026-02-31 这种：Date 会自动进位到 3 月，得回头核对。
  if(d.getFullYear() !== Number(m[1]) || d.getMonth() !== Number(m[2])-1 ||
     d.getDate() !== Number(m[3])) return null;
  return d;
}
function calTitle(y, m){
  return t("day.month", {year: y, month: m + 1});
}
function renderCal(){
  if(!calCursor) return;
  const {y, m} = calCursor;
  $("cal-title").textContent = calTitle(y, m);

  const ws = weekStart();
  // 七个键写成字面量而不是「前缀 + 下标」拼出来：
  // 拼接的键名 Go 那边的测试静态扫不到，漏翻就查不出来。
  const WD = [t("day.wd.0"), t("day.wd.1"), t("day.wd.2"), t("day.wd.3"),
              t("day.wd.4"), t("day.wd.5"), t("day.wd.6")];
  let wd = "";
  for(let i = 0; i < 7; i++) wd += `<span>${esc(WD[(ws + i) % 7])}</span>`;
  $("cal-wd").innerHTML = wd;

  const first = new Date(y, m, 1);
  // 前面要空几格：first.getDay() 是 0=周日，减去 weekStart 后取模。
  const lead = (first.getDay() - ws + 7) % 7;
  const start = new Date(y, m, 1 - lead);
  const todayISO = isoOf(new Date());
  const selISO = $("day-q").value.trim();

  let html = "";
  // 固定 6 行 42 格：行数不变，点「下个月」时不会跳高度。
  for(let i = 0; i < 42; i++){
    const d = new Date(start.getFullYear(), start.getMonth(), start.getDate() + i);
    const iso = isoOf(d);
    const cls = ["cal-d"];
    if(d.getMonth() !== m) cls.push("other");
    if(iso === todayISO) cls.push("today");
    if(iso === selISO) cls.push("sel");
    html += `<button type="button" class="${cls.join(" ")}" data-d="${iso}"
              aria-label="${esc(iso)}">${d.getDate()}</button>`;
  }
  $("cal-grid").innerHTML = html;
}
function calShift(n){
  if(!calCursor) return;
  const d = new Date(calCursor.y, calCursor.m + n, 1);
  calCursor = {y: d.getFullYear(), m: d.getMonth()};
  renderCal();
}
function calToday(){
  const d = new Date();
  $("day-q").value = isoOf(d);
  calCursor = {y: d.getFullYear(), m: d.getMonth()};
  closeCal();
}
function calClear(){
  $("day-q").value = "";
  renderCal();
}
function setCalOpen(open){
  const cal = $("cal"), btn = $("cal-toggle");
  if(!cal) return;
  cal.classList.toggle("hidden", !open);
  if(btn) btn.setAttribute("aria-expanded", open ? "true" : "false");
}
function openCal(){
  const v = parseISO($("day-q").value);
  const d = v || new Date();
  calCursor = {y: d.getFullYear(), m: d.getMonth()};
  renderCal();
  setCalOpen(true);
}
function closeCal(){ setCalOpen(false); }
function toggleCal(){
  const hidden = $("cal").classList.contains("hidden");
  if(hidden) openCal(); else closeCal();
}
// 点日历格子 / 点别处。放 document 上是因为格子是动态生成的，
// 逐个绑监听会在每次重画后泄漏一堆闭包。
document.addEventListener("click", function(e){
  if(!e.target.closest) return;
  const cell = e.target.closest(".cal-d");
  if(cell){
    $("day-q").value = cell.getAttribute("data-d");
    closeCal();
    return;
  }
  if(e.target.closest(".daypick")) return;
  closeCal();
});
document.addEventListener("keydown", function(e){
  if(e.key === "Escape") closeCal();
});
function onDayKey(e){
  if(e.key === "Enter"){ closeCal(); doDay(); return; }
  if(e.key === "Escape"){ closeCal(); return; }
  if(e.key === "ArrowDown"){ e.preventDefault(); openCal(); }
}
// 手键校验：只在输入满 10 位且合法时才同步日历游标，
// 免得敲到一半就把游标跳走、把用户正在输入的框弄乱。
function onDayType(el){
  const v = el.value.trim();
  if(v.length === 10){
    const d = parseISO(v);
    if(d){ calCursor = {y: d.getFullYear(), m: d.getMonth()}; if(!$("cal").classList.contains("hidden")) renderCal(); }
  }
}

// 语言切换后重画动态区域。
//
// 顺序与「打开页面」一致：先画当前视图（目录树 / 搜索 / 某天），再画管理页。
// 全部从 last* 快照来，绝不在这里发请求——切语言不该刷新数据。
onLangChange(function(){
  // 头部标题也要跟着改。它只在「进入视图」时设过一次，而那时用的是
  // 当时的语言——不在这里重设，切语言后就会出现「结果列表已经是新语言、
  // 标题还停在旧语言」的半截状态。
  if(filterMode === "search"){
    $("tree-head-label").innerText = t("tree.searching");
  } else if(filterMode === "day" && lastDay){
    $("tree-head-label").innerText = t("tree.day.head", {date: lastDay.date});
  } else {
    $("tree-head-label").innerText = t("tree.head");
  }

  if(filterMode === "search" && lastHits) renderHits(lastHits);
  else if(filterMode === "day" && lastDay) renderDay(lastDay.rows);
  else if(treeData) renderRoots();

  // 日历开着的时候切语言：月份标题和星期头都得重画，
  // 而且周起始日会从周日变周一（en ↔ zh），网格本身也得重排。
  if(calCursor && $("cal") && !$("cal").classList.contains("hidden")) renderCal();

  if(lastStats) renderStats(lastStats);
  if(lastOverview) renderOverview(lastOverview);
  if(lastTokens) renderTokens(lastTokens);
  if(lastGrants) renderGrants(lastGrants);
  if(lastACL) renderACL(lastACL);

  // #title 是当前打开文件的地址或名字，不是可翻译文案；
  // 但「还没选文件」那句要跟着语言走。
  if(!currentAddr) $("title").innerText = t("viewer.title");
});

// Startup: check whether the session is still valid, otherwise show the login gate.
async function boot(){
  // 先问是否还在初始化引导。
  //
  // 这一步必须排在最前面：引导模式下没有任何用户，登录接口
  // 根本不会成功，直接去拉 overview 只会把用户挡在一个永远进不去的
  // 登录框前面。
  try{
    const sr = await fetch("/ui/setup");
    if(sr.ok){
      const st = await sr.json();
      if(st.needed){ showGate("setup"); renderSetup(st); return; }
    }
  }catch(e){ /* 引导接口不可用不是错误：可能是个老版本或已初始化 */ }
  try{
    const r = await fetch("/ui/api/overview");
    if(r.status === 401){ showGate("login"); return; }
    if(r.status === 403){
      const body = await r.text();
      if(body.indexOf("initial password") >= 0){ showGate("change"); return; }
      showGate("login"); showErr(body); return;
    }
    if(!r.ok){ showGate("login"); showErr(await r.text()); return; }
    const d = await r.json();
    if(d.must_change){ showGate("change"); return; }
    hideGate();
    refreshStats(); loadTree();
  }catch(e){ showGate("login"); showErr(t("gate.err.unreachable", {err:e})); }
}

$("pw").addEventListener("keydown", e => { if(e.key === "Enter") doLogin(); });
$("pw-new2").addEventListener("keydown", e => { if(e.key === "Enter") doChangePassword(); });

// 树的点击委托**必须在这里装一次**。
//
// 上一版只写了 initTreeClicks() 却从没调用它，同时把节点的 inline onclick
// 删掉了——于是目录既没有 onclick、也没有委托，整棵树点不动。
// 「定义了一个函数」不等于「它会被执行」，这类断头是本次改动最大的教训。
initTreeClicks();
boot();
setInterval(() => { if(authed) refreshStats(); }, 5000);
