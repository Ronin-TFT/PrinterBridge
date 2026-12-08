// 界面工具：创建元素、提示、确认对话框、格式化、标签和小部件。不依赖页面状态。
import { APIError, get } from "./api.js";
import { colorFor } from "./charts.js";

// ---------- DOM 工具 ----------
export function h(tag, attrs, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k.startsWith("on")) e.addEventListener(k.slice(2), v);
    else if (k === "class") e.className = v;
    else if (k === "value") e.value = v;
    else if (k === "checked") e.checked = !!v;
    else e.setAttribute(k, v === true ? "" : String(v));
  }
  for (const c of kids.flat()) {
    if (c === undefined || c === null || c === false) continue;
    e.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return e;
}
// append 跳过 null/false（Element.append 会把 null 写成文字 "null"）
export const append = (parent, ...kids) => parent.append(...kids.flat().filter((k) => k !== null && k !== undefined && k !== false));
export const panel = (...kids) => h("div", { class: "panel" }, ...kids);
export const chip = (text, kind) => h("span", { class: "chip" + (kind ? " " + kind : "") }, text);

export function toast(msg, bad) {
  const t = document.getElementById("toast");
  t.textContent = msg;
  t.className = "toast" + (bad ? " bad" : "");
  t.hidden = false;
  clearTimeout(toast.t);
  toast.t = setTimeout(() => { t.hidden = true; }, bad ? 6000 : 3000);
}

// 执行一个操作：按钮禁用、出错提示
export async function act(btn, fn, okMsg) {
  if (btn) btn.disabled = true;
  try {
    const r = await fn();
    if (okMsg) toast(okMsg);
    return r;
  } catch (e) {
    if (!(e instanceof APIError && e.code === "aborted")) toast(e.message || String(e), true);
    throw e;
  } finally {
    if (btn) btn.disabled = false;
  }
}
export const quiet = (p) => p.catch(() => {});

export function fmtTime(s) {
  if (!s) return "—";
  const d = new Date(s);
  if (isNaN(d)) return "—";
  const p = (n) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`;
}
// 在指定时区显示 / 输入时间（维护时段按自己的时区计算，不随浏览器所在时区变化）
export function tzWall(s, tz) {
  const d = new Date(s);
  if (isNaN(d)) return "";
  try {
    const f = new Intl.DateTimeFormat("en-CA", { timeZone: tz, hourCycle: "h23", year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit" });
    const o = Object.fromEntries(f.formatToParts(d).map((x) => [x.type, x.value]));
    return `${o.year}-${o.month}-${o.day}T${o.hour}:${o.minute}`;
  } catch { return ""; }
}
export function tzToISO(wall, tz) {
  const m = /^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2})$/.exec(wall);
  if (!m) return null;
  const want = Date.UTC(+m[1], +m[2] - 1, +m[3], +m[4], +m[5]);
  let t = want;
  for (let i = 0; i < 3; i++) {
    const w = tzWall(new Date(t).toISOString(), tz);
    if (!w) return null;
    const [a, b] = w.split("T");
    const [y, mo, d] = a.split("-").map(Number), [hh, mm] = b.split(":").map(Number);
    t += want - Date.UTC(y, mo - 1, d, hh, mm);
  }
  // 夏令时跳过的时刻（如纽约 3 月的 02:30）不存在：换算回来对不上就拒绝，避免悄悄挪动时段
  if (tzWall(new Date(t).toISOString(), tz) !== wall) return null;
  return new Date(t).toISOString();
}
export function ago(s) {
  if (!s) return "从未";
  const sec = (Date.now() - new Date(s).getTime()) / 1000;
  if (sec < 0) return "将在 " + dur(-sec) + " 后";
  if (sec < 60) return "刚刚";
  return dur(sec) + "前";
}
function dur(sec) {
  if (sec < 3600) return Math.max(1, Math.round(sec / 60)) + " 分钟";
  if (sec < 86400) return Math.round(sec / 3600) + " 小时";
  return Math.round(sec / 86400) + " 天";
}
// "15m0s" → "15m"，便于和下拉选项比较
export function normDur(s) {
  if (!s || s === "0s") return "0";
  return s.replace(/(\d+[hm])0s$/, "$1").replace(/(\d+h)0m$/, "$1");
}
export function durLabel(s) {
  const n = normDur(s);
  const m = n.match(/^(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$/);
  if (n === "0" || !m) return n === "0" ? "关闭" : n;
  const hrs = +(m[1] || 0), min = +(m[2] || 0);
  if (hrs && hrs % 24 === 0 && !min) return hrs / 24 + " 天";
  return (hrs ? hrs + " 小时" : "") + (min ? min + " 分钟" : "") || n;
}
export function durSelect(value, options) {
  const v = normDur(value);
  const opts = options.slice();
  if (!opts.includes(v)) opts.push(v);
  return h("select", {}, opts.map((o) => h("option", { value: o, selected: o === v }, durLabel(o))));
}

const REACH = { reachable: ["在线", "ok"], unreachable: ["无法连接", "bad"], unknown: ["未知", ""] };
export const QUALITY = { complete: "完整", partial: "部分数据", detected_only: "仅识别到设备", failed: "失败" };
export const STATUS = { idle: "空闲", printing: "打印中", warmup: "预热", warning: "警告", error: "错误", offline: "离线", unknown: "未知" };
export const JOBSTATE = {
  queued: ["排队中", ""], running: ["运行中", "warn"], succeeded: ["完成", "ok"], partial: ["部分完成", "warn"],
  failed: ["失败", "bad"], cancelled: ["已取消", ""], interrupted: ["已中断", "bad"],
};
export const JOBKIND = { scan: "扫描", poll: "轮询", channel_test: "测试通知" };
export const DELIV = { pending: ["待发送", "warn"], sent: ["已发送", "ok"], failed: ["失败", "bad"], cancelled: ["已取消", ""] };
// 告警规则类型（短名称、完整名称）
export const RULEKIND = { supply_low: ["耗材", "耗材不足"], offline: ["离线", "离线"], fault: ["故障", "设备故障"] };
// 设备故障类型（与服务端 model.AllFaults 同序）；默认规则关注前四种
export const FAULTS = [["jam", "卡纸"], ["paper_empty", "缺纸"], ["door_open", "机盖打开"], ["service", "需要维修"],
  ["tray_missing", "纸盒缺失"], ["output_full", "出纸盒已满"], ["waste_full", "废粉/废墨已满"]];
export const EVENT = { firing: ["告警", "bad"], reminder: ["提醒", "warn"], recovered: ["恢复", "ok"], test: ["测试", ""] };

// 界面上显示的地址：客户端队列显示“客户端队列 名称”，不显示内部键
export function addrText(p) { return p.endpoint_kind === "agent_queue" ? "客户端队列 " + (p.queue_key || "") : p.address; }

export function reachChip(r) { const [t, k] = REACH[r] || REACH.unknown; return chip(t, k); }
export function jobChip(s) { const [t, k] = JOBSTATE[s] || [s, ""]; return chip(t, k); }

export function bar(pct, low, color, i, stale) {
  const fill = h("div", { class: "fill" });
  fill.style.width = (pct >= 0 ? pct : 0) + "%";
  fill.style.background = stale ? "var(--muted)" : low ? "var(--bad)" : colorFor(color, i);
  return h("div", { class: "bar" }, h("div", { class: "track" }, fill), h("span", { class: "v" }, pct >= 0 ? pct + "%" : "—"));
}
export function supplyList(supplies) {
  if (!supplies.length) return h("span", { class: "muted" }, "—");
  return h("div", { class: "supplies" }, supplies.map((s, i) =>
    h("div", { title: s.stale ? "读数已过期：很久没有读到新数据，不参与告警" : "" },
      h("div", { class: "name" }, s.name, s.note ? "（" + s.note + "）" : "", s.stale ? h("span", { class: "muted" }, "（过期）") : null),
      bar(s.percent, s.low, s.color || s.name, i, s.stale))));
}

export function jobText(j) {
  const parts = [JOBKIND[j.kind] || j.kind, j.trigger === "schedule" ? "（定时）" : ""];
  if (j.total) parts.push(` ${j.done}/${j.total}`);
  if (j.kind === "scan" && j.found) parts.push(`，发现 ${j.found} 台`);
  if (j.failed) parts.push(`，失败 ${j.failed}`);
  return parts.join("");
}
export function progress(j) {
  const d = h("div");
  d.style.width = (j.total ? Math.round((100 * j.done) / j.total) : 0) + "%";
  return h("div", { class: "progress" }, d);
}

// 表单字段
export function field(label, input, hint) {
  return h("label", { class: "f" }, label, input, hint ? h("span", { class: "small muted" }, hint) : null);
}
// 显示表单错误。服务器指出了出错的字段（APIError.field）时，标出对应的输入框（data-field）并把焦点移过去。
// 查找范围：错误框所在的表单；错误框在表单外面时用它的父元素。
export function showErr(box, e) {
  // 组合字段（一组勾选框）把错误标在外层，并把 aria 属性加到组内每个控件上（焦点落在控件上时才能读出错误）
  box.textContent = e ? e.message || String(e) : "";
  box.setAttribute("role", "alert");
  if (!box.id) box.id = "err-" + Math.random().toString(36).slice(2);
  const scope = box.closest("form") || box.parentElement;
  if (!scope) return;
  // aria-describedby 可能还有别的说明：只增删这个错误框的 ID
  const describe = (el, on) => {
    const ids = (el.getAttribute("aria-describedby") || "").split(/\s+/).filter((x) => x && x !== box.id);
    if (on) ids.push(box.id);
    if (ids.length) el.setAttribute("aria-describedby", ids.join(" "));
    else el.removeAttribute("aria-describedby");
  };
  const controls = (el) => el.matches("input, select, textarea") ? [el] : [...el.querySelectorAll("input, select, textarea")];
  const unmark = (el) => {
    el.classList.remove("invalid");
    for (const c of controls(el)) { c.removeAttribute("aria-invalid"); describe(c, false); }
  };
  for (const el of scope.querySelectorAll(".invalid")) unmark(el);
  const f = e && e.field;
  if (!f) return;
  const el = [...scope.querySelectorAll("[data-field]")].find((x) => x.dataset.field.split(" ").includes(f) && !x.closest("[hidden]"));
  if (!el) return;
  el.classList.add("invalid");
  const cs = controls(el);
  for (const c of cs) { c.setAttribute("aria-invalid", "true"); describe(c, true); }
  if (cs[0]) cs[0].focus();
  const clear = () => { if (el.classList.contains("invalid")) unmark(el); };
  el.addEventListener("input", clear, { once: true });
  el.addEventListener("change", clear, { once: true });
}

// 确认对话框（代替 confirm / prompt）：用 <dialog> 显示，键盘可操作，Esc 取消，焦点回到原来的按钮。
// opts：title、body（文字、节点或它们的数组）、ok（确认按钮文字）、danger、note（{label, placeholder} 时显示备注输入框）、
// input（{label, value, placeholder, list, hint} 时显示单行输入框），
// preview（异步函数：返回要显示的影响范围节点，出错时显示错误且不能确认）。
// 确认时返回 { note, value }（没有对应输入框时为 ""），取消时返回 null。
export function ask(opts) {
  // 关闭后焦点回到打开对话框的控件；它在对话框打开期间被重画（自动刷新）时，按 data-key 找到新的同一个控件
  const back = document.activeElement;
  const backKey = back && back.dataset ? back.dataset.key : "";
  const id = "dlg-" + Math.random().toString(36).slice(2);
  const title = h("h2", { id: id + "-t" }, opts.title || "请确认");
  const bodyKids = [].concat(opts.body || []).map((x) => typeof x === "string" ? h("p", {}, x) : x);
  const body = h("div", { id: id + "-b" }, bodyKids);
  const note = opts.note ? h("textarea", { rows: 3, maxlength: 500, placeholder: opts.note.placeholder || "" }) : null;
  const inp = opts.input ? h("input", { value: opts.input.value || "", placeholder: opts.input.placeholder || "", list: opts.input.list, maxlength: 64 }) : null;
  const preview = h("div", { class: "preview", "aria-live": "polite" });
  const okBtn = h("button", { class: opts.danger ? "primary danger-bg" : "primary", type: "submit", value: "ok" }, opts.ok || "确定");
  const cancel = h("button", { type: "button" }, "取消");
  const dlg = h("dialog", { class: "dlg", "aria-labelledby": id + "-t", "aria-describedby": id + "-b" },
    h("form", { method: "dialog" }, title, body, preview,
      inp ? field(opts.input.label || "", inp, opts.input.hint) : null,
      note ? h("label", { class: "f" }, opts.note.label || "备注（可选）", note) : null,
      h("div", { class: "row end" }, cancel, okBtn)));
  document.body.append(dlg);
  return new Promise((resolve) => {
    // 不依赖 close 事件（部分浏览器在某些情况下不触发）：所有关闭途径都直接调用 finish
    let finished = false;
    const finish = (result) => {
      if (finished) return;
      finished = true;
      if (dlg.open) dlg.close();
      dlg.remove();
      const target = back && back.isConnected ? back : backKey ? document.querySelector(`[data-key="${CSS.escape(backKey)}"]`) : null;
      if (target && target.focus) target.focus();
      resolve(result);
    };
    cancel.addEventListener("click", () => finish(null));
    dlg.addEventListener("cancel", (ev) => { ev.preventDefault(); finish(null); }); // Esc
    dlg.addEventListener("close", () => finish(null));
    dlg.querySelector("form").addEventListener("submit", (ev) => {
      ev.preventDefault();
      if (okBtn.disabled) return;
      finish({ note: note ? note.value.trim() : "", value: inp ? inp.value.trim() : "" });
    });
    // 有预览时，确认按钮在预览完成前不可用，焦点先放在“取消”上
    if (opts.preview) okBtn.disabled = true;
    dlg.showModal();
    (inp || note || (opts.danger || opts.preview ? cancel : okBtn)).focus();
    if (opts.preview) {
      preview.append(h("p", { class: "muted small" }, "正在计算影响范围…"));
      opts.preview().then((n) => { preview.replaceChildren(n); okBtn.disabled = false; },
        (e) => preview.replaceChildren(h("p", { class: "err", role: "alert" }, e.message || String(e))));
    }
  });
}


// “加载更早的记录”按钮：每次以上一页的最后一条为界（before=它的 ID，before_at=它的创建时间，
// 这条记录被清理后也能继续翻页）取一页，用 row 画成表格行追加到 table。before 是记录，也可以是返回记录的函数（第一次点击时才取值）。btn.reset() 清空已加载的行，从头开始。
export function olderLoader(path, pageSize, before, row, table) {
  const btn = h("button", {}, "加载更早的记录");
  const first = before;
  let gen = 0, loading = false; // reset 后，之前发出的请求返回也丢弃
  btn.reset = () => {
    gen++;
    loading = false;
    before = first;
    table.querySelectorAll("tr + tr").forEach((r) => r.remove());
    table.hidden = true;
    btn.disabled = false;
    btn.textContent = "加载更早的记录";
  };
  btn.addEventListener("click", async () => {
    if (loading) return;
    const b = typeof before === "function" ? before() : before;
    if (!b) return;
    const my = ++gen;
    loading = true;
    btn.disabled = true;
    let items;
    try {
      items = await act(null, () => get(`${path}?limit=${pageSize}&before=${encodeURIComponent(b.id)}&before_at=${encodeURIComponent(b.created_at)}`));
    } catch {
      items = null;
    }
    if (my !== gen) return; // 期间已 reset：按钮状态归新的一轮管
    loading = false;
    btn.disabled = false;
    if (!items) return;
    items.forEach((it) => table.append(row(it)));
    table.hidden = !table.querySelector("tr + tr");
    if (items.length) before = items[items.length - 1];
    if (items.length < pageSize) { btn.disabled = true; btn.textContent = "没有更早的记录了"; }
  });
  return btn;
}
