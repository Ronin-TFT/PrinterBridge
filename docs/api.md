# API 与 Webhook

[← 返回 README](../README.md)

## 访问令牌

在“设置”中创建令牌，请求时带上：

```
Authorization: Bearer <令牌>
```

| 类型 | 权限 |
|---|---|
| 只读 | 读取 `/api/v1/printers` 等接口 |
| operate | 只读权限，加上触发扫描和轮询、取消任务、确认 / 取消确认告警、暂停 / 取消暂停提醒 |

令牌可以设置有效期（30 天到 2 年，或不过期）。“更换”生成同名、同权限的新令牌，旧令牌再保留一段过渡期，默认 24 小时（0–168 小时可设）。

## 只有管理员登录后才能用的接口

下面的接口需要管理员登录会话，**两种 API 令牌都不能调用**（返回 403）：

| 接口 | 作用 |
|---|---|
| `POST /api/v1/printers/bulk` | 批量操作 |
| `GET /api/v1/notify/check` | 通知设置检查 |
| `/api/v1/tokens`、`POST /api/v1/tokens/{id}/rotate`（`overlap_hours`） | 管理和更换令牌 |

用登录后的会话 Cookie 访问，POST 等修改请求还要带上 `X-CSRF-Token` 请求头，且必须同源。不要同时带 Cookie 和令牌，否则返回 400。

## 读懂余量数值

| `level` | 含义 | `percent` |
|---|---|---|
| `-3` | 有余量，但打印机给不出数值 | `-1` |
| `-2` | 未知 | `-1` |
| `-1` | 其他 / 未定义，按未知处理 | `-1` |

`percent` 为 `-1` 表示没有百分比，不是 0%。

健康检查和 Prometheus 指标见[教程 7.7](tutorial.md#77-运行状态和监控)。

## 批量操作

需要管理员会话（见上）。先预览（`dry_run`）：

```
POST /api/v1/printers/bulk
```

```json
{"ids": ["…"], "action": "set_group", "group": "教学楼", "dry_run": true}
```

`action` 可选 `set_group`、`enable`、`disable`、`approve`。预览返回每台的 `result`、`revision` 和（设置分组时）`effect`。

再带上预览结果提交：

```json
{"ids": ["…"], "action": "set_group", "group": "教学楼",
 "revisions": {"<id>": 3}, "effects": {"<id>": "<effect>"}}
```

期间打印机被修改、或要关闭的告警变了（如规则的分组被改了）的不修改，标为 `conflict`。

## 轮询指定的打印机

`POST /api/v1/polls`，`{"printer_ids": ["…"]}`，operate 令牌可用。客户端上报的队列会跳过。

## 通用 Webhook

收到的 JSON 含 `schema_version`、`event_id`、`state`、`printer`、`rule`、`subject`、`message`。接收方请按 `event_id` 去重。

**签名：** 设置签名密钥后，请求头如下。

| 请求头 | 内容 |
|---|---|
| `X-PrinterBridge-Timestamp` | 时间戳 |
| `X-PrinterBridge-Signature` | `sha256=HMAC-SHA256(密钥, 时间戳 + "." + 请求体)` |

**重试：** 按 10 秒、1 分钟、5 分钟、30 分钟、每小时重试（各加减 10% 的随机间隔，避免同时重试），24 小时后放弃。一个渠道连不上时，它其余的通知一起推迟，不影响其他渠道；最多 4 个渠道同时发送。
