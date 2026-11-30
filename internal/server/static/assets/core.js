// 页面生命周期：登录状态、路由、定时刷新、任务按钮。页面模块只读取 me，状态只在这里修改。
import { APIError, api, get, post, setCSRF, setPageSignal } from "./api.js";
import { JOBKIND, JOBSTATE, act, field, h, jobChip, panel, quiet, showErr, toast } from "./ui.js";

const $app = document.getElementById("app");
export let me = null;          // 当前登录用户
let timer = null;       // 当前页面的自动刷新
let renderSeq = 0;      // 防止旧页面的异步结果覆盖新页面
let pageCtl = null;     // 当前页面读取请求的 AbortController

// ---------- 路由 ----------
let routes = []; // [正则, 页面函数]，由 start() 传入
function path() { return (location.hash || "#/").slice(1).split("?")[0] || "/"; }
export function query() { return new URLSearchParams((location.hash.split("?")[1]) || ""); }

async function route() {
  clearTimeout(timer);
  timer = null;
  if (pageCtl) pageCtl.abort();
  pageCtl = new AbortController();
  setPageSignal(pageCtl.signal);
  const seq = ++renderSeq;
  if (!me) return startAuth();
  const p = path();
  document.querySelectorAll("#nav a").forEach((a) => {
    const href = a.getAttribute("href").slice(1);
    a.classList.toggle("active", href === p || (href !== "/" && p.startsWith(href)));
  });
  for (const [re, fn] of routes) {
    const m = p.match(re);
    if (m) {
      const view = h("div");
      try {
        await fn(view, ...m.slice(1));
      } catch (e) {
        if (e instanceof APIError && (e.status === 401 || e.code === "aborted")) return;
        view.replaceChildren(panel(h("p", { class: "err" }, "加载失败：" + (e.message || e))));
      }
      if (seq === renderSeq) $app.replaceChildren(view);
      return;
    }
  }
  $app.replaceChildren(panel(h("p", {}, "页面不存在。"), h("a", { href: "#/" }, "返回概览")));
}

// 定时刷新当前页面：上一次完成后才开始计时，不会叠加请求；页面在后台时不刷新；
// 连续失败时逐步放慢（最多 8 倍、不超过 2 分钟）。返回的函数可随时触发一次刷新（正在刷新时不重复）。
export function every(ms, fn) {
  const seq = renderSeq;
  let fails = 0, running = null;
  const once = () => {
    if (!running) running = Promise.resolve().then(fn).finally(() => { running = null; });
    return running;
  };
  const tick = async () => {
    if (seq !== renderSeq) return;
    if (!document.hidden) {
      try { await once(); fails = 0; } catch (e) {
        if (e instanceof APIError && e.code === "aborted") return;
        fails++;
      }
    }
    if (seq === renderSeq) timer = setTimeout(tick, Math.min(ms * 2 ** Math.min(fails, 3), 120000));
  };
  timer = setTimeout(tick, ms);
  return () => (seq === renderSeq ? quiet(once()) : Promise.resolve());
}

// 页头显示数据是否最新：最近一次成功连上服务器的时间，或“连接中断”
const $fresh = document.getElementById("fresh");
let lastOK = null;
window.addEventListener("pb:net", (e) => {
  const p = (n) => String(n).padStart(2, "0");
  const hms = (d) => `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
  if (e.detail.ok) {
    lastOK = new Date();
    $fresh.className = "fresh small";
    $fresh.textContent = "更新于 " + hms(lastOK);
  } else {
    $fresh.className = "fresh small bad";
    $fresh.textContent = "连接中断" + (lastOK ? `，页面数据停留在 ${hms(lastOK)}` : "") + "，正在重试";
  }
});

// 提交任务的按钮：显示任务的实际进度（排队中、进行中 3/10、完成），完成后调用 onDone
export function jobButton(label, cls, path, okMsg, onDone) {
  const btn = h("button", cls ? { class: cls } : {}, label);
  const stat = h("span", { class: "jobstat muted" });
  btn.addEventListener("click", async () => {
    const seq = renderSeq; // 提交前记下当前页面：提交期间切换了页面就不再跟踪
    let job;
    try { job = await act(btn, () => post(path), okMsg); } catch { return; }
    if (seq !== renderSeq || !job || !job.id) return;
    const deadline = Date.now() + 15 * 60 * 1000;
    btn.disabled = true;
    try {
      while (seq === renderSeq && Date.now() < deadline) {
        stat.replaceChildren(jobChip(job.state), job.total ? ` ${job.done}/${job.total}` : "");
        if (!["queued", "running"].includes(job.state)) break;
        await new Promise((r) => setTimeout(r, 1000));
        if (seq !== renderSeq) return;
        try {
          const j = await get("/jobs/" + job.id);
          if (j && j.state) job = j;
        } catch (e) { if (e.code === "aborted") return; }
      }
      if (seq !== renderSeq) return;
      const [t, k] = JOBSTATE[job.state] || [job.state, ""];
      if (job.state === "queued" || job.state === "running") stat.textContent = "仍在进行，可在“任务”页面查看";
      else {
        toast(`${JOBKIND[job.kind] || "任务"}${t}${job.message ? "：" + job.message : ""}`, k === "bad");
        setTimeout(() => { if (seq === renderSeq) stat.replaceChildren(); }, 5000);
        if (onDone) await quiet(Promise.resolve().then(onDone));
      }
    } finally { btn.disabled = false; }
  });
  return h("span", { class: "row" }, btn, stat);
}
export function reload() { route(); }

// ---------- 登录与首次设置 ----------
async function startAuth() {
  document.getElementById("top").hidden = true;
  let status = { required: false };
  try { status = await get("/setup/status"); } catch (e) { /* 忽略 */ }
  $app.replaceChildren(status.required ? setupView(status) : loginView());
}

function loginView() {
  const u = h("input", { autocomplete: "username", required: true });
  const p = h("input", { type: "password", autocomplete: "current-password", required: true });
  const err = h("div", { class: "err" });
  const btn = h("button", { class: "primary", type: "submit" }, "登录");
  const form = h("form", { class: "form" }, field("用户名", u), field("密码", p), err, btn);
  form.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    showErr(err);
    btn.disabled = true;
    try {
      const r = await post("/auth/login", { username: u.value, password: p.value });
      signedIn(r);
    } catch (e) { showErr(err, e); } finally { btn.disabled = false; }
  });
  setTimeout(() => u.focus(), 0);
  return h("div", { class: "auth panel" }, h("h1", {}, "登录 PrinterBridge"), form);
}

function setupView(status) {
  const t = h("input", { autocomplete: "off", required: true });
  const u = h("input", { autocomplete: "username", value: "admin", required: true });
  const p = h("input", { type: "password", autocomplete: "new-password", required: true, minlength: 10 });
  const p2 = h("input", { type: "password", autocomplete: "new-password", required: true });
  const err = h("div", { class: "err" });
  const btn = h("button", { class: "primary", type: "submit" }, "创建管理员");
  const form = h("form", { class: "form" },
    field("设置令牌", t, "启动服务时打印在终端里，也保存在文件：" + (status.token_file || "数据目录/setup-token.txt")),
    field("管理员用户名", u), field("密码（至少 10 个字符）", p), field("再次输入密码", p2), err, btn);
  form.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    showErr(err);
    if (p.value !== p2.value) return showErr(err, new Error("两次输入的密码不一致"));
    btn.disabled = true;
    try {
      const r = await post("/setup", { setup_token: t.value.trim(), username: u.value, password: p.value });
      signedIn(r);
    } catch (e) { showErr(err, e); } finally { btn.disabled = false; }
  });
  return h("div", { class: "auth panel" }, h("h1", {}, "首次设置"),
    h("p", { class: "muted" }, "创建管理员账号后即可使用。"), form);
}

function signedIn(r) {
  me = r.user;
  setCSRF(r.csrf);
  document.getElementById("top").hidden = false;
  document.getElementById("who").textContent = me.username;
  route();
}

window.addEventListener("pb:unauthorized", () => {
  me = null;
  setCSRF("");
  route();
});
document.getElementById("logout").addEventListener("click", async () => {
  await quiet(post("/auth/logout"));
  me = null;
  setCSRF("");
  location.hash = "#/";
  route();
});

// 启动：读取登录状态，然后显示当前页面
export function start(table) {
  routes = table;
  window.addEventListener("hashchange", route);
  (async () => {
    try {
      const r = await api("GET", "/auth/me");
      if (r && r.user) {
        me = r.user;
        setCSRF(r.csrf);
        document.getElementById("top").hidden = false;
        document.getElementById("who").textContent = me.username;
      }
    } catch (e) { /* 未登录 */ }
    route();
  })();
}
