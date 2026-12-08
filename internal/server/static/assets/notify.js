import { RULEKIND, chip, fmtTime, h, panel } from "./ui.js";

// 告警的处理状态（确认、暂停、维护中）
export function handlingChips(a) {
  const out = [];
  if (a.acked_at) out.push(chip("已确认", "ok"));
  if (a.snooze_until && new Date(a.snooze_until) > new Date()) out.push(chip("暂停提醒到 " + fmtTime(a.snooze_until), "warn"));
  if (a.in_maintenance) out.push(chip("维护中"));
  return out;
}
export const WEEK = ["日", "一", "二", "三", "四", "五", "六"];
// "三楼, 行政楼" → ["三楼","行政楼"]
export function splitGroups(s) { return s.split(/[,，、]/).map((x) => x.trim()).filter(Boolean); }
export function groupsText(gs) { return gs && gs.length ? "分组：" + gs.join("、") : "所有打印机"; }


// ---------- 通知设置检查 ----------
// 渠道此刻能否发送
const usableChannel = (c) => c && c.enabled && !c.policy_error;
// 规则的通知去向：可用渠道和不可用的原因
export function ruleReach(r, channels) {
  const byID = Object.fromEntries(channels.map((c) => [c.id, c]));
  const ok = [], why = [];
  for (const id of r.channel_ids || []) {
    const c = byID[id];
    if (!c) why.push("选择的一个渠道已被删除");
    else if (!c.enabled) why.push(`渠道“${c.name}”已停用`);
    else if (c.policy_error) why.push(`渠道“${c.name}”不符合发送策略`);
    else ok.push(c);
  }
  return { ok, why };
}
// 名称链接列表（返回一层的数组，可以直接作为 h() 的子元素）
const refLinks = (list, href, max = 5) => [...list.slice(0, max).flatMap((x, i) => [i ? "、" : "", h("a", { href: href(x) }, x.name)]),
  list.length > max ? ` 等 ${list.length} 个` : ""];

// setupPanel 把通知设置做成清单：每一步做没做、下一步去哪里做；再列出需要处理的问题。
// compact：全部完成且没有问题时只显示一行。
export function setupPanel(sc, compact) {
  const steps = [
    [sc.printers_collected > 0, "添加打印机并采集到数据",
      sc.printers ? `${sc.printers_collected}/${sc.printers} 台已采集到数据` : "还没有打印机",
      [h("a", { href: "#/scans" }, "扫描网段"), " 或 ", h("a", { href: "#/printers" }, "手动添加"), "（教程第 3 节）"]],
    [sc.channels > 0, "添加通知渠道（企业微信、钉钉、飞书群机器人或 Webhook）",
      sc.channels ? `${sc.channels_usable}/${sc.channels} 个可用` : "还没有渠道",
      [h("a", { href: "#/channels" }, "添加通知渠道"), "（教程第 4.1、4.2 节）"]],
    [sc.channels_verified > 0, "发送测试，确认群里能收到",
      sc.channels_verified ? `${sc.channels_verified} 个渠道已确认能收到` : "还没有渠道测试成功或发出过通知",
      [h("a", { href: "#/channels" }, "到“通知”页点“发送测试”")]],
    [sc.rules_notifying > 0, "在告警规则里勾选这个渠道",
      sc.rules_enabled ? `${sc.rules_notifying}/${sc.rules_enabled} 条启用的规则会发通知` : "没有启用的规则",
      [h("a", { href: "#/alerts" }, "到“告警”页编辑规则"), "（教程第 4.3 节）"]],
    [sc.printers > (sc.printers_pending || 0) && sc.uncovered === 0, "每台打印机离线、耗材不足、出故障时都有人收到通知",
      [sc.uncovered ? [["offline", "离线"], ["supply_low", "耗材不足"], ["fault", "出故障"]].filter(([k]) => (sc.uncovered_kinds || {})[k])
        .map(([k, t]) => `${sc.uncovered_kinds[k]} 台${t}时不会通知`).join("，")
        : (sc.printers > (sc.printers_pending || 0) ? "已批准的打印机全部覆盖" : ""),
      sc.printers_pending ? `${sc.printers_pending} 个客户端队列待批准，批准前不会告警` : ""].filter(Boolean).join("；"),
      sc.uncovered || sc.printers_pending ? [
        ...(sc.uncovered ? [...refLinks(sc.uncovered_sample, (p) => "#/printers/" + p.id), "。检查规则的“适用的分组”（教程第 4.4 节）"] : []),
        ...(sc.printers_pending ? [sc.uncovered ? " " : "", h("a", { href: "#/printers" }, "去打印机页批准")] : []),
      ] : null],
  ];
  const issues = [];
  if (sc.rules_no_channel.length) issues.push(h("div", { class: "notice" }, "这些启用的规则没有选择通知渠道，告警只显示在网页上：", refLinks(sc.rules_no_channel, () => "#/alerts")));
  if (sc.rules_dead_channel.length) issues.push(h("div", { class: "notice bad" }, "这些规则选择的渠道都不能发送（已停用、已删除或不符合发送策略）：", refLinks(sc.rules_dead_channel, () => "#/alerts")));
  if (sc.channels_failing.length) issues.push(h("div", { class: "notice bad" }, "这些渠道最近发送失败、之后没有成功过：", refLinks(sc.channels_failing, () => "#/channels"), "。到“通知”页查看错误"));
  if (sc.channels_unused.length) issues.push(h("div", { class: "notice" }, "这些渠道没有被任何启用的规则使用，不会收到告警：", refLinks(sc.channels_unused, () => "#/alerts")));
  if (sc.channels_untested.length && sc.channels_verified) issues.push(h("div", { class: "notice" }, "这些渠道还没有测试成功过：", refLinks(sc.channels_untested, () => "#/channels")));
  const done = steps.every((x) => x[0]);
  if (compact && done && !issues.length) return null;
  const list = h("ol", { class: "checklist" }, steps.map(([ok, title, status, next]) => h("li", { class: ok ? "done" : "todo" },
    h("span", { class: "mark", "aria-hidden": "true" }, ok ? "✓" : "○"),
    h("div", {}, h("div", {}, h("span", { class: "sr-only" }, ok ? "已完成：" : "未完成："), title),
      h("div", { class: "small muted" }, status, !ok && next ? [" · ", ...next] : null)))));
  return panel(h("h2", {}, done ? "通知设置" : "设置通知（还差 " + steps.filter((x) => !x[0]).length + " 步）"), list, issues);
}

// coveragePanel 说明一台打印机出问题时，哪些规则会发通知、发到哪里；没有时说明为什么。
export function coveragePanel(p, rules, channels, maint) {
  if (p.pending) return panel(h("h2", {}, "通知"), h("p", { class: "notice" }, "这个客户端队列还没有批准，批准前不参与告警、不发通知。"));
  const groupTxt = p.group ? `属于分组“${p.group}”` : "没有分组";
  const rows = [], silent = [];
  for (const r of rules) {
    const applies = !(r.groups || []).length || r.groups.includes(p.group || "");
    if (!applies) continue;
    const kind = (RULEKIND[r.kind] || [, r.kind])[1];
    if (!r.enabled) { silent.push(`规则“${r.name}”（${kind}）已停用`); continue; }
    const { ok, why } = ruleReach(r, channels);
    rows.push(h("tr", {}, h("td", {}, r.name, h("div", { class: "small muted" }, kind)),
      h("td", {}, ok.length ? ok.map((c) => chip(c.name, "ok")) : chip(!(r.channel_ids || []).length ? "不发通知" : "渠道都不能发送", "warn"),
        why.length ? h("div", { class: "small muted" }, why.join("；")) : null)));
  }
  const applies = (r) => r.enabled && (!(r.groups || []).length || r.groups.includes(p.group || ""));
  const silentKinds = [["offline", "离线"], ["supply_low", "耗材不足"], ["fault", "卡纸缺纸等故障"]]
    .filter(([k]) => !rules.some((r) => r.kind === k && applies(r) && ruleReach(r, channels).ok.length)).map(([, t]) => t);
  const other = rules.filter((r) => r.enabled && (r.groups || []).length && !r.groups.includes(p.group || ""));
  const notes = [];
  if (silentKinds.length) notes.push(h("div", { class: silentKinds.length === 3 ? "notice bad" : "notice" },
    `这台打印机${silentKinds.join("、")}时不会发出通知。`,
    other.length ? ` 有 ${other.length} 条规则只适用于其他分组（${other.slice(0, 3).map((r) => r.groups.join("、")).join("；")}），这台打印机${groupTxt}。` : "",
    " ", h("a", { href: "#/alerts" }, "检查告警规则")));
  if (!p.enabled && p.endpoint_kind !== "agent_queue") notes.push(h("div", { class: "notice" }, "已暂停定时轮询：只有手动采集时才会检查告警。"));
  const m = maint.filter((x) => x.enabled && (!(x.groups || []).length || x.groups.includes(p.group || "")));
  if (m.length) notes.push(h("p", { class: "small muted" }, "适用的维护时段（时段内不判定离线、不发离线提醒）：" + m.map((x) => x.name + (x.active ? "（生效中）" : "")).join("、")));
  if (silent.length) notes.push(h("p", { class: "small muted" }, silent.join("；")));
  return panel(h("h2", {}, "通知"), h("p", { class: "small muted" }, `这台打印机${groupTxt}，适用下面的规则：`),
    rows.length ? h("table", {}, rows) : h("p", { class: "muted" }, "没有适用的启用规则。"), notes);
}

// 一条告警的通知情况：已发出 / 正在发送 / 没有发出，以及原因
export function notifyCell(a) {
  const n = a.notify;
  if (!n) return null;
  const kind = { ok: "ok", warn: "warn", bad: "bad" }[n.level] || "";
  if (!n.reasons || !n.reasons.length) return h("div", {}, chip(n.summary, kind));
  return h("details", { class: "why" }, h("summary", {}, chip(n.summary, kind), n.level === "ok" ? "" : " 为什么？"),
    h("ul", { class: "small" }, n.reasons.map((r) => h("li", {}, r))),
    h("div", { class: "small" }, h("a", { href: "#/channels" }, "查看发送记录"), " · ", h("a", { href: "#/alerts" }, "检查规则")));
}
