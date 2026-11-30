// API 客户端：JSON 请求、CSRF 令牌、统一错误处理。
let csrf = "";

export function setCSRF(v) { csrf = v || ""; }

// 当前页面的读取请求在切换页面时取消；修改类请求不取消
let pageSignal = null;
export function setPageSignal(s) { pageSignal = s; }

// 通知界面：服务器是否连得上（用于页头的“更新于 / 连接中断”）
function netState(ok) { window.dispatchEvent(new CustomEvent("pb:net", { detail: { ok } })); }

export class APIError extends Error {
  constructor(status, code, message, field) {
    super(message || "请求失败");
    this.status = status; this.code = code; this.field = field;
  }
}

export async function api(method, path, body) {
  const opts = { method, headers: {}, credentials: "same-origin" };
  if (method !== "GET") opts.headers["X-CSRF-Token"] = csrf;
  else if (pageSignal) opts.signal = pageSignal;
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  let res;
  try {
    res = await fetch("/api/v1" + path, opts);
  } catch (e) {
    if (e && e.name === "AbortError") throw new APIError(0, "aborted", "已取消");
    netState(false);
    throw new APIError(0, "network", "无法连接到 PrinterBridge 服务");
  }
  netState(true);
  if (res.status === 204) return null;
  let text;
  try {
    text = await res.text();
  } catch (e) {
    // 读取响应体时被取消（切换页面）或连接断开
    if (e && e.name === "AbortError") throw new APIError(0, "aborted", "已取消");
    netState(false);
    throw new APIError(0, "network", "无法连接到 PrinterBridge 服务");
  }
  let j = null;
  try { j = text ? JSON.parse(text) : null; } catch (e) { /* 非 JSON */ }
  if (!res.ok) {
    const e = (j && j.error) || {};
    const err = new APIError(res.status, e.code, e.message || ("HTTP " + res.status), e.field);
    if (res.status === 401 && path !== "/auth/login" && path !== "/auth/me") {
      window.dispatchEvent(new CustomEvent("pb:unauthorized"));
    }
    throw err;
  }
  return j ? j.data : null;
}

export const get = (p) => api("GET", p);
export const post = (p, b) => api("POST", p, b === undefined ? {} : b);
export const put = (p, b) => api("PUT", p, b);
export const patch = (p, b) => api("PATCH", p, b);
export const del = (p) => api("DELETE", p);
