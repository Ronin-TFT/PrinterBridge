import { get } from "../api.js";
import { every, jobButton, me } from "../core.js";
import { handlingChips, setupPanel } from "../notify.js";
import { ago, append, bar, chip, durLabel, h, jobChip, jobText, normDur, panel, quiet } from "../ui.js";

// ---------- 概览 ----------
export async function pageDashboard(view) {
  const box = h("div");
  let refresh = () => load();
  const pollBtn = jobButton("立即轮询全部", "primary", "/polls", "已开始轮询", () => refresh());
  append(view, h("div", { class: "row spread" }, h("h1", {}, "概览"), pollBtn), box);

  async function load() {
    const [d, check] = await Promise.all([get("/dashboard"), me.role === "admin" ? quiet(get("/notify/check")) : null]);
    const c = d.counts;
    const card = (n, l, href) => h("a", { class: "card", href }, h("div", { class: "n" }, n), h("div", { class: "l" }, l));
    const cards = h("div", { class: "cards" },
      card(c.total, "打印机", "#/printers"),
      card(c.reachable, "在线", "#/printers"),
      card(c.unreachable, "无法连接", "#/printers?reach=unreachable"),
      card(d.alerts.length, "正在告警", "#/alerts"),
      card(d.low_supplies.length, "耗材不足", "#/printers?low=1"));
    const notes = [];
    if (c.review) notes.push(h("p", {}, chip("需确认", "warn"), ` 有 ${c.review} 台打印机的序列号变了（可能换了设备），请到打印机详情中确认。`));
    if (c.pending) notes.push(h("p", {}, chip("待批准", "warn"), ` 客户端上报了 ${c.pending} 个新的打印队列，`, h("a", { href: "#/printers?q=" + encodeURIComponent("客户端队列") }, "去批准")));
    if (d.failed_deliveries) notes.push(h("p", {}, chip("通知失败", "bad"), ` 最近 24 小时有 ${d.failed_deliveries} 条通知发送失败，`, h("a", { href: "#/channels" }, "查看")));
    if (c.detected_only) notes.push(h("p", { class: "muted" }, `${c.detected_only} 台设备只识别到型号、读不到耗材数据（可能未开启 SNMP，或 community 不对）。`));

    const low = d.low_supplies.length
      ? h("table", {}, h("tr", {}, h("th", {}, "打印机"), h("th", {}, "耗材"), h("th", {}, "余量")),
        d.low_supplies.map((s, i) => h("tr", {},
          h("td", {}, h("a", { href: "#/printers/" + s.printer_id }, s.printer), h("div", { class: "small muted" }, s.address)),
          h("td", {}, s.supply), h("td", {}, bar(s.percent, true, s.color, i)))))
      : h("p", { class: "muted" }, "没有余量不足的耗材。");
    const alerts = d.alerts.length
      ? h("table", {}, d.alerts.map((a) => h("tr", {},
        h("td", {}, h("a", { href: "#/printers/" + a.printer_id }, a.printer_name || a.printer_ip)),
        h("td", {}, a.rule_name, a.subject_name ? " · " + a.subject_name : "", " ", handlingChips(a)),
        h("td", { class: "small muted" }, ago(a.fired_at)))))
      : h("p", { class: "muted" }, "当前没有告警。");
    const jobs = d.jobs.length
      ? h("table", {}, d.jobs.map((j) => h("tr", {}, h("td", {}, jobText(j)), h("td", {}, jobChip(j.state)), h("td", { class: "small muted" }, ago(j.created_at)))))
      : h("p", { class: "muted" }, "还没有任务。");
    const pollInfo = normDur(d.poll_every) === "0"
      ? "自动轮询已关闭"
      : `每 ${durLabel(d.poll_every)} 自动轮询一次，下次：${ago(d.next_poll_at)}`;
    box.replaceChildren(); append(box, cards, ...notes, check ? setupPanel(check, true) : null,
      h("div", { class: "grid" },
        panel(h("h2", {}, "耗材不足"), low),
        panel(h("h2", {}, "正在告警"), alerts),
        panel(h("div", { class: "row spread" }, h("h2", {}, "最近任务"), h("a", { href: "#/jobs" }, "全部")), jobs,
          h("p", { class: "small muted" }, pollInfo))));
    if (!c.total && !check) {
      box.prepend(panel(h("h2", {}, "开始使用"),
        h("p", {}, "还没有打印机。可以 ", h("a", { href: "#/scans" }, "扫描网段自动发现"), "，或在 ",
          h("a", { href: "#/printers" }, "打印机"), " 页面按 IP 手动添加。")));
    }
  }
  await load();
  refresh = every(10000, load);
}
