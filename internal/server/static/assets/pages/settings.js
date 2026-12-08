import { del, get, post, put } from "../api.js";
import { reload } from "../core.js";
import { act, ago, append, ask, chip, durSelect, field, fmtTime, h, panel, quiet, showErr } from "../ui.js";

// ---------- 设置 ----------
export async function pageSettings(view) {
  const [s, tokens, sys] = await Promise.all([get("/settings"), get("/tokens"), get("/system")]);

  // 采集设置（SNMP community / v3 账号在“凭据”页管理）
  const poll = durSelect(s.poll_every, ["0", "5m", "15m", "30m", "1h", "4h", "12h", "24h"]);
  poll.dataset.field = "poll_every";
  const keep = h("input", { "data-field": "retention_days", type: "number", min: 1, max: 365, value: s.retention_days });
  const err = h("div", { class: "err" });
  const btn = h("button", { class: "primary", type: "submit" }, "保存");
  const form = h("form", {}, h("div", { class: "form" }, field("自动轮询间隔", poll), field("历史保留（天）", keep)),
    h("p", { class: "small muted" }, "SNMP community、SNMPv3 账号等在 ", h("a", { href: "#/credentials" }, "凭据"), " 页面管理。"), btn);
  form.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    showErr(err);
    const body = { poll_every: poll.value === "0" ? "" : poll.value, retention_days: +keep.value, revision: s.revision };
    try {
      await act(btn, () => put("/settings", body), "已保存");
      reload();
    } catch (e) { showErr(err, e); }
  });

  // API 令牌
  const tokList = h("div");
  const showToken = (title, r) => tOut.replaceChildren(panel(h("p", {}, title + "它只显示这一次，请立即复制保存："), h("div", { class: "secret" }, r.token),
    h("p", { class: "small muted" }, "使用方法：请求头 Authorization: Bearer <令牌>，例如 GET /api/v1/printers")));
  const expiryText = (t) => {
    if (t.replaced_by) return [chip(t.expired ? "已更换，已失效" : "已更换", t.expired ? "" : "warn"), t.expired ? null : h("div", { class: "small muted" }, "旧令牌 " + fmtTime(t.expires_at) + " 失效")];
    if (t.expired) return chip("已过期", "bad");
    if (!t.expires_at) return h("span", { class: "muted" }, "不过期");
    return t.expiring ? [fmtTime(t.expires_at), " ", chip("即将过期，请更换", "warn")] : fmtTime(t.expires_at);
  };
  const drawTokens = (tokens) => tokList.replaceChildren(tokens.length
    ? h("div", { class: "scroll" }, h("table", {}, h("tr", {}, ["名称", "权限", "创建", "最近使用", "有效期", ""].map((t) => h("th", {}, t))),
      tokens.map((t) => {
        const rm = h("button", { class: "danger" }, "吊销");
        rm.addEventListener("click", async () => {
          if (!(await ask({ title: "吊销令牌", body: `吊销令牌“${t.name}”？使用它的脚本将立即无法访问。`, ok: "吊销", danger: true }))) return;
          act(rm, () => del("/tokens/" + t.id), "已吊销").then(refreshTokens);
        });
        let rot = null;
        if (!t.replaced_by && !t.expired) {
          rot = h("button", {}, "更换");
          rot.addEventListener("click", async () => {
            if (!(await ask({ title: "更换令牌", body: `更换令牌“${t.name}”？\n会生成一个同名、同权限的新令牌；旧令牌在 24 小时后失效，这期间新旧令牌都能用，请尽快把脚本改为新令牌。\n如果令牌已经泄露，请不要更换，直接“吊销”，让它立即失效。`, ok: "更换" }))) return;
            try {
              const r = await act(rot, () => post(`/tokens/${t.id}/rotate`, { overlap_hours: 24 }));
              showToken("新令牌已生成，旧令牌将于 " + fmtTime(r.old.expires_at) + " 失效。", r);
              refreshTokens();
            } catch (e) { /* 已提示 */ }
          });
        }
        return h("tr", {}, h("td", {}, t.name, t.replaces ? h("div", { class: "small muted" }, "由旧令牌更换而来") : null),
          h("td", {}, t.scope === "operate" ? "读取 + 触发任务" : "只读"),
          h("td", { class: "small muted" }, fmtTime(t.created_at)), h("td", { class: "small muted" }, ago(t.last_used_at)),
          h("td", { class: "small" }, expiryText(t)), h("td", {}, h("div", { class: "row" }, rot, rm)));
      })))
    : h("p", { class: "muted" }, "还没有 API 令牌。"));
  const refreshTokens = () => quiet(get("/tokens").then(drawTokens));
  drawTokens(tokens);
  const tName = h("input", { "data-field": "name", required: true, placeholder: "如 监控脚本" });
  const tScope = h("select", { "data-field": "scope",}, h("option", { value: "read" }, "只读"), h("option", { value: "operate" }, "读取 + 触发扫描/轮询"));
  const tDays = h("select", { "data-field": "expires_days",}, [["90", "90 天"], ["30", "30 天"], ["180", "180 天"], ["365", "1 年"], ["730", "2 年"], ["0", "不过期"]]
    .map(([v, t]) => h("option", { value: v }, t)));
  const tBtn = h("button", { class: "primary", type: "submit" }, "创建令牌");
  const tOut = h("div");
  const tForm = h("form", { class: "form" }, field("名称", tName), field("权限", tScope),
    field("有效期", tDays, "到期后自动失效；快到期时点“更换”生成新令牌，旧令牌再保留 24 小时"), tBtn);
  tForm.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    try {
      const r = await act(tBtn, () => post("/tokens", { name: tName.value, scope: tScope.value, expires_days: +tDays.value }));
      showToken("令牌已创建。", r);
      tName.value = "";
      refreshTokens();
    } catch (e) { /* 已提示 */ }
  });

  // 通用 Webhook 的发送策略
  const eg = s.egress || { https_only: false, allow_http: [], allow: [] };
  const httpsOnly = h("input", { type: "checkbox", checked: eg.https_only });
  const allowHTTP = h("textarea", { "data-field": "allow_http", rows: 3, placeholder: "如 alerts.intranet.lan 或 192.168.10.0/24" }, eg.allow_http.join("\n"));
  const allow = h("textarea", { "data-field": "allow", rows: 4, placeholder: "留空表示不限制；如\nhooks.example.com\n*.corp.example.com\n10.0.0.0/8" }, eg.allow.join("\n"));
  const eErr = h("div", { class: "err" });
  const eOut = h("div");
  const eBtn = h("button", { class: "primary", type: "submit" }, "保存");
  const lines = (t) => t.value.split(/[\n,]/).map((x) => x.trim()).filter(Boolean);
  const eForm = h("form", {},
    h("label", { class: "c" }, httpsOnly, "只允许 https:// 地址"),
    h("div", { class: "form" },
      field("仍允许用 http:// 的内部接收方", allowHTTP, "每行一个：主机名、*.域名、IP 或网段。只在勾选上一项时生效"),
      field("只允许发送到", allow, "每行一个；留空表示不限制。主机名按地址匹配，IP 和网段按实际连接的地址匹配")),
    h("p", { class: "small muted" }, "只影响通用 Webhook；群机器人本来就只能发到企业微信、钉钉、飞书的官方地址。修改后，不符合的渠道会在“通知”页标出，发送会直接失败。"),
    eBtn);
  eForm.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    showErr(eErr);
    eOut.replaceChildren();
    try {
      const r = await act(eBtn, () => put("/settings/egress", { https_only: httpsOnly.checked, allow_http: lines(allowHTTP), allow: lines(allow), revision: s.revision }), "已保存");
      s.revision = r.revision;
      allowHTTP.value = r.egress.allow_http.join("\n");
      allow.value = r.egress.allow.join("\n");
      if (r.blocked_channels.length) {
        eOut.replaceChildren(h("div", { class: "small err" }, "这些通知渠道不符合新的策略，发送会失败：",
          h("ul", {}, r.blocked_channels.map((c) => h("li", {}, `${c.name}：${c.reason}`)))));
      }
    } catch (e) { showErr(eErr, e); }
  });

  // 修改密码
  const cur = h("input", { "data-field": "current_password", type: "password", autocomplete: "current-password", required: true });
  const np = h("input", { "data-field": "new_password", type: "password", autocomplete: "new-password", required: true, minlength: 10 });
  const np2 = h("input", { type: "password", autocomplete: "new-password", required: true });
  const pErr = h("div", { class: "err" });
  const pBtn = h("button", { class: "primary", type: "submit" }, "修改密码");
  const pForm = h("form", { class: "form" }, field("当前密码", cur), field("新密码（至少 10 个字符）", np), field("再次输入新密码", np2), pBtn);
  pForm.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    showErr(pErr);
    if (np.value !== np2.value) return showErr(pErr, new Error("两次输入的新密码不一致"));
    try {
      await act(pBtn, () => put("/auth/password", { current_password: cur.value, new_password: np.value }), "密码已修改，其他设备上的登录已退出");
      pForm.reset();
    } catch (e) { showErr(pErr, e); }
  });

  append(view, h("h1", {}, "设置"),
    panel(h("h2", {}, "采集"), form, err),
    panel(h("h2", {}, "通知发送策略"), eForm, eErr, eOut),
    panel(h("h2", {}, "API 令牌"), h("p", { class: "small muted" }, "供脚本或其他系统读取数据、触发扫描。令牌不能修改设置。"), tokList, h("br"), tForm, tOut),
    panel(h("h2", {}, "修改密码"), pForm, pErr),
    panel(h("h2", {}, "系统"), h("dl", { class: "kv" },
      h("dt", {}, "版本"), h("dd", {}, sys.version),
      h("dt", {}, "监听地址"), h("dd", {}, sys.listen + (sys.tls ? "（HTTPS）" : "（HTTP）")),
      h("dt", {}, "启动时间"), h("dd", {}, fmtTime(sys.started_at)),
      sys.checks ? h("dt", {}, "运行状态") : null,
      sys.checks ? h("dd", {}, readyText(sys)) : null,
      sys.tls_expires_at ? h("dt", {}, "证书到期") : null,
      sys.tls_expires_at ? h("dd", {}, fmtTime(sys.tls_expires_at),
        new Date(sys.tls_expires_at) - Date.now() < 30 * 86400e3 ? [" ", chip("请尽快续期", "bad"), h("div", { class: "small muted" }, "在服务器上运行 printerbridge cert renew，然后重启服务")] : null) : null,
      sys.maintenance ? h("dt", {}, "最近一次清理") : null,
      sys.maintenance ? h("dd", {}, maintText(sys.maintenance)) : null)));
}

// 就绪检查：数据库、计划任务、通知发送
const CHECK_NAMES = { database: "数据库", scheduler: "计划任务", dispatcher: "通知发送" };
function readyText(sys) {
  if (sys.ready) return chip("正常", "ok");
  return [chip("异常", "bad"), ...sys.checks.filter((c) => !c.ok)
    .map((c) => h("div", { class: "small err" }, `${CHECK_NAMES[c.name] || c.name}：${c.detail || "未通过"}`))];
}

// 最近一次清理过期数据的结果
function maintText(m) {
  const parts = [["耗材读数", m.history], ["告警事件", m.events], ["任务", m.jobs], ["通知记录", m.deliveries], ["登录会话", m.sessions]]
    .filter(([, n]) => n > 0).map(([t, n]) => `${t} ${n} 条`);
  return [fmtTime(m.at), "，", parts.length ? "删除 " + parts.join("、") : "没有需要删除的数据", `，用时 ${(m.duration_ms / 1000).toFixed(1)} 秒`,
    m.incomplete ? [" ", chip("未完成，下次继续", "warn")] : null,
    m.error ? [" ", chip("出错", "bad"), h("div", { class: "small err" }, m.error)] : null];
}
