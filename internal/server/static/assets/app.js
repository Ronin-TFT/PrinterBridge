// PrinterBridge 网页界面入口：按 #/路径 切换页面；所有文本都用 textContent 写入，不拼接 HTML。
// 模块划分：ui.js 界面工具，core.js 登录与路由，notify.js 通知覆盖检查，pages/ 各页面。
import { start } from "./core.js";
import { pageDashboard } from "./pages/dashboard.js";
import { pagePrinters, pagePrinter } from "./pages/printers.js";
import { pageScans } from "./pages/scans.js";
import { pageAlerts } from "./pages/alerts.js";
import { pageChannels } from "./pages/channels.js";
import { pageJobs } from "./pages/jobs.js";
import { pageSettings } from "./pages/settings.js";
import { pageCredentials } from "./pages/credentials.js";
import { pageAgents } from "./pages/agents.js";

start([
  [/^\/$/, pageDashboard],
  [/^\/printers$/, pagePrinters],
  [/^\/printers\/([\w-]+)$/, pagePrinter],
  [/^\/scans$/, pageScans],
  [/^\/alerts$/, pageAlerts],
  [/^\/channels$/, pageChannels],
  [/^\/jobs$/, pageJobs],
  [/^\/settings$/, pageSettings],
  [/^\/credentials$/, pageCredentials],
  [/^\/agents$/, pageAgents],
]);
