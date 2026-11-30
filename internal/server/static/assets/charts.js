// 耗材余量历史折线图（SVG，无第三方库）。
const NS = "http://www.w3.org/2000/svg";

const COLORS = {
  black: "#64748b", cyan: "#0891b2", magenta: "#c026d3", yellow: "#ca8a04",
  red: "#dc2626", green: "#16a34a", blue: "#2563eb", gray: "#9ca3af", grey: "#9ca3af",
};
const FALLBACK = ["#2563eb", "#ea580c", "#16a34a", "#9333ea", "#0d9488", "#be123c", "#4b5563"];

export function colorFor(color, i) {
  const c = (color || "").toLowerCase();
  for (const k of Object.keys(COLORS)) if (c.includes(k)) return COLORS[k];
  return FALLBACK[i % FALLBACK.length];
}

function el(tag, attrs, text) {
  const e = document.createElementNS(NS, tag);
  for (const [k, v] of Object.entries(attrs || {})) e.setAttribute(k, String(v));
  if (text !== undefined) e.textContent = text;
  return e;
}

// lineChart(series, {from, to}) → 包含 SVG 和图例的 div。
// series: [{name, color, points: [{t, percent, generation}]}]
export function lineChart(series, range) {
  const W = 760, H = 260, L = 36, R = 12, T = 10, B = 28;
  const box = document.createElement("div");
  box.className = "chart";
  const svg = el("svg", { viewBox: `0 0 ${W} ${H}`, role: "img", "aria-label": "耗材余量变化" });
  const t0 = range.from.getTime(), t1 = range.to.getTime();
  const x = (t) => L + ((t - t0) / Math.max(1, t1 - t0)) * (W - L - R);
  const y = (p) => T + (1 - p / 100) * (H - T - B);

  for (const v of [0, 25, 50, 75, 100]) {
    svg.append(el("line", { x1: L, x2: W - R, y1: y(v), y2: y(v), class: "axis" }));
    svg.append(el("text", { x: L - 6, y: y(v) + 4, "text-anchor": "end" }, v + "%"));
  }
  const days = (t1 - t0) / 86400000;
  const ticks = 6;
  for (let i = 0; i <= ticks; i++) {
    const t = t0 + ((t1 - t0) * i) / ticks;
    const d = new Date(t);
    const pad = (n) => String(n).padStart(2, "0");
    const label = days <= 2 ? `${pad(d.getHours())}:${pad(d.getMinutes())}` : `${d.getMonth() + 1}/${d.getDate()}`;
    svg.append(el("text", { x: x(t), y: H - 8, "text-anchor": i === 0 ? "start" : i === ticks ? "end" : "middle" }, label));
  }

  const legend = document.createElement("div");
  legend.className = "legend";
  let any = false;
  series.forEach((s, i) => {
    const color = colorFor(s.color || s.name, i);
    const pts = s.points.filter((p) => p.percent >= 0);
    if (pts.length) any = true;
    // 更换耗材（generation 变化）时断开折线，避免画出一条从低到高的斜线
    let d = "", prevGen = null;
    for (const p of pts) {
      const px = x(new Date(p.t).getTime()).toFixed(1), py = y(p.percent).toFixed(1);
      d += (prevGen === null || p.generation !== prevGen ? "M" : "L") + px + " " + py + " ";
      prevGen = p.generation;
    }
    if (d) svg.append(el("path", { d, fill: "none", stroke: color, "stroke-width": 2, "stroke-linejoin": "round" }));
    // 最新一点总是画出来（采样很密或只有一个点时，折线长度接近 0 会看不见）
    if (pts.length) {
      const p = pts[pts.length - 1];
      svg.append(el("circle", { cx: x(new Date(p.t).getTime()), cy: y(p.percent), r: 3, fill: color }));
    }
    const item = document.createElement("span");
    const sw = document.createElement("i");
    sw.style.background = color;
    item.append(sw, document.createTextNode(s.name));
    legend.append(item);
  });
  if (!any) {
    svg.append(el("text", { x: W / 2, y: H / 2, "text-anchor": "middle" }, "这段时间还没有采集到余量数据"));
  }
  box.append(svg, legend);
  return box;
}
