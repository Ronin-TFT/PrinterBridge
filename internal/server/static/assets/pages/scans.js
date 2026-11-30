import { del, get, post, put } from "../api.js";
import { reload } from "../core.js";
import { act, ago, append, ask, chip, durLabel, durSelect, field, h, normDur, panel, quiet, showErr } from "../ui.js";

// ---------- 扫描 ----------
const SCAN_EVERY = ["0", "1h", "6h", "12h", "24h", "168h"];

export async function pageScans(view) {
  const [targets, ifaces] = await Promise.all([get("/scan-targets"), get("/network/interfaces").catch(() => [])]);
  const list = h("div");

  function targetForm(t, onDone) {
    const name = h("input", { "data-field": "name", value: t ? t.name : "", required: true, placeholder: "如 办公室网段" });
    const cidrs = h("input", { "data-field": "cidrs", value: t ? t.cidrs.join(", ") : (ifaces[0] ? ifaces[0].prefix : ""), required: true, placeholder: "192.168.1.0/24, 10.0.0.10-10.0.0.50" });
    const evry = durSelect(t ? t.every : "24h", SCAN_EVERY);
    evry.dataset.field = "every";
    const enabled = h("input", { type: "checkbox", checked: t ? t.enabled : true });
    const hint = h("span", { class: "small muted" });
    const err = h("div", { class: "err" });
    const btn = h("button", { class: "primary", type: "submit" }, t ? "保存" : "添加");
    const split = () => cidrs.value.split(/[\s,，;；]+/).filter(Boolean);
    let pv = 0;
    cidrs.addEventListener("input", () => {
      const seq = ++pv;
      clearTimeout(cidrs.t);
      cidrs.t = setTimeout(() => quiet(post("/scan-targets/preview", { cidrs: split() })
        .then((r) => { if (seq === pv) hint.textContent = `共 ${r.hosts} 个地址`; })
        .catch((e) => { if (seq === pv) hint.textContent = e.message; })), 400);
    });
    const form = h("form", { class: "form" }, field("名称", name), h("label", { class: "f" }, "网段 / 地址范围", cidrs, hint),
      field("自动扫描", evry), h("label", { class: "c" }, enabled, "启用"), btn);
    form.addEventListener("submit", async (ev) => {
      ev.preventDefault();
      showErr(err);
      const body = { name: name.value, cidrs: split(), every: evry.value === "0" ? "" : evry.value, enabled: enabled.checked, revision: t ? t.revision : 0 };
      try {
        await act(btn, () => t ? put("/scan-targets/" + t.id, body) : post("/scan-targets", body), "已保存");
        onDone();
      } catch (e) { showErr(err, e); }
    });
    if (!t) cidrs.dispatchEvent(new Event("input"));
    return h("div", {}, form, err);
  }

  function drawList() {
    if (!targets.length) return list.replaceChildren(h("p", { class: "muted" }, "还没有扫描网段。"));
    list.replaceChildren(h("div", { class: "scroll" }, h("table", {},
      h("tr", {}, ["名称", "网段", "自动扫描", "下次", ""].map((t) => h("th", {}, t))),
      targets.map((t) => {
        const run = h("button", { class: "primary" }, "立即扫描");
        run.addEventListener("click", () => act(run, () => post("/scans", { target_id: t.id }), "已开始扫描").then(() => { location.hash = "#/jobs"; }));
        const edit = h("button", {}, "编辑");
        const rm = h("button", { class: "danger" }, "删除");
        const row = h("tr", {},
          h("td", {}, t.name, t.enabled ? null : h("div", {}, chip("已停用"))),
          h("td", {}, t.cidrs.join(", ")),
          h("td", {}, durLabel(t.every)),
          h("td", { class: "small muted" }, t.enabled && normDur(t.every) !== "0" ? ago(t.next_due_at) : "—"),
          h("td", {}, h("div", { class: "row" }, run, edit, rm)));
        edit.addEventListener("click", () => {
          const tr = h("tr", {}, h("td", { colspan: 5 }, targetForm(t, reload)));
          row.after(tr);
          edit.disabled = true;
        });
        rm.addEventListener("click", async () => {
          if (!(await ask({ title: "删除扫描网段", body: `删除扫描网段“${t.name}”？已发现的打印机不受影响。`, ok: "删除", danger: true }))) return;
          act(rm, () => del("/scan-targets/" + t.id), "已删除").then(reload);
        });
        return row;
      }))));
  }
  drawList();

  const ifaceInfo = ifaces.length
    ? h("p", { class: "small muted" }, "本机网段：", ifaces.map((i) => `${i.interface} ${i.prefix}` + (i.narrowed ? `（实际网段 ${i.full} 较大，默认只扫描本机所在的 ${i.prefix}）` : "")).join("；"))
    : null;
  append(view, h("h1", {}, "扫描"),
    panel(h("h2", {}, "扫描网段"), list),
    panel(h("h2", {}, "添加网段"), ifaceInfo, targetForm(null, reload)),
    h("p", { class: "small muted" }, "扫描会探测网段内的打印机（SNMP、IPP、mDNS），发现的打印机自动加入清单。单次最多 65536 个地址。"));
}
