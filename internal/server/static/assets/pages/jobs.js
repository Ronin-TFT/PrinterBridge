import { get, post } from "../api.js";
import { every } from "../core.js";
import { act, append, fmtTime, h, jobChip, jobText, olderLoader, panel, progress } from "../ui.js";

// ---------- 任务 ----------
const JOBS_PAGE = 50;
export async function pageJobs(view) {
  const box = h("div");
  const jobHead = () => h("tr", {}, ["任务", "状态", "进度", "创建", "说明", ""].map((t) => h("th", {}, t)));
  let latest = [], boundary = null; // boundary：加载更早记录时第一页最后一条的 ID
  const olderTable = h("table", { hidden: true }, jobHead());
  const olderBtn = olderLoader("/jobs", JOBS_PAGE, () => {
    const last = latest.length ? latest[latest.length - 1] : null;
    boundary = last ? last.id : null;
    return last;
  }, (j) => jobRow(j), olderTable);
  const olderBox = h("div", {}, h("div", { class: "scroll" }, olderTable), olderBtn);
  append(view, h("h1", {}, "任务"), panel(box, olderBox));
  function jobRow(j) {
    let cancel = null;
    if (j.state === "queued" || j.state === "running") {
      cancel = h("button", {}, "取消");
      cancel.addEventListener("click", () => act(cancel, () => post(`/jobs/${j.id}/cancel`), "正在取消").then(load));
    }
    return h("tr", {},
      h("td", {}, jobText(j), j.phase && j.state === "running" ? h("div", { class: "small muted" }, j.phase) : null),
      h("td", {}, jobChip(j.state)),
      h("td", {}, j.total ? progress(j) : "—"),
      h("td", { class: "small muted" }, fmtTime(j.created_at)),
      h("td", { class: "small" }, j.message || ""),
      h("td", {}, cancel));
  }
  async function load() {
    const jobs = await get("/jobs?limit=" + JOBS_PAGE);
    latest = jobs;
    // 有新任务时第一页整体后移，已加载的更早记录会和第一页之间出现缺口：清空，需要时重新加载
    // （boundary 在点击时记下，包括第一次加载还没返回时）
    if (boundary !== null && (!jobs.length || jobs[jobs.length - 1].id !== boundary)) {
      olderBtn.reset();
      boundary = null;
    }
    // 不足一页说明没有更早的记录；已经开始加载更早的记录时保留按钮
    olderBox.hidden = jobs.length < JOBS_PAGE && boundary === null;
    if (!jobs.length) return box.replaceChildren(h("p", { class: "muted" }, "还没有任务。"));
    box.replaceChildren(h("div", { class: "scroll" }, h("table", {}, jobHead(), jobs.map(jobRow))));
  }
  await load();
  every(2000, load);
}
