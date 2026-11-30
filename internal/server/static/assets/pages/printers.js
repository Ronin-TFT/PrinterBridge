import { api, del, get, patch, post } from "../api.js";
import { lineChart } from "../charts.js";
import { every, jobButton, me, query, reload } from "../core.js";
import { coveragePanel } from "../notify.js";
import { authPanel } from "./credentials.js";
import { QUALITY, STATUS, act, addrText, ago, append, ask, chip, field, fmtTime, h, panel, quiet, reachChip, showErr, supplyList, toast } from "../ui.js";

// ---------- 打印机列表 ----------
export async function pagePrinters(view) {
  const q = query();
  const search = h("input", { type: "search", placeholder: "搜索 IP、名称、型号、位置、分组" , value: q.get("q") || "" });
  const reach = h("select", {}, h("option", { value: "" }, "全部状态"),
    h("option", { value: "reachable", selected: q.get("reach") === "reachable" }, "在线"),
    h("option", { value: "unreachable", selected: q.get("reach") === "unreachable" }, "无法连接"));
  const lowOnly = h("input", { type: "checkbox", checked: q.get("low") === "1" });
  let refresh = () => load();
  const pollBtn = jobButton("立即轮询全部", "", "/polls", "已开始轮询", () => refresh());
  const exportBtn = h("a", { class: "btn", href: "/api/v1/exports/printers.csv", download: "" }, "导出 CSV");
  const table = h("div", { class: "scroll" });
  let list = [];
  const admin = me.role === "admin";
  const selected = new Set(); // 选中的打印机 ID（自动刷新后保留）
  const selBar = h("div", { class: "selbar row", hidden: true, role: "region", "aria-label": "批量操作" });
  const groupDL = h("datalist", { id: "pb-groups-list" });

  // 添加打印机
  const addKind = h("select", {}, h("option", { value: "network_printer" }, "网络打印机（IP 地址）"),
    h("option", { value: "ipp_queue" }, "共享打印队列（CUPS / IPP 地址）"));
  const addIP = h("input", { "data-field": "address uri", placeholder: "例如 192.168.1.20", required: true });
  const addHint = h("span", { class: "small muted" }, "");
  const addName = h("input", { "data-field": "name", placeholder: "可选" });
  const addGroup = h("input", { "data-field": "group", placeholder: "可选，如 三楼" });
  const addErr = h("div", { class: "err" });
  const addBtn = h("button", { class: "primary", type: "submit" }, "添加");
  const addrLabel = h("span", {}, "IP 地址");
  const addForm = h("form", { class: "form" }, field("接入方式", addKind),
    h("label", { class: "f" }, addrLabel, addIP, addHint), field("名称", addName), field("分组", addGroup), addBtn);
  addKind.addEventListener("change", () => {
    const q = addKind.value === "ipp_queue";
    addrLabel.textContent = q ? "队列地址" : "IP 地址";
    addIP.placeholder = q ? "例如 ipp://192.168.1.30:631/printers/Office" : "例如 192.168.1.20";
    addHint.textContent = q ? "连在电脑上、通过 CUPS 或 IPP 共享的打印机。只读取这个地址，不会访问那台电脑上的其他服务。USB 打印机经过共享后，不一定能读到墨粉余量。" : "";
  });
  addForm.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    showErr(addErr);
    const body = addKind.value === "ipp_queue"
      ? { kind: "ipp_queue", uri: addIP.value.trim(), name: addName.value, group: addGroup.value }
      : { address: addIP.value.trim(), name: addName.value, group: addGroup.value };
    try {
      const r = await act(addBtn, () => post("/printers", body), "已添加，正在采集数据");
      location.hash = "#/printers/" + r.printer.id;
    } catch (e) { showErr(addErr, e); }
  });

  // 重画表格和批量操作栏时保留键盘焦点（按 data-key 找回同一个控件）
  function draw() {
    const fk = document.activeElement && document.activeElement.dataset ? document.activeElement.dataset.key : "";
    render();
    if (fk) {
      const el = view.querySelector(`[data-key="${CSS.escape(fk)}"]`);
      if (el) el.focus();
    }
  }
  function render() {
    const s = search.value.trim().toLowerCase();
    const rows = list.filter((p) => {
      if (reach.value && p.reachability !== reach.value) return false;
      if (lowOnly.checked && !p.supplies.some((x) => x.low)) return false;
      if (!s) return true;
      return [addrText(p), p.address, p.name, p.model, p.vendor, p.location, p.group, p.serial].some((v) => (v || "").toLowerCase().includes(s));
    });
    for (const id of [...selected]) if (!list.some((p) => p.id === id)) selected.delete(id);
    drawSelBar();
    groupDL.replaceChildren(...[...new Set(list.map((p) => p.group).filter(Boolean))].sort().map((g) => h("option", { value: g })));
    if (!list.length) return table.replaceChildren(h("p", { class: "muted" }, "还没有打印机。"));
    const all = h("input", { type: "checkbox", "data-key": "pick:all", "aria-label": "选中当前列表中的全部打印机" });
    all.checked = rows.length > 0 && rows.every((p) => selected.has(p.id));
    all.indeterminate = !all.checked && rows.some((p) => selected.has(p.id));
    all.addEventListener("change", () => { for (const p of rows) all.checked ? selected.add(p.id) : selected.delete(p.id); draw(); });
    const pick = (p) => {
      const cb = h("input", { type: "checkbox", "data-key": "pick:" + p.id, checked: selected.has(p.id), "aria-label": "选中 " + p.name });
      cb.addEventListener("change", () => { cb.checked ? selected.add(p.id) : selected.delete(p.id); draw(); });
      return cb;
    };
    table.replaceChildren(h("table", {},
      h("tr", {}, h("th", {}, all), ["打印机", "状态", "耗材余量", "总页数", "上次采集"].map((t) => h("th", {}, t))),
      rows.map((p) => h("tr", {},
        h("td", {}, pick(p)),
        h("td", {}, h("a", { href: "#/printers/" + p.id }, p.name),
          h("div", { class: "small muted" }, [addrText(p), p.vendor, p.model !== p.name ? p.model : "", p.group].filter(Boolean).join(" · ")),
          p.enabled ? null : chip("已暂停"), p.identity_review ? chip("需确认设备", "warn") : null, p.pending ? chip("待批准", "warn") : null, p.in_maintenance ? chip("维护中") : null),
        h("td", {}, reachChip(p.reachability), " ", p.firing_alerts ? chip(p.firing_alerts + " 个告警", "bad") : null,
          p.data_quality && p.data_quality !== "complete" ? h("div", { class: "small muted" }, QUALITY[p.data_quality] || p.data_quality) : null),
        h("td", {}, supplyList(p.supplies)),
        h("td", {}, p.page_count > 0 ? p.page_count.toLocaleString() : "—"),
        h("td", { class: "small muted" }, ago(p.last_success_at))))),
      ...(rows.length ? [] : [h("p", { class: "muted" }, "没有符合条件的打印机。")]));
  }
  [search, reach, lowOnly].forEach((e) => e.addEventListener("input", draw));

  // 批量操作：先预览影响范围，确认后按预览时的版本提交（期间被改过的打印机不修改）
  function drawSelBar() {
    selBar.hidden = selected.size === 0;
    if (!selected.size) return selBar.replaceChildren();
    const btn = (t, fn, cls) => { const b = h("button", { class: cls || "", "data-key": "bulk:" + t }, t); b.addEventListener("click", () => fn(b)); return b; };
    const clear = btn("清除选择", () => { selected.clear(); draw(); }, "link");
    selBar.replaceChildren();
    append(selBar, h("strong", {}, `已选 ${selected.size} 台`),
      btn("立即轮询", pollSelected),
      admin ? btn("设置分组…", setGroup) : null,
      admin ? btn("暂停定时轮询", (b) => bulk(b, "disable", "暂停定时轮询")) : null,
      admin ? btn("恢复定时轮询", (b) => bulk(b, "enable", "恢复定时轮询")) : null,
      admin && list.some((p) => selected.has(p.id) && p.pending) ? btn("批准客户端队列", (b) => bulk(b, "approve", "批准客户端队列")) : null,
      clear);
  }
  const RESULT = { change: ["会修改", "warn"], unchanged: ["不变", ""], skipped: ["跳过", ""], conflict: ["已被修改", "bad"], not_found: ["已不存在", "bad"] };
  const DONE = { change: ["已修改", "ok"], unchanged: ["不变", ""], skipped: ["跳过", ""], conflict: ["未修改：已被别人修改", "bad"], not_found: ["已不存在", "bad"] };
  function bulkTable(r, labels) {
    const rows = r.items.map((it) => {
      const [t, k] = labels[it.result] || [it.result, ""];
      const detail = [r.action === "set_group" && it.result === "change" ? `${it.from || "（无分组）"} → ${it.to || "（无分组）"}` : "",
        it.alerts_closed ? `关闭 ${it.alerts_closed} 个不再适用的告警` : "", it.reason || ""].filter(Boolean).join("；");
      return h("tr", {}, h("td", {}, it.name || it.id), h("td", {}, chip(t, k)), h("td", { class: "small" }, detail));
    });
    const sum = Object.entries(r.summary).map(([k, n]) => `${(labels[k] || [k])[0]} ${n} 台`).join("，");
    return h("div", {}, h("p", {}, sum), h("div", { class: "scroll" }, h("table", {}, rows)));
  }
  async function bulk(b, action, title, group) {
    const ids = [...selected];
    const body = { ids, action, group: group || "" };
    let pre;
    const ok = await ask({
      title: title + "（" + ids.length + " 台）",
      body: action === "set_group" ? `${group ? `把分组设为“${group}”` : "清除分组"}。分组变化后，只适用于原来分组的规则不再适用，它们的告警会关闭（不发恢复通知）。` : null,
      ok: "确认修改",
      preview: async () => {
        pre = await post("/printers/bulk", Object.assign({ dry_run: true }, body));
        if (!pre.summary.change) throw new Error("选中的打印机都不需要修改。");
        return bulkTable(pre, RESULT);
      },
    });
    if (!ok) return;
    const revisions = Object.fromEntries(pre.items.map((it) => [it.id, it.revision || 0]));
    const effects = Object.fromEntries(pre.items.filter((it) => it.effect).map((it) => [it.id, it.effect]));
    try {
      const r = await act(b, () => post("/printers/bulk", Object.assign({ revisions, effects }, body)));
      toast(`已修改 ${r.summary.change || 0} 台` + (r.summary.conflict ? `，${r.summary.conflict} 台已被别人修改，没有修改` : ""), !!r.summary.conflict);
      if (r.summary.conflict) await ask({ title: "部分打印机没有修改", body: bulkTable(r, DONE), ok: "知道了" });
      selected.clear();
      refresh();
    } catch (e) { /* 已提示 */ }
  }
  async function setGroup(b) {
    const groups = [...new Set(list.map((p) => p.group).filter(Boolean))].sort();
    const r = await ask({ title: `设置分组（${selected.size} 台）`, ok: "下一步：预览",
      input: { label: "新分组", placeholder: "留空 = 清除分组", list: "pb-groups-list", hint: groups.length ? "现有分组：" + groups.join("、") : "" } });
    if (!r) return;
    bulk(b, "set_group", "设置分组", r.value);
  }
  async function pollSelected(b) {
    const ps = list.filter((p) => selected.has(p.id));
    const agents = ps.filter((p) => p.endpoint_kind === "agent_queue");
    const ok = await ask({ title: `立即轮询（${ps.length - agents.length} 台）`, ok: "开始轮询",
      body: [`马上读取选中打印机的状态和耗材，不影响定时轮询。`,
        agents.length ? `跳过 ${agents.length} 个客户端上报的队列（${agents.slice(0, 3).map((p) => p.name).join("、")}${agents.length > 3 ? " 等" : ""}）：它们由客户端定时上报，服务器不能主动读取。` : null].filter(Boolean) });
    if (!ok) return;
    try {
      await act(b, () => post("/polls", { printer_ids: ps.map((p) => p.id) }), "已开始轮询");
      refresh();
    } catch (e) { /* 已提示 */ }
  }

  async function load() { list = await get("/printers"); draw(); }
  append(view, 
    h("div", { class: "row spread" }, h("h1", {}, "打印机"), h("div", { class: "row" }, pollBtn, exportBtn)),
    groupDL,
    panel(h("div", { class: "row" }, search, reach, h("label", { class: "c" }, lowOnly, "只看耗材不足")), h("br"), selBar, table),
    panel(h("h2", {}, "手动添加打印机"), addForm, addErr));
  await load();
  refresh = every(15000, load);
}

// ---------- 打印机详情 ----------
export async function pagePrinter(view, id) {
  const d = await get("/printers/" + id);
  const p = d.printer;
  const days = +(query().get("days") || 30);
  const pollBtn = jobButton("立即采集", "primary", `/printers/${id}/poll`, "已开始采集", reload);

  const isQueue = p.endpoint_kind === "ipp_queue";
  const isAgent = p.endpoint_kind === "agent_queue";
  const info = h("dl", { class: "kv" }, [
    ...(isAgent ? [["本机队列", p.queue_key], ["所属客户端", p.agent_id]] : [[isQueue ? "队列地址" : "IP 地址", p.address]]),
    ...(isQueue ? [["打印机连接", p.device_link === "disconnected" ? "队列报告打印机未连接" : "未知（队列在线不代表打印机已连接）"]] : []),
    ["品牌", p.vendor], ["型号", p.model], ["序列号", p.serial], ["位置", p.location],
    ["状态", STATUS[p.status] || p.status], ["总页数", p.page_count > 0 ? p.page_count.toLocaleString() : "—"],
    ["数据来源", p.sources.map((x) => ({ snmp: "SNMP", ipp: "IPP", ews: "管理网页", agent: "本机客户端", mdns: "mDNS", port: "端口" }[x] || x)).join(", ")], ["数据完整度", QUALITY[p.data_quality] || "—"],
    ["上次成功采集", fmtTime(p.last_success_at)], ["上次尝试", fmtTime(p.last_attempt_at)],
  ].flatMap(([k, v]) => [h("dt", {}, k), h("dd", {}, v || "—")]));

  const warn = [];
  if (p.pending) {
    const b = h("button", { class: "primary" }, "批准");
    b.addEventListener("click", () => act(b, () => post(`/printers/${id}/approve`, { revision: p.revision }), "已批准").then(reload));
    warn.push(panel(h("p", {}, chip("待批准", "warn"), " 这个队列由客户端自动上报。批准后才会参与告警；不需要监控的话可以在下面“从清单中移除”。"),
      me.role === "admin" ? b : null));
  }
  if (isAgent) warn.push(panel(h("p", { class: "small muted" }, "由电脑上的客户端定时上报。通过 USB 连接的打印机经常只能读到状态，读不到墨粉余量；" +
    "超过 3 个上报周期没有新数据会显示为无法连接。")));
  if (p.identity_review) {
    const b = h("button", {}, "确认是新设备");
    b.addEventListener("click", async () => {
      if (!(await ask({ title: "确认是新设备", body: "确认该 IP 上已换成另一台打印机？旧的耗材记录和历史会被清除。", ok: "确认是新设备", danger: true }))) return;
      act(b, () => post(`/printers/${id}/accept-identity`, { pending_serial: p.pending_serial || "", review_id: p.review_id || "" }), "已确认，正在重新采集").then(reload);
    });
    warn.push(panel(h("p", {}, chip("需确认", "warn"), ` 该地址上的设备序列号从 ${p.serial || "?"} 变成了 ${p.pending_serial || "?"}，可能换了打印机。确认前不会更新数据。`), b));
  }
  if (p.last_error) warn.push(panel(h("p", { class: "err" }, "上次采集失败：" + p.last_error)));
  if (p.collect_error && p.data_quality === "partial") warn.push(panel(h("p", { class: "muted" }, "部分数据没读到：" + p.collect_error)));
  if (p.alerts.length) warn.push(panel(h("h2", {}, "设备报告的问题"), h("ul", {}, p.alerts.map((a) => h("li", {}, a)))));

  const active = d.alerts.filter((a) => a.state === "firing");

  // 证书信任（通过 HTTPS 访问过的地址）
  const trustBox = h("div", {});
  quiet(get(`/printers/${id}/tls-trust`).then((list) => {
    if (!list.length) return;
    const MODE = { none: "未设置（只做匿名读取）", pinned: "固定证书", ca: "指定 CA", system: "系统证书" };
    const short = (x) => x ? x.slice(0, 16) + "…" + x.slice(-8) : "—";
    trustBox.replaceChildren(panel(h("h2", {}, "HTTPS 证书"),
      h("p", { class: "small muted" }, "以后需要向打印机发送账号密码时，只会发给这里批准的证书。批准前请到打印机面板或管理网页核对证书指纹。"),
      h("table", {}, h("tr", {}, ["地址", "信任方式", "当前证书指纹", ""].map((t) => h("th", {}, t))),
        list.map((tr) => {
          let actCell = null;
          if (tr.pending_spki && me.role === "admin") {
            const b = h("button", {}, tr.mode === "pinned" ? "批准新证书" : "批准");
            b.addEventListener("click", async () => {
              if (!(await ask({ title: "批准证书", body: `批准这个证书？\n${tr.origin}\nSHA-256 公钥指纹：${tr.pending_spki}`, ok: "批准" }))) return;
              act(b, () => post(`/printers/${id}/tls-trust/approve`, { origin: tr.origin, spki: tr.pending_spki, pending_rev: tr.pending_rev }), "已批准").then(reload);
            });
            actCell = h("div", {}, chip(tr.mode === "pinned" ? "证书已变化" : "待批准", "warn"),
              h("div", { class: "small mono" }, tr.pending_spki), b);
          }
          return h("tr", {}, h("td", { class: "small" }, tr.origin), h("td", {}, MODE[tr.mode] || tr.mode,
            tr.mode === "pinned" ? h("div", { class: "small muted mono" }, short(tr.pin_spki)) : null),
            h("td", { class: "small muted mono" }, short(tr.last_spki)), h("td", {}, actCell));
        }))));
  }).catch(() => {}));

  // 凭据与身份（管理员）
  const authBox = h("div", {});
  if (me.role === "admin") quiet(get(`/printers/${id}/auth`).then((au) => authBox.replaceChildren(authPanel(id, au))).catch(() => {}));

  // 通知覆盖（管理员）：这台打印机出问题时会通知到哪里；没有时说明原因
  const coverBox = h("div", {});
  if (me.role === "admin") quiet(Promise.all([get("/rules"), get("/channels"), get("/maintenance")]).then(([rules, channels, maint]) => {
    coverBox.replaceChildren(coveragePanel(p, rules, channels, maint));
  }));

  // 历史图表
  const chartBox = h("div", {}, h("p", { class: "muted" }, "正在加载…"));
  const range = h("div", { class: "row" }, [1, 7, 30, 90, 365].map((n) =>
    h("a", { class: "btn" + (n === days ? " primary" : ""), href: `#/printers/${id}?days=${n}` }, n === 1 ? "24 小时" : n + " 天")),
    h("a", { class: "btn", href: `/api/v1/exports/history.csv?printer=${encodeURIComponent(id)}&days=${days}`, download: "" }, "导出 CSV"));
  quiet(get(`/printers/${id}/history?days=${days}`).then((series) => {
    const to = new Date(), from = new Date(to.getTime() - days * 86400000);
    chartBox.replaceChildren(lineChart(series, { from, to }));
  }).catch((e) => chartBox.replaceChildren(h("p", { class: "err" }, e.message))));

  // 编辑
  const name = h("input", { "data-field": "display_name", value: p.display_name, placeholder: p.model || p.address });
  const group = h("input", { "data-field": "group", value: p.group });
  const enabled = h("input", { type: "checkbox", checked: p.enabled });
  const saveBtn = h("button", { class: "primary", type: "submit" }, "保存");
  const err = h("div", { class: "err" });
  const form = h("form", { class: "form" }, field("显示名称", name), field("分组", group),
    isAgent ? null : h("label", { class: "c" }, enabled, "定时轮询这台打印机"), saveBtn);
  form.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    showErr(err);
    try {
      await act(saveBtn, () => patch("/printers/" + id, { display_name: name.value, group: group.value, enabled: enabled.checked, revision: p.revision }), "已保存");
      reload();
    } catch (e) { showErr(err, e); }
  });
  const rmBtn = h("button", { class: "danger" }, "从清单中移除");
  rmBtn.addEventListener("click", async () => {
    if (!(await ask({ title: "移除打印机", body: `移除 ${p.name}（${addrText(p)}）？之后扫描${isAgent ? "或客户端上报" : ""}也不会再自动加入它。`, ok: "移除", danger: true }))) return;
    await act(rmBtn, () => del("/printers/" + id), "已移除");
    location.hash = "#/printers";
  });

  append(view,
    h("div", { class: "row spread" },
      h("div", {}, h("h1", {}, p.name), h("div", { class: "row" }, reachChip(p.reachability), p.enabled || isAgent ? null : chip("已暂停定时轮询"),
        active.length ? chip(active.length + " 个告警", "bad") : null)),
      isAgent ? null : pollBtn),
    ...warn,
    h("div", { class: "grid" },
      panel(h("h2", {}, "耗材"), supplyList(p.supplies)),
      panel(h("h2", {}, "设备信息"), info)),
    trustBox,
    coverBox,
    authBox,
    active.length ? panel(h("h2", {}, "正在告警"), h("table", {}, active.map((a) => h("tr", {},
      h("td", {}, a.subject_name || (a.subject ? a.subject : "离线")), h("td", { class: "small muted" }, "开始于 " + fmtTime(a.fired_at)))))) : null,
    panel(h("div", { class: "row spread" }, h("h2", {}, "余量变化"), range), chartBox),
    me.role === "admin" ? panel(h("h2", {}, "设置"), form, err, h("br"), rmBtn) : null);
}
