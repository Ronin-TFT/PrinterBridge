import { del, get, post, put } from "../api.js";
import { me, reload } from "../core.js";
import { WEEK, groupsText, handlingChips, notifyCell, ruleReach, setupPanel, splitGroups } from "../notify.js";
import { EVENT, FAULTS, RULEKIND, act, append, ask, chip, durSelect, field, fmtTime, h, panel, quiet, showErr, toast, tzToISO, tzWall } from "../ui.js";

// ---------- 告警 ----------
export async function pageAlerts(view) {
  const admin = me.role === "admin";
  const [alerts, events, rules, channels, maint, printers] = await Promise.all([
    get("/alerts"), get("/alert-events?limit=100"), get("/rules"),
    admin ? get("/channels") : Promise.resolve([]), get("/maintenance"), get("/printers")]);
  const groups = [...new Set(printers.map((p) => p.group).filter(Boolean))].sort();
  const groupList = h("datalist", { id: "pb-groups" }, groups.map((g) => h("option", { value: g })));
  const groupHint = groups.length ? "现有分组：" + groups.join("、") + "。多个分组用逗号分开，留空表示所有打印机。" : "打印机还没有设置分组（在打印机详情里设置）。留空表示所有打印机。";

  // 正在告警：确认 / 暂停提醒
  function alertActions(a) {
    const box = h("div", { class: "row" });
    const body = (extra) => Object.assign({ key: a.key, episode_id: a.episode_id }, extra || {});
    const done = (msg) => () => { toast(msg); reload(); };
    if (!a.acked_at) {
      const b = h("button", {}, "确认");
      b.addEventListener("click", async () => {
        const r = await ask({
          title: "确认告警",
          body: [h("p", {}, `${a.printer_name || a.printer_ip} · ${a.rule_name}${a.subject_name ? " · " + a.subject_name : ""}`),
            h("p", { class: "small muted" }, "确认表示有人在处理：之后不再重复提醒（规则设置了“恢复时也通知”时，恢复后仍会通知）。告警结束后再次出现需要重新确认。")],
          ok: "确认",
          note: { label: "备注（可选，其他人能看到）", placeholder: "如：已订墨盒，周三更换" },
        });
        if (!r) return;
        act(b, () => post("/alerts/ack", body({ note: r.note }))).then(done("已确认"), () => reload());
      });
      box.append(b);
    } else {
      const b = h("button", {}, "撤销确认");
      b.addEventListener("click", () => act(b, () => post("/alerts/unack", body())).then(done("已撤销确认"), () => reload()));
      box.append(b);
    }
    const snoozing = a.snooze_until && new Date(a.snooze_until) > new Date();
    if (snoozing) {
      const b = h("button", {}, "取消暂停");
      b.addEventListener("click", () => act(b, () => post("/alerts/unsnooze", body())).then(done("已取消暂停"), () => reload()));
      box.append(b);
    } else if (!a.acked_at) {
      const sel = h("select", {}, h("option", { value: "" }, "暂停提醒…"),
        [["1h", "1 小时"], ["4h", "4 小时"], ["24h", "1 天"], ["72h", "3 天"], ["168h", "7 天"]].map(([v, t]) => h("option", { value: v }, t)));
      sel.addEventListener("change", () => {
        if (!sel.value) return;
        act(sel, () => post("/alerts/snooze", body({ duration: sel.value }))).then(done("已暂停提醒"), () => reload());
      });
      box.append(sel);
    }
    return box;
  }
  const active = alerts.length
    ? h("div", { class: "scroll" }, h("table", {}, h("tr", {}, ["打印机", "规则", "当前值", "开始于", admin ? "通知" : null, "处理"].filter(Boolean).map((t) => h("th", {}, t))),
      alerts.map((a) => h("tr", {},
        h("td", {}, h("a", { href: "#/printers/" + a.printer_id }, a.printer_name || a.printer_ip),
          h("div", { class: "small muted" }, [a.printer_ip, a.printer_group].filter(Boolean).join(" · "))),
        h("td", {}, a.rule_name, a.subject_name ? " · " + a.subject_name : ""),
        h("td", {}, a.rule_kind === "supply_low" ? a.value + "%" : a.rule_kind === "fault" ? "未处理" : `连续 ${a.value} 次失败`),
        h("td", { class: "small muted" }, fmtTime(a.fired_at)),
        admin ? h("td", {}, notifyCell(a)) : null,
        h("td", {}, h("div", { class: "row" }, handlingChips(a)),
          a.acked_at ? h("div", { class: "small muted" }, `${a.acked_by} 于 ${fmtTime(a.acked_at)} 确认`, a.ack_note ? "：" + a.ack_note : "") : null,
          alertActions(a))))))
    : h("p", { class: "muted" }, "当前没有告警。");

  const evs = events.length
    ? h("div", { class: "scroll" }, h("table", {}, events.map((e) => {
      const [t, k] = EVENT[e.kind] || [e.kind, ""];
      return h("tr", {}, h("td", { class: "small muted" }, fmtTime(e.at)), h("td", {}, chip(t, k)), h("td", {}, e.message));
    })))
    : h("p", { class: "muted" }, "还没有告警记录。");

  // 规则
  function ruleForm(r, onDone) {
    const kind = r ? r.kind : "supply_low";
    const kindSel = h("select", { "data-field": "kind" }, h("option", { value: "supply_low" }, "耗材余量不足"), h("option", { value: "offline" }, "打印机离线"),
      h("option", { value: "fault" }, "设备故障（卡纸、缺纸等）"));
    const name = h("input", { "data-field": "name", value: r ? r.name : "", required: true, placeholder: "如 行政楼打印机离线" });
    const enabled = h("input", { type: "checkbox", checked: r ? r.enabled : true });
    const th = h("input", { "data-field": "threshold", type: "number", min: 0, max: 99, value: r ? r.threshold : 15 });
    const cl = h("input", { "data-field": "clear", type: "number", min: 1, max: 100, value: r ? r.clear : 20 });
    const forN = h("input", { "data-field": "for_samples", type: "number", min: 1, max: 20, value: r ? r.for_samples : 2 });
    const rep = durSelect(r ? r.repeat_every : "24h", ["0", "1h", "4h", "12h", "24h"]);
    rep.dataset.field = "repeat_every";
    const rec = h("input", { type: "checkbox", checked: r ? r.recovery : true });
    const grp = h("input", { "data-field": "groups", value: r ? (r.groups || []).join(", ") : "", placeholder: "留空 = 所有打印机", list: "pb-groups" });
    const chs = channels.map((c) => {
      const cb = h("input", { type: "checkbox", checked: r ? (r.channel_ids || []).includes(c.id) : false, value: c.id });
      return { cb, label: h("label", { class: "c" }, cb, c.name) };
    });
    const lowBox = h("div", {}, field("余量低于等于（%）时告警", th), field("余量回到（%）以上时恢复", cl));
    const watched = r && r.kind === "fault" ? r.faults || [] : ["jam", "paper_empty", "door_open", "service"];
    const allFaults = r && r.kind === "fault" && !watched.length; // 旧规则没有列出 = 全部
    const fcs = FAULTS.map(([v, t]) => {
      const cb = h("input", { type: "checkbox", value: v, checked: allFaults || watched.includes(v) });
      return { cb, label: h("label", { class: "c" }, cb, t) };
    });
    const faultBox = h("div", { class: "f", "data-field": "faults" },
      h("span", {}, "关注的故障"),
      h("div", { class: "faults" }, fcs.map((x) => x.label)),
      h("p", { class: "small muted" }, "读到这些故障时告警，故障解除后恢复。连不上打印机时由离线规则负责，这里不会误报为“已解除”。"));
    const forLabel = h("span", {});
    const sync = () => {
      const k = r ? kind : kindSel.value;
      lowBox.hidden = k !== "supply_low";
      name.placeholder = { supply_low: "如 行政楼耗材不足", offline: "如 行政楼打印机离线", fault: "如 行政楼卡纸缺纸" }[k];
      // 隐藏的输入框仍会做表单校验（如恢复线 min=1）：不用时禁用，避免挡住其他类型规则的保存
      th.disabled = cl.disabled = k !== "supply_low";
      faultBox.hidden = k !== "fault";
      for (const x of fcs) x.cb.disabled = k !== "fault";
      forLabel.textContent = { supply_low: "连续几次采集满足才告警", offline: "连续失败几次判定离线", fault: "连续几次读到故障才告警（每次轮询读一次）" }[k];
    };
    kindSel.addEventListener("change", sync);
    const err = h("div", { class: "err" });
    const btn = h("button", { class: "primary", type: "submit" }, r ? "保存" : "添加规则");
    const chBox = channels.length
      ? h("div", { class: "row", "data-field": "channel_ids" }, h("span", { class: "muted" }, "发送到："), chs.map((x) => x.label))
      : h("p", { class: "small muted" }, "还没有通知渠道，告警只会显示在这里。", h("a", { href: "#/channels" }, "添加通知渠道"));
    const form = h("form", { class: "form" },
      r ? null : field("类型", kindSel),
      field("名称", name), lowBox, faultBox,
      h("label", { class: "f" }, forLabel, forN),
      field("持续告警时重复提醒", rep),
      field("适用的分组", grp, groupHint),
      chBox,
      h("label", { class: "c" }, rec, "恢复时也通知"),
      h("label", { class: "c" }, enabled, "启用"),
      btn);
    sync();
    form.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      showErr(err);
      const body = {
        name: name.value, enabled: enabled.checked, threshold: +th.value, clear: +cl.value, for_samples: +forN.value,
        repeat_every: rep.value === "0" ? "" : rep.value, recovery: rec.checked, groups: splitGroups(grp.value),
        channel_ids: chs.filter((x) => x.cb.checked).map((x) => x.cb.value),
        faults: fcs.filter((x) => x.cb.checked).map((x) => x.cb.value),
      };
      if ((r ? kind : kindSel.value) === "fault" && !body.faults.length) return showErr(err, Object.assign(new Error("请至少选择一种故障"), { field: "faults" }));
      try {
        if (r) await act(btn, () => put("/rules/" + r.id, Object.assign(body, { revision: r.revision })), "已保存");
        else await act(btn, () => post("/rules", Object.assign(body, { kind: kindSel.value })), "已添加");
        onDone();
      } catch (e) { showErr(err, e); }
    });
    return h("div", {}, form, err);
  }
  function ruleRow(r) {
    const faultText = () => (r.faults || []).length ? FAULTS.filter(([v]) => r.faults.includes(v)).map(([, t]) => t).join("、") : "全部故障";
    const desc = [r.kind === "supply_low" ? `余量 ≤ ${r.threshold}% 告警，≥ ${r.clear}% 恢复`
      : r.kind === "fault" ? `${faultText()}，连续 ${r.for_samples} 次读到告警` : `连续 ${r.for_samples} 次连不上`,
      groupsText(r.groups),
      (r.channel_ids || []).length ? `发送到 ${r.channel_ids.length} 个渠道` : "不发通知"].join(" · ");
    const reachR = ruleReach(r, channels);
    const warnR = !admin || !r.enabled ? null
      : !(r.channel_ids || []).length ? h("div", {}, chip("没有通知渠道", "warn"), h("span", { class: "small muted" }, " 告警只显示在网页上"))
        : !reachR.ok.length ? h("div", {}, chip("渠道都不能发送", "bad"), h("span", { class: "small muted" }, " " + reachR.why.join("；")))
          : reachR.why.length ? h("div", { class: "small muted" }, reachR.why.join("；")) : null;
    const edit = h("button", {}, "编辑");
    const rm = h("button", { class: "danger" }, "删除");
    const row = h("tr", {}, h("td", {}, r.name, r.enabled ? null : h("div", {}, chip("已停用"))),
      h("td", {}, (RULEKIND[r.kind] || [r.kind])[0]), h("td", { class: "small" }, desc, warnR),
      admin ? h("td", {}, h("div", { class: "row" }, edit, rm)) : null);
    edit.addEventListener("click", () => { row.after(h("tr", {}, h("td", { colspan: 4 }, ruleForm(r, reload)))); edit.disabled = true; });
    rm.addEventListener("click", async () => {
      if (!(await ask({ title: "删除规则", body: `删除规则“${r.name}”？它的告警会关闭，尚未发出的通知会取消。`, ok: "删除", danger: true }))) return;
      act(rm, () => del("/rules/" + r.id), "已删除").then(reload);
    });
    return row;
  }
  const ruleBox = panel(h("h2", {}, "告警规则"),
    h("div", { class: "scroll" }, h("table", {}, rules.map(ruleRow))),
    h("p", { class: "small muted" }, "一台打印机可以同时符合多条规则，每条规则各自告警、各自通知。按楼栋分别通知时，可以为每个分组建一条规则，再把默认规则停用或限定分组。"),
    admin ? h("details", {}, h("summary", {}, "添加规则"), ruleForm(null, reload)) : null);

  // 维护时段
  function maintForm(m, onDone) {
    const name = h("input", { "data-field": "name", value: m ? m.name : "", required: true, placeholder: "如 教学楼晚上断电" });
    const kind = h("select", { "data-field": "kind",}, h("option", { value: "weekly", selected: !m || m.kind === "weekly" }, "每周重复"),
      h("option", { value: "once", selected: m && m.kind === "once" }, "一次性（如放假、停电检修）"));
    const days = WEEK.map((t, i) => {
      const cb = h("input", { type: "checkbox", value: i, checked: m ? (m.days || []).includes(i) : i >= 1 && i <= 5 });
      return { cb, label: h("label", { class: "c" }, cb, "周" + t) };
    });
    const start = h("input", { "data-field": "start", type: "time", value: m && m.start ? m.start : "22:00" });
    const end = h("input", { "data-field": "end", type: "time", value: m && m.end ? m.end : "07:00" });
    const from = h("input", { "data-field": "from", type: "datetime-local", value: m && m.from ? tzWall(m.from, m.time_zone) : "" });
    const to = h("input", { "data-field": "to", type: "datetime-local", value: m && m.to ? tzWall(m.to, m.time_zone) : "" });
    const tz = h("input", { "data-field": "time_zone", value: m ? m.time_zone : "Asia/Shanghai" });
    const grp = h("input", { "data-field": "groups", value: m ? (m.groups || []).join(", ") : "", placeholder: "留空 = 所有打印机", list: "pb-groups" });
    const enabled = h("input", { type: "checkbox", checked: m ? m.enabled : true });
    const weekly = h("div", {}, h("div", { class: "row", "data-field": "days" }, days.map((d) => d.label)),
      h("div", { class: "row" }, field("开始", start), field("结束", end)),
      h("p", { class: "small muted" }, "结束早于开始表示跨过午夜（如 22:00 到第二天 07:00），算在开始那一天。"));
    const once = h("div", { class: "row" }, field("开始", from), field("结束", to));
    const sync = () => { weekly.hidden = kind.value !== "weekly"; once.hidden = kind.value !== "once"; };
    kind.addEventListener("change", sync);
    sync();
    const err = h("div", { class: "err" });
    const btn = h("button", { class: "primary", type: "submit" }, m ? "保存" : "添加维护时段");
    const form = h("form", { class: "form" }, field("名称", name), field("类型", kind), weekly, once,
      field("时区", tz, "时段的开始、结束时间都按这个时区计算，一般不用改"),
      field("适用的分组", grp, groupHint), h("label", { class: "c" }, enabled, "启用"), btn);
    form.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      showErr(err);
      const body = { name: name.value, kind: kind.value, time_zone: tz.value.trim(), groups: splitGroups(grp.value), enabled: enabled.checked };
      if (kind.value === "weekly") Object.assign(body, { days: days.filter((d) => d.cb.checked).map((d) => +d.cb.value), start: start.value, end: end.value });
      else {
        if (!from.value || !to.value) return showErr(err, new Error("请填写开始和结束时间"));
        const f = tzToISO(from.value, body.time_zone), t = tzToISO(to.value, body.time_zone);
        if (!f || !t) return showErr(err, new Error("时间或时区不对：请检查时区名称（如 Asia/Shanghai），或避开夏令时切换时不存在的时刻"));
        Object.assign(body, { from: f, to: t });
      }
      try {
        if (m) await act(btn, () => put("/maintenance/" + m.id, Object.assign(body, { revision: m.revision })), "已保存");
        else await act(btn, () => post("/maintenance", body), "已添加");
        onDone();
      } catch (e) { showErr(err, e); }
    });
    return h("div", {}, form, err);
  }
  function maintRow(m) {
    const when = m.kind === "weekly"
      ? `每周${(m.days || []).map((d) => WEEK[d]).join("、")} ${m.start}–${m.end}`
      : `${tzWall(m.from, m.time_zone).replace("T", " ")} – ${tzWall(m.to, m.time_zone).replace("T", " ")}`;
    const edit = h("button", {}, "编辑");
    const rm = h("button", { class: "danger" }, "删除");
    const row = h("tr", {}, h("td", {}, m.name, h("div", {}, m.active ? chip("生效中", "warn") : null, m.enabled ? null : chip("已停用"))),
      h("td", { class: "small" }, when, h("div", { class: "muted" }, groupsText(m.groups) + (m.time_zone !== "Asia/Shanghai" ? " · " + m.time_zone : ""))),
      admin ? h("td", {}, h("div", { class: "row" }, edit, rm)) : null);
    edit.addEventListener("click", () => { row.after(h("tr", {}, h("td", { colspan: 3 }, maintForm(m, reload)))); edit.disabled = true; });
    rm.addEventListener("click", async () => {
      if (!(await ask({ title: "删除维护时段", body: `删除维护时段“${m.name}”？`, ok: "删除", danger: true }))) return;
      act(rm, () => del("/maintenance/" + m.id), "已删除").then(reload);
    });
    return row;
  }
  const maintBox = panel(h("h2", {}, "维护时段"),
    h("p", { class: "small muted" }, "例如教室晚上和周末断电。时段内打印机连不上不算离线，读到的卡纸、缺纸等故障也不计入，都不发通知；已有的离线、故障告警不再提醒，时段结束后照常恢复。耗材告警不受影响。"),
    maint.length ? h("div", { class: "scroll" }, h("table", {}, maint.map(maintRow))) : h("p", { class: "muted" }, "还没有维护时段。"),
    admin ? h("details", {}, h("summary", {}, "添加维护时段"), maintForm(null, reload)) : null);

  const check = admin ? await quiet(get("/notify/check")) : null;
  append(view, groupList, h("h1", {}, "告警"), check ? setupPanel(check, true) : null,
    panel(h("h2", {}, "正在告警"), active,
      alerts.length ? h("p", { class: "small muted" }, "“确认”表示有人在处理：不再提醒；规则勾选了“恢复时也通知”时，恢复后仍会通知。告警结束后再次出现需要重新确认。“暂停提醒”到期后按原来的间隔继续提醒。") : null),
    ruleBox, maintBox, panel(h("h2", {}, "最近记录"), evs));
}
