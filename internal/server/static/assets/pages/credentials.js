import { del, get, patch, post, put } from "../api.js";
import { reload } from "../core.js";
import { act, append, ask, chip, field, fmtTime, h, panel, showErr, toast } from "../ui.js";

// ---------- 凭据 ----------
const KIND = { snmp_v2c: "SNMP v1/v2c community", snmp_v3: "SNMPv3 用户", http_basic: "打印机网页账号", ipp_basic: "IPP 队列账号" };
const PROTO = { snmp: "SNMP", ipp: "IPP", ews: "打印机网页" };
const PROTO_KINDS = { snmp: ["snmp_v2c", "snmp_v3"], ipp: ["ipp_basic"], ews: ["http_basic"] };
const SECRET_FIELDS = { snmp_v2c: ["community"], snmp_v3: ["auth_pass", "priv_pass"], http_basic: ["password"], ipp_basic: ["password"] };
const SECRET_LABEL = { community: "Community", auth_pass: "认证密码", priv_pass: "加密密码", password: "密码" };
const USE = { ok: ["成功", "ok"], auth_failed: ["认证失败", "bad"], error: ["出错", "warn"] };

// 策略修改的影响：被取消的进行中请求
function policyNote(r) {
  const pr = r && r.policy;
  if (!pr || !pr.in_flight_cancelled) return "";
  return `；已取消 ${pr.in_flight_cancelled} 个进行中的请求` + (pr.drained ? "" : "（仍有请求未结束）");
}

function credSummary(c) {
  if (c.kind === "snmp_v2c") return "SNMP v" + c.snmp_version + (c.public_read ? " · 公开只读" : "") + " · 明文传输";
  if (c.kind === "snmp_v3") return c.username + " · " + (c.auth_proto || "无认证") + " / " + (c.priv_proto || "不加密");
  return c.username;
}

// 凭据表单：新建或编辑。密钥输入框留空表示不修改；勾选“清除”表示删除已保存的值。
function credForm(c, done) {
  const edit = !!c;
  c = c || { kind: "snmp_v2c", snmp_version: "2c", enabled: true };
  const name = h("input", { "data-field": "name", value: c.name || "", required: true, maxlength: 64 });
  const kind = h("select", { "data-field": "kind", disabled: edit }, Object.entries(KIND).map(([k, t]) => h("option", { value: k, selected: k === c.kind }, t)));
  const ver = h("select", { "data-field": "snmp_version",}, ["2c", "1"].map((v) => h("option", { value: v, selected: v === c.snmp_version }, "v" + v)));
  const pub = h("input", { type: "checkbox", checked: c.public_read });
  const user = h("input", { "data-field": "username", value: c.username || "", autocomplete: "off", maxlength: 64 });
  const auth = h("select", { "data-field": "auth_proto",}, ["", "MD5", "SHA", "SHA224", "SHA256", "SHA384", "SHA512"].map((v) => h("option", { value: v, selected: v === (c.auth_proto || "") }, v || "无")));
  const priv = h("select", { "data-field": "priv_proto",}, ["", "DES", "AES", "AES192", "AES256"].map((v) => h("option", { value: v, selected: v === (c.priv_proto || "") }, v || "不加密")));
  const enabled = h("input", { type: "checkbox", checked: c.enabled });
  const secrets = {};
  const secretBoxes = {};
  for (const f of ["community", "auth_pass", "priv_pass", "password"]) {
    const has = edit && c["has_" + f];
    const inp = h("input", { "data-field": f, type: "password", autocomplete: "new-password", maxlength: 256, placeholder: has ? "已设置，留空表示不修改" : "" });
    const clr = h("input", { type: "checkbox" });
    secrets[f] = { inp, clr };
    secretBoxes[f] = h("div", {}, field(SECRET_LABEL[f], inp, f === "community" ? "以明文在网络上传输" : (f.endsWith("_pass") ? "至少 8 个字符" : null)),
      has ? h("label", { class: "c small" }, clr, "清除已保存的值") : null);
  }
  const verBox = field("版本", ver), pubBox = h("label", { class: "c" }, pub, "这是公开的只读 community（如 public），不需要确认设备身份");
  const userBox = field("用户名", user), authBox = field("认证算法", auth), privBox = field("加密算法", priv);
  const sync = () => {
    const k = kind.value;
    verBox.hidden = pubBox.hidden = k !== "snmp_v2c";
    userBox.hidden = k === "snmp_v2c";
    authBox.hidden = privBox.hidden = k !== "snmp_v3";
    for (const f of Object.keys(secretBoxes)) secretBoxes[f].hidden = !SECRET_FIELDS[k].includes(f);
    if (k === "snmp_v3") {
      secretBoxes.auth_pass.hidden = !auth.value;
      secretBoxes.priv_pass.hidden = !priv.value;
    }
  };
  kind.addEventListener("change", sync);
  auth.addEventListener("change", sync);
  priv.addEventListener("change", sync);
  sync();
  const err = h("div", { class: "err" });
  const btn = h("button", { class: "primary", type: "submit" }, edit ? "保存" : "添加凭据");
  const cancel = h("button", { type: "button" }, "取消");
  cancel.addEventListener("click", () => done(false));
  const form = h("form", {}, h("div", { class: "form" }, field("名称", name), field("类型", kind), verBox, userBox, authBox, privBox,
    ...Object.values(secretBoxes)), pubBox, h("label", { class: "c" }, enabled, "启用"), h("div", { class: "row" }, btn, cancel), err);
  form.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    showErr(err);
    const k = kind.value;
    const ops = {};
    for (const f of SECRET_FIELDS[k]) {
      const { inp, clr } = secrets[f];
      if (secretBoxes[f].hidden) { if (edit && c["has_" + f]) ops[f] = { op: "clear" }; continue; }
      if (inp.value) ops[f] = { op: "replace", value: inp.value };
      else if (clr.checked) ops[f] = { op: "clear" };
    }
    const body = { name: name.value, kind: k, snmp_version: ver.value, public_read: pub.checked, username: user.value,
      auth_proto: auth.value, priv_proto: priv.value, enabled: enabled.checked, secrets: ops };
    try {
      let r;
      if (edit) r = await act(btn, () => patch("/credentials/" + c.id, { ...body, revision: c.revision }));
      else r = await act(btn, () => post("/credentials", body));
      for (const { inp } of Object.values(secrets)) inp.value = "";
      toast((edit ? "已保存" : "已添加") + policyNote(r));
      done(true);
    } catch (e) { showErr(err, e); }
  });
  return form;
}

// IPP 凭据只用于共享队列；SNMP 和网页账号只用于网络打印机。
function printersFor(printers, protocol) {
  return printers.filter((p) => (p.endpoint_kind === "ipp_queue") === (protocol === "ipp"));
}

function bindingForm(b, creds, printers, done) {
  const edit = !!b;
  b = b || { protocol: "snmp", selector: "cidr", enabled: true };
  const proto = h("select", { "data-field": "protocol",}, Object.entries(PROTO).map(([k, t]) => h("option", { value: k, selected: k === b.protocol }, t)));
  const sel = h("select", { "data-field": "selector",}, [["printer", "指定打印机"], ["cidr", "网段"], ["default", "默认（其他所有设备）"]].map(([k, t]) => h("option", { value: k, selected: k === b.selector }, t)));
  const printer = h("select", { "data-field": "printer_id",});
  const cidr = h("input", { "data-field": "cidr", value: b.cidr || "", placeholder: "192.168.1.0/24" });
  const vendor = h("input", { "data-field": "vendor", value: b.vendor || "", placeholder: "留空表示所有品牌", maxlength: 64 });
  const cred = h("select", { "data-field": "credential_id",});
  const deny = h("input", { type: "checkbox", checked: b.deny });
  const enabled = h("input", { type: "checkbox", checked: b.enabled });
  const printerBox = field("打印机", printer), cidrBox = field("网段", cidr), credBox = field("凭据", cred);
  const sync = () => {
    printerBox.hidden = sel.value !== "printer";
    cidrBox.hidden = sel.value !== "cidr";
    credBox.hidden = deny.checked;
    const cur = printer.value || b.printer_id;
    printer.replaceChildren(...printersFor(printers, proto.value).map((p) => h("option", { value: p.id, selected: p.id === cur }, `${p.name}（${p.address}）`)));
    const ok = creds.filter((c) => PROTO_KINDS[proto.value].includes(c.kind));
    cred.replaceChildren(...ok.map((c) => h("option", { value: c.id, selected: c.id === b.credential_id }, c.name + (c.enabled ? "" : "（已停用）"))));
  };
  [proto, sel, deny].forEach((e) => e.addEventListener("change", sync));
  sync();
  const err = h("div", { class: "err" });
  const btn = h("button", { class: "primary", type: "submit" }, edit ? "保存" : "添加绑定");
  const cancel = h("button", { type: "button" }, "取消");
  cancel.addEventListener("click", () => done(false));
  const form = h("form", {}, h("div", { class: "form" }, field("协议", proto), field("范围", sel), printerBox, cidrBox,
    field("品牌过滤", vendor, "只缩小范围：读不到品牌的设备不会匹配"), credBox),
    h("label", { class: "c" }, deny, "不使用任何凭据（阻止继承更宽的绑定）"), h("label", { class: "c" }, enabled, "启用"),
    h("div", { class: "row" }, btn, cancel), err);
  form.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    showErr(err);
    const body = { protocol: proto.value, selector: sel.value, printer_id: printer.value, cidr: cidr.value, vendor: vendor.value,
      credential_id: deny.checked ? "" : cred.value, deny: deny.checked, enabled: enabled.checked };
    try {
      const r = edit ? await act(btn, () => patch("/bindings/" + b.id, { ...body, revision: b.revision }))
        : await act(btn, () => post("/bindings", body));
      toast((edit ? "已保存" : "已添加") + policyNote(r));
      done(true);
    } catch (e) { showErr(err, e); }
  });
  return form;
}

export async function pageCredentials(view) {
  const [creds, bd, lockouts, audit, pending, printers] = await Promise.all([
    get("/credentials"), get("/bindings"), get("/lockouts"), get("/audit?limit=100"), get("/trust/pending"), get("/printers")]);
  const credList = creds || [], binds = bd.bindings || [];
  const all = printers || [];
  const formBox = h("div");
  const showForm = (f) => { formBox.replaceChildren(panel(f)); formBox.scrollIntoView({ behavior: "smooth" }); };
  const closeForm = (changed) => { formBox.replaceChildren(); if (changed) reload(); };

  // 待批准
  const pend = (pending || []).length ? panel(h("h2", {}, "待批准"),
    h("p", { class: "small muted" }, "批准前请到打印机面板或管理网页核对。未批准前不会向这些设备发送凭据。"),
    h("table", {}, h("tr", {}, ["打印机", "类型", "值", ""].map((t) => h("th", {}, t))),
      pending.map((x) => h("tr", {}, h("td", {}, h("a", { href: "#/printers/" + x.printer_id }, x.printer_name)),
        h("td", {}, x.kind === "tls" ? "HTTPS 证书" : x.kind === "identity" ? "需要确认设备身份" : (x.current ? "SNMPv3 引擎 ID 已变化" : "SNMPv3 引擎 ID")),
        h("td", { class: "small mono" }, x.value || "无法匿名读取序列号"), h("td", {}, h("a", { class: "btn", href: "#/printers/" + x.printer_id }, "去核对")))))) : null;

  // 凭据
  const credTable = credList.length ? h("table", {}, h("tr", {}, ["名称", "类型", "详情", "状态", ""].map((t) => h("th", {}, t))),
    credList.map((c) => {
      const ed = h("button", {}, "编辑");
      ed.addEventListener("click", () => showForm(credForm(c, closeForm)));
      const test = h("button", {}, "测试");
      test.addEventListener("click", () => showForm(credTest(c, all)));
      const rm = h("button", { class: "danger" }, "删除");
      rm.addEventListener("click", async () => {
        const u = await act(rm, () => get(`/credentials/${c.id}/usage`));
        const lines = [`删除凭据“${c.name}”？`];
        if (u.bindings && u.bindings.length) lines.push(`同时删除 ${u.bindings.length} 条引用它的绑定。`);
        if (u.printers && u.printers.length) lines.push(`当前有 ${u.printers.length} 台打印机使用它：` + u.printers.slice(0, 5).map((p) => p.name).join("、") + (u.printers.length > 5 ? " 等" : ""));
        if (!(await ask({ title: "删除凭据", body: lines.join("\n"), ok: "删除", danger: true }))) return;
        const r = await act(rm, () => del(`/credentials/${c.id}?revision=${u.credential_revision}&bindings_rev=${u.bindings_rev}`));
        toast("已删除" + policyNote(r));
        reload();
      });
      return h("tr", {}, h("td", {}, c.name), h("td", {}, KIND[c.kind] || c.kind), h("td", { class: "small" }, credSummary(c)),
        h("td", {}, c.enabled ? chip("启用", "ok") : chip("已停用")), h("td", { class: "row" }, ed, test, rm));
    })) : h("p", { class: "muted" }, "还没有凭据。");
  const addCred = h("button", { class: "primary" }, "添加凭据");
  addCred.addEventListener("click", () => showForm(credForm(null, closeForm)));

  // 绑定
  const scope = (b) => b.selector === "printer" ? (b.printer_name || b.printer_id) : b.selector === "cidr" ? b.cidr : "默认";
  const bindTable = binds.length ? h("table", {}, h("tr", {}, ["协议", "范围", "品牌", "凭据", ""].map((t) => h("th", {}, t))),
    binds.map((b) => {
      const ed = h("button", {}, "编辑");
      ed.addEventListener("click", () => showForm(bindingForm(b, credList, all, closeForm)));
      const rm = h("button", { class: "danger" }, "删除");
      rm.addEventListener("click", async () => {
        if (!(await ask({ title: "删除绑定", body: `删除这条绑定（${PROTO[b.protocol]} · ${scope(b)}）？匹配它的设备会改用更宽的绑定。`, ok: "删除", danger: true }))) return;
        const r = await act(rm, () => del(`/bindings/${b.id}?revision=${b.revision}`));
        toast("已删除" + policyNote(r));
        reload();
      });
      return h("tr", {}, h("td", {}, PROTO[b.protocol] || b.protocol), h("td", {}, scope(b)), h("td", {}, b.vendor || "—"),
        h("td", {}, b.deny ? chip("不使用凭据", "warn") : (b.credential_name || "—"), b.enabled ? null : chip("已停用")),
        h("td", { class: "row" }, ed, rm));
    })) : h("p", { class: "muted" }, "还没有绑定。没有绑定的设备只做匿名读取。");
  const addBind = h("button", { class: "primary" }, "添加绑定");
  addBind.addEventListener("click", () => showForm(bindingForm(null, credList, all, closeForm)));

  // 失败锁定
  const lockTable = (lockouts || []).length ? h("table", {}, h("tr", {}, ["设备", "账号", "连续失败", "冷却至", ""].map((t) => h("th", {}, t))),
    lockouts.map((lo) => {
      const b = h("button", {}, "解除");
      b.addEventListener("click", () => act(b, () => post("/lockouts/reset", { device_id: lo.device_id, account_key: lo.account_key }), "已解除").then(reload));
      return h("tr", {}, h("td", {}, lo.printer_name || lo.device_id), h("td", { class: "small mono" }, lo.account_key),
        h("td", {}, lo.failures), h("td", {}, lo.cooling ? chip(fmtTime(lo.cooldown_until), "bad") : "—"), h("td", {}, b));
    })) : h("p", { class: "muted" }, "没有失败记录。");

  // 审计
  const auditTable = (audit || []).length ? h("table", {}, h("tr", {}, ["时间", "操作人", "操作", "详情"].map((t) => h("th", {}, t))),
    audit.map((e) => h("tr", {}, h("td", { class: "small muted" }, fmtTime(e.at)), h("td", {}, e.actor), h("td", { class: "small mono" }, e.action),
      h("td", { class: "small" }, e.detail || e.target || "")))) : h("p", { class: "muted" }, "暂无记录。");

  append(view, h("h1", {}, "凭据"),
    pend,
    panel(h("div", { class: "row spread" }, h("h2", {}, "凭据"), addCred),
      h("p", { class: "small muted" }, "密钥加密保存，界面和接口都不会再显示。请同时备份数据目录和主密钥文件。"), credTable),
    panel(h("div", { class: "row spread" }, h("h2", {}, "绑定"), addBind),
      h("p", { class: "small muted" }, "每台设备按 指定打印机 → 最长匹配网段 → 默认 的顺序选择一条绑定；更具体的绑定设为“不使用凭据”或凭据停用时，不会回退到更宽的绑定。扫描新设备时只使用公开只读 community，其他凭据在设备加入清单并确认身份后才会使用。"), bindTable),
    formBox,
    panel(h("h2", {}, "失败锁定"), h("p", { class: "small muted" }, "同一设备上的同一账号连续认证失败 2 次后暂停使用 15 分钟，之后每次失败加倍，最长 6 小时。"), lockTable),
    panel(h("h2", {}, "操作记录"), auditTable));
}

function credTest(c, printers) {
  const out = h("div");
  if (c.kind === "http_basic") return h("p", { class: "muted" }, "打印机网页账号暂时不能测试。");
  const sel = h("select", {}, printersFor(printers, c.kind === "ipp_basic" ? "ipp" : "snmp").map((p) => h("option", { value: p.id }, `${p.name}（${p.address}）`)));
  const btn = h("button", { class: "primary", type: "submit" }, "测试");
  const cancel = h("button", { type: "button" }, "关闭");
  const form = h("form", {}, h("h2", {}, `测试凭据“${c.name}”`),
    h("p", { class: "small muted" }, "用这个凭据读取一次所选打印机，同样经过身份确认和失败锁定。"),
    h("div", { class: "form" }, field("打印机", sel)), h("div", { class: "row" }, btn, cancel), out);
  cancel.addEventListener("click", () => form.parentElement && form.parentElement.remove());
  form.addEventListener("submit", async (ev) => {
    ev.preventDefault();
    out.replaceChildren();
    try {
      const r = await act(btn, () => post(`/credentials/${c.id}/test`, { printer_id: sel.value }));
      const kind = { ok: "ok", auth_failed: "bad", error: "warn", blocked: "warn" }[r.outcome] || "";
      out.replaceChildren(h("p", {}, chip({ ok: "成功", auth_failed: "认证失败", error: "出错", blocked: "未发送" }[r.outcome] || r.outcome, kind), " ", r.message));
    } catch (e) { /* 已提示 */ }
  });
  return form;
}

// 打印机详情页上的“凭据与身份”面板
export function authPanel(id, au) {
  const ai = au.identity || {};
  const s = au.snmp || {};
  const kids = [h("h2", {}, "凭据与身份")];
  if (s.applicable) {
    const using = s.credential ? `${s.credential.name}（${KIND[s.credential.kind] || s.credential.kind}）` : (s.reason || "无");
    kids.push(h("dl", { class: "kv" }, h("dt", {}, "SNMP 凭据"), h("dd", {}, using,
      s.binding ? h("span", { class: "small muted" }, " · 来自" + (s.binding.selector === "printer" ? "指定打印机" : s.binding.selector === "cidr" ? "网段 " + s.binding.cidr : "默认") + "绑定") : null)));
  }
  const q = au.ipp || {};
  if (q.applicable) {
    const using = q.credential ? `${q.credential.name}（${KIND[q.credential.kind] || q.credential.kind}）` : (q.reason || "无");
    kids.push(h("dl", { class: "kv" }, h("dt", {}, "IPP 队列账号"), h("dd", {}, using,
      q.binding ? h("span", { class: "small muted" }, " · 来自" + (q.binding.selector === "printer" ? "指定打印机" : "默认") + "绑定") : null),
      h("dt", {}, "发送方式"), h("dd", {}, q.transport_ready
        ? (q.crypto_identity ? chip("HTTPS，证书已校验", "ok") : chip("明文 HTTP（管理员已允许）", "warn"))
        : h("span", {}, chip("不会发送", "warn"), " ", q.transport_reason || ""))));
    kids.push(h("p", { class: "small muted" }, "只有匿名读取被队列要求登录时才会使用账号；HTTPS 队列只发给已批准或已校验的证书。",
      q.host_name ? "队列地址是主机名：网段绑定按每次采集解析出的地址匹配，上面显示的是不计网段绑定时的结果。" : ""));
    if (q.scheme === "http") kids.push(insecureAuthRow(id, au.printer_insecure, au.printer_revision));
  }
  // 身份
  const idRows = [];
  if (au.identity_review) idRows.push(h("p", {}, chip("身份待确认", "warn"), " 确认设备身份前不会发送凭据（见上方提示）。"));
  idRows.push(h("p", { class: "small muted" }, "序列号：" + (au.confirmed_serial || "未知") +
    "。只读匿名信息核对序列号（并非加密验证），无法匿名读取时需要管理员确认。"));
  const ackBtn = h("button", {}, ai.ack_unverified ? "撤销确认" : "我已核对，接受这台设备");
  ackBtn.addEventListener("click", async () => {
    if (!ai.ack_unverified && !(await ask({ title: "接受这台设备", body: "确认这个地址上就是你要发送凭据的那台打印机？确认后，即使无法匿名核对序列号也会向它发送 community 或账号密码。", ok: "接受" }))) return;
    act(ackBtn, () => post(`/printers/${id}/auth/ack`, { ack: !ai.ack_unverified, revision: ai.revision || 0 })).then((r) => { toast("已保存" + policyNote(r)); reload(); });
  });
  idRows.push(h("div", { class: "row" }, ai.ack_unverified ? chip("已确认（" + (ai.ack_by || "?") + "，" + fmtTime(ai.ack_at) + "）", "ok") : chip("未确认"), ackBtn));
  if (ai.engine_pin) idRows.push(h("p", { class: "small" }, "SNMPv3 引擎 ID：", h("span", { class: "mono" }, ai.engine_pin)));
  if (ai.pending_engine) {
    const b = h("button", { class: "primary" }, "批准");
    b.addEventListener("click", async () => {
      if (!(await ask({ title: "批准引擎 ID", body: `批准 SNMPv3 引擎 ID？\n${ai.pending_engine}\n请先在打印机面板或管理网页核对。`, ok: "批准" }))) return;
      act(b, () => post(`/printers/${id}/auth/engine/approve`, { engine_id: ai.pending_engine, revision: ai.revision })).then((r) => { toast("已批准" + policyNote(r)); reload(); });
    });
    idRows.push(h("div", {}, chip(ai.engine_pin ? "引擎 ID 已变化" : "引擎 ID 待批准", "warn"), " ", h("span", { class: "mono small" }, ai.pending_engine), " ", b));
  }
  kids.push(...idRows);
  if ((au.lockouts || []).length) {
    kids.push(h("h3", {}, "失败锁定"), h("table", {}, au.lockouts.map((lo) => {
      const b = h("button", {}, "解除");
      b.addEventListener("click", () => act(b, () => post("/lockouts/reset", { device_id: lo.device_id, account_key: lo.account_key }), "已解除").then(reload));
      return h("tr", {}, h("td", { class: "small mono" }, lo.account_key), h("td", {}, "连续失败 " + lo.failures + " 次"),
        h("td", { class: "small muted" }, lo.cooldown_until ? "冷却至 " + fmtTime(lo.cooldown_until) : ""), h("td", {}, b));
    })));
  }
  if ((au.uses || []).length) {
    kids.push(h("h3", {}, "最近使用"), h("table", {}, au.uses.slice(0, 10).map((u) => {
      const [t, k] = USE[u.outcome] || [u.outcome, ""];
      return h("tr", {}, h("td", { class: "small muted" }, fmtTime(u.at)), h("td", {}, PROTO[u.protocol] || u.protocol),
        h("td", {}, u.credential_name || u.credential_id), h("td", {}, chip(t, k)));
    })));
  }
  return panel(...kids);
}

// 明文 HTTP 队列：允许 / 撤销以明文发送账号（会话中的账号可被同一网络上的人截获）
function insecureAuthRow(id, ins, rev) {
  const b = h("button", { class: ins ? "" : "danger" }, ins ? "撤销明文发送" : "允许以明文发送账号");
  b.addEventListener("click", async () => {
    if (!ins && !(await ask({ title: "允许以明文发送账号", body: "这个队列使用明文 HTTP（ipp://）。允许后，账号密码会以明文在网络上传输，同一网络中的人可能截获。\n建议改用 ipps:// 地址。仍要允许吗？", ok: "仍要允许", danger: true }))) return;
    act(b, () => put(`/printers/${id}/insecure-auth`, { allow: !ins, revision: rev })).then((r) => { toast("已保存" + policyNote(r)); reload(); });
  });
  return h("div", { class: "row" }, ins ? chip(`已允许明文发送（${ins.by}，${fmtTime(ins.at)}）`, "warn") : chip("未允许明文发送"), b);
}
