import { del, get, post, put } from "../api.js";
import { reload } from "../core.js";
import { setupPanel } from "../notify.js";
import { DELIV, EVENT, act, ago, append, ask, chip, field, fmtTime, h, olderLoader, panel, quiet, showErr, toast } from "../ui.js";

// ---------- 通知渠道 ----------
const CHKIND = {
  wecom: { label: "企业微信群机器人", url: "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=…", secret: null,
    help: "在企业微信群里：右上角 … → 添加群机器人 → 新创建一个机器人，复制 Webhook 地址。" },
  dingtalk: { label: "钉钉群机器人", url: "https://oapi.dingtalk.com/robot/send?access_token=…", secret: "加签密钥（SEC 开头）",
    help: "在钉钉群里：群设置 → 机器人 → 添加机器人 → 自定义。安全设置选“加签”（把 SEC 开头的密钥填在下面），或选“自定义关键词”并填“打印机”。" },
  feishu: { label: "飞书群机器人", url: "https://open.feishu.cn/open-apis/bot/v2/hook/…", secret: "签名校验密钥（可选）",
    help: "在飞书群里：设置 → 群机器人 → 添加机器人 → 自定义机器人。可在安全设置里开启“签名校验”（把密钥填在下面），或设置关键词“打印机”。" },
  webhook: { label: "通用 Webhook", url: "https://…", secret: "签名密钥（可选）",
    help: "告警时向该地址 POST 一个 JSON（schema_version、event_id、state、printer、rule、subject、message）。设置签名密钥后请求带 X-PrinterBridge-Signature 头，用于对方校验。" },
};
const DELIV_PAGE = 100;
export async function pageChannels(view) {
  const [channels, deliveries, rules, check] = await Promise.all([get("/channels"), get("/deliveries?limit=" + DELIV_PAGE), get("/rules"),
    quiet(get("/notify/check"))]);
  const usedBy = (c) => rules.filter((r) => r.enabled && (r.channel_ids || []).includes(c.id));
  const names = Object.fromEntries(channels.map((c) => [c.id, c.name]));

  function chForm(c, onDone) {
    const kindSel = h("select", { "data-field": "kind",}, Object.entries(CHKIND).map(([k, v]) => h("option", { value: k }, v.label)));
    const kind = () => (c ? c.kind || "webhook" : kindSel.value);
    const name = h("input", { "data-field": "name", value: c ? c.name : "", required: true, placeholder: "如 运维群机器人" });
    const url = h("input", { "data-field": "url", type: "url", required: !c, autocomplete: "off" });
    const secret = h("input", { "data-field": "secret", type: "password", autocomplete: "new-password" });
    const secretField = field("", secret);
    const clearSecret = h("input", { type: "checkbox" });
    const enabled = h("input", { type: "checkbox", checked: c ? c.enabled : true });
    const help = h("p", { class: "small muted" });
    const err = h("div", { class: "err" });
    const btn = h("button", { class: "primary", type: "submit" }, c ? "保存" : "添加");
    const sync = () => {
      const k = CHKIND[kind()] || CHKIND.webhook;
      url.placeholder = c ? "已保存（" + c.url_hint + "/…），留空表示不修改" : k.url;
      secretField.hidden = !k.secret;
      secretField.firstChild.textContent = k.secret || "";
      secret.placeholder = c && c.secret_set ? "已设置，留空表示不修改" : "可选";
      help.textContent = k.help;
    };
    kindSel.addEventListener("change", sync);
    const form = h("form", { class: "form" }, c ? null : field("类型", kindSel), help, field("名称", name), field("Webhook 地址", url),
      secretField, c && c.secret_set ? h("label", { class: "c" }, clearSecret, "清除签名密钥") : null,
      h("label", { class: "c" }, enabled, "启用"), btn);
    sync();
    form.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      showErr(err);
      const body = { name: name.value, enabled: enabled.checked, revision: c ? c.revision : 0 };
      if (!c) body.kind = kindSel.value;
      if (url.value.trim()) body.url = url.value.trim();
      if (clearSecret.checked) body.secret = "";
      else if (secret.value && !secretField.hidden) body.secret = secret.value;
      try {
        await act(btn, () => c ? put("/channels/" + c.id, body) : post("/channels", body), "已保存");
        onDone();
      } catch (e) { showErr(err, e); }
    });
    return h("div", {}, form, err);
  }

  const list = channels.length
    ? h("div", { class: "scroll" }, h("table", {}, h("tr", {}, ["名称", "类型", "地址", "签名", ""].map((t) => h("th", {}, t))),
      channels.map((c) => {
        const test = h("button", {}, "发送测试");
        test.addEventListener("click", () => act(test, () => post(`/channels/${c.id}/test`)).then((r) => {
          if (r.ok) toast("测试通知发送成功，请到群里或接收方查看");
          else toast("测试失败：" + r.error, true);
          reload();
        }, () => {}));
        const users = usedBy(c);
        const testInfo = c.last_test_at
          ? (c.last_test_ok ? h("div", { class: "small muted" }, "测试成功 " + ago(c.last_test_at))
            : h("div", { class: "small err" }, "测试失败 " + ago(c.last_test_at) + "：" + (c.last_test_error || "")))
          : h("div", { class: "small muted" }, "还没有测试过");
        const useInfo = !c.enabled ? null : users.length
          ? h("div", { class: "small muted" }, "用于规则：" + users.map((r) => r.name).join("、"))
          : h("div", {}, chip("没有规则使用", "warn"), " ", h("a", { class: "small", href: "#/alerts" }, "去规则里勾选"));
        const edit = h("button", {}, "编辑");
        const rm = h("button", { class: "danger" }, "删除");
        const row = h("tr", {},
          h("td", {}, c.name, c.enabled ? null : h("div", {}, chip("已停用")),
            c.policy_error ? h("div", {}, chip("不符合发送策略", "bad"), h("div", { class: "small err" }, c.policy_error)) : null,
            useInfo, testInfo),
          h("td", {}, (CHKIND[c.kind] || CHKIND.webhook).label),
          h("td", { class: "small" }, c.url_hint + "/…"),
          h("td", {}, c.secret_set ? chip("已设置", "ok") : chip("未设置")),
          h("td", {}, h("div", { class: "row" }, test, edit, rm)));
        edit.addEventListener("click", () => { row.after(h("tr", {}, h("td", { colspan: 5 }, chForm(c, reload)))); edit.disabled = true; });
        rm.addEventListener("click", async () => {
          if (!(await ask({ title: "删除通知渠道", body: `删除通知渠道“${c.name}”？尚未发出的通知会被取消。`, ok: "删除", danger: true }))) return;
          act(rm, () => del("/channels/" + c.id), "已删除").then(reload);
        });
        return row;
      })))
    : h("p", { class: "muted" }, "还没有通知渠道。");

  const delivRow = (d) => {
    const [st, sk] = DELIV[d.state] || [d.state, ""];
    const [et] = EVENT[d.event_kind] || [d.event_kind];
    return h("tr", {}, h("td", { class: "small muted" }, fmtTime(d.created_at)), h("td", {}, names[d.channel_id] || "（已删除）"),
      h("td", {}, et), h("td", {}, chip(st, sk), d.state === "pending" && d.attempts ? h("div", { class: "small muted" }, "下次重试 " + ago(d.next_at)) : null),
      h("td", {}, d.attempts), h("td", { class: "small" }, d.last_error || ""));
  };
  let dl = h("p", { class: "muted" }, "还没有发送记录。");
  if (deliveries.length) {
    const table = h("table", {}, h("tr", {}, ["时间", "渠道", "类型", "状态", "次数", "错误"].map((t) => h("th", {}, t))), deliveries.map(delivRow));
    dl = h("div", {}, h("div", { class: "scroll" }, table),
      deliveries.length < DELIV_PAGE ? null : olderLoader("/deliveries", DELIV_PAGE, deliveries[deliveries.length - 1], delivRow, table));
  }

  append(view, h("h1", {}, "通知"),
    check ? setupPanel(check, true) : null,
    panel(h("h2", {}, "通知渠道"), list),
    panel(h("h2", {}, "添加通知渠道"), chForm(null, reload),
      h("p", { class: "small muted" }, "添加后点“发送测试”确认能收到，再到“告警”页面为规则勾选这个渠道。发送失败会自动重试，最长 24 小时。")),
    panel(h("h2", {}, "最近发送"), dl));
}
