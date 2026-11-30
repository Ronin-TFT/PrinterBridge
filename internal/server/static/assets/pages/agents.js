import { del, get, post } from "../api.js";
import { reload } from "../core.js";
import { act, ago, append, ask, chip, field, fmtTime, h, panel, showErr } from "../ui.js";

// ---------- 主机客户端 ----------
export async function pageAgents(view) {
  const d = await get("/agents");
  const result = h("div", {});
  const name = h("input", { "data-field": "name", placeholder: "可选，如 前台电脑" });
  const btn = h("button", { class: "primary", type: "submit" }, "生成注册码");
  const err = h("div", { class: "err" });
  const form = h("form", { class: "form" }, field("备注", name, "注册后作为客户端名称；不填则用电脑的主机名"), btn);
  const server = location.origin;
  const fpArg = d.server_fingerprint ? ` -server-fingerprint ${d.server_fingerprint}` : "";
  form.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    showErr(err);
    try {
      const r = await act(btn, () => post("/agents/enroll-codes", { name: name.value }));
      result.replaceChildren(panel(h("h2", {}, "注册码（只显示这一次，15 分钟内有效，只能用一次）"),
        h("div", { class: "secret" }, r.code),
        h("p", {}, "在连接了打印机的电脑上运行下面的命令，在提示时粘贴注册码（注册码不要写在命令行里）："),
        h("p", {}, h("b", {}, "Windows"), "（以管理员身份打开 PowerShell，进入 printerbridge.exe 所在目录）："),
        h("div", { class: "secret" }, `.\\printerbridge.exe agent enroll -server ${server}${fpArg}`),
        h("div", { class: "secret" }, ".\\printerbridge.exe service install -- agent run"),
        h("div", { class: "secret" }, ".\\printerbridge.exe service start -name PrinterBridgeAgent"),
        h("p", {}, h("b", {}, "Linux"), "（在解压后的安装包目录里）："),
        h("div", { class: "secret" }, `sudo sh scripts/install-linux.sh agent -server ${server}` + (d.server_fingerprint ? ` -fingerprint ${d.server_fingerprint}` : "")),
        h("p", { class: "small muted" }, "Linux 读取本机 CUPS；Windows 读取打印后台程序。注册后回到“打印机”页批准新上报的队列。"),
        h("button", { type: "button", onclick: () => { result.replaceChildren(); reload(); } }, "完成")));
    } catch (e) { showErr(err, e); }
  });

  const agents = d.agents.length ? h("table", {},
    h("tr", {}, ["客户端", "系统", "最近联系", "最近上报", "队列", ""].map((t) => h("th", {}, t))),
    d.agents.map((a) => {
      let cell = chip("已吊销");
      if (!a.revoked) {
        const b = h("button", { class: "danger" }, "吊销");
        b.addEventListener("click", async () => {
          if (!(await ask({ title: "吊销客户端", body: `吊销客户端 ${a.name || a.hostname}？之后它的上报都会被拒绝，需要重新注册。已有的队列会在超时后显示为无法连接。`, ok: "吊销", danger: true }))) return;
          act(b, () => post(`/agents/${a.id}/revoke`), "已吊销").then(reload);
        });
        cell = b;
      }
      return h("tr", {}, h("td", {}, a.name || a.hostname || a.id, h("div", { class: "small muted mono" }, a.id)),
        h("td", { class: "small" }, [a.hostname, a.os, a.version].filter(Boolean).join(" · ")),
        h("td", { class: "small muted" }, ago(a.last_seen_at)), h("td", { class: "small muted" }, ago(a.last_report_at)),
        h("td", {}, a.queues ? h("a", { href: "#/printers?q=" + encodeURIComponent("客户端队列") }, a.queues) : "0"), h("td", {}, cell));
    })) : h("p", { class: "muted" }, "还没有注册的客户端。");

  const codes = d.enroll_codes.length ? h("table", {},
    h("tr", {}, ["备注", "过期时间", ""].map((t) => h("th", {}, t))),
    d.enroll_codes.map((c) => {
      const b = h("button", {}, "撤销");
      b.addEventListener("click", () => act(b, () => del(`/agents/enroll-codes/${c.id}`), "已撤销").then(reload));
      return h("tr", {}, h("td", {}, c.name || "—"), h("td", { class: "small muted" }, fmtTime(c.expires_at)), h("td", {}, b));
    })) : null;

  append(view, h("h1", {}, "主机客户端"),
    panel(h("p", {}, "连在电脑上的 USB 打印机没有网络地址，服务器读不到。在那台电脑上安装客户端（printerbridge agent），" +
      "它会定时读取本机的打印队列并通过 HTTPS 上报。新上报的队列需要在打印机页面批准后才参与告警。"),
      h("p", { class: "small muted" }, `上报间隔：${d.interval_s} 秒。` +
        (d.server_fingerprint ? `服务器证书指纹：${d.server_fingerprint}（自签名证书时，注册命令需要带上它）` : ""))),
    d.enabled ? panel(h("h2", {}, "添加客户端"), form, err) :
      panel(h("p", { class: "err" }, "客户端接口只在服务器直接提供 HTTPS 时启用。请在 serve.yaml 中配置 tls_cert 和 tls_key 后重启服务。")),
    result,
    codes ? panel(h("h2", {}, "未使用的注册码"), codes) : null,
    panel(h("h2", {}, "已注册的客户端"), h("div", { class: "scroll" }, agents)));
}
