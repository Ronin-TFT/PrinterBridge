# 开发

[← 返回 README](../README.md)

## 从源码编译

需要 Go 1.26 或更新版本，不需要 cgo。

```bash
go build -o printerbridge ./cmd/printerbridge

# 交叉编译示例：龙芯 / 鲲鹏
GOOS=linux GOARCH=loong64 CGO_ENABLED=0 go build -o printerbridge-loong64 ./cmd/printerbridge
GOOS=linux GOARCH=arm64   CGO_ENABLED=0 go build -o printerbridge-arm64   ./cmd/printerbridge
```

提交前请运行 `gofmt -l .`、`go vet ./...`（CI 还会在 Windows / macOS 目标上运行 vet）和 `go test -race ./...`。

## 代码结构

```
cmd/printerbridge/        命令行入口：每个子命令一个文件（scan.go、get.go、dump.go、serve.go、agent.go、
                          init.go、cert.go、service*.go、resetpw.go…），公共选项在 flags.go，输出格式在 format.go
internal/model/           打印机、耗材数据结构
internal/collector/       采集：snmp/、ipp/、ews/（打印机管理网页），collector.go 按优先级组合
internal/discovery/       网段展开、端口探测、mDNS、扫描调度
internal/profile/         品牌适配规则的加载、匹配和应用
internal/netpolicy/       出站访问范围（只允许私有地址和已添加的网段）
internal/redact/          dump 导出时的脱敏
internal/simulate/        SNMP 模拟打印机（printerbridge simulate）
internal/agentproto/      主机客户端与服务器之间的上报协议
internal/agent/           主机客户端：runner.go（主循环）、seq.go（序号与补传）、client.go、store.go、
                          cups.go（Linux）、winspool*.go（Windows）
internal/server/          网页服务（见下表）；static/ 为前端页面
internal/device/           设备数据目录的格式和核对（testdata/devices/），report 命令也用它
internal/datasets/        基于真机录制数据的回归测试
profiles/                 品牌适配规则（YAML，编译进程序），格式见 profiles/README.md
deploy/                   systemd 服务、Windows 命令速查、配置示例
docs/                     教程、功能说明、命令和 API 参考、设计文档
testdata/                 设备数据（devices/）、模拟数据（snmprec/）、IPP 模拟配置（ipp/）、公开数据集锁定文件（datasets/）
scripts/                  install-linux.sh（Linux 安装）、simulate.sh（snmpsim）、sim-ipp.sh（IPP 模拟）、
                          fetch-datasets.sh（下载数据集）
.github/workflows/        ci.yml（测试、漏洞检查、多平台编译）、release.yml（推送 v* 标签后打包发布）
```

`internal/server` 是一个包，按功能分文件：

| 文件 | 内容 |
|---|---|
| `app.go`、`config.go`、`web.go` | 程序组装、配置、路由表 |
| `http_auth.go`、`http_response.go` | 登录会话 / 令牌校验、JSON 响应与错误 |
| `api_*.go` | 网页接口，按资源分文件：`api_printers.go`、`api_jobs.go`、`api_targets.go`、`api_alerts.go`、`api_channels.go`、`api_settings.go`、`api_credentials.go`、`api_bindings.go`、`api_printer_auth.go`、`api_export.go` 等 |
| `ingest.go`、`inventory.go`、`domain.go`、`endpoint.go` | 采集结果入库、耗材清单、数据结构、接入方式 |
| `alerts.go`、`alert_events.go`、`notify.go`、`channel_im.go` | 告警规则、告警状态与事件、发件箱与 Webhook、企业微信 / 钉钉 / 飞书 |
| `api_alert_actions.go`、`maintwindow.go`、`api_maintenance.go` | 确认 / 暂停告警、维护时段 |
| `jobs.go`、`jobs_scan.go`、`jobs_poll.go`、`scheduler.go`、`maintenance.go` | 任务队列、扫描、轮询、定时调度、清理 |
| `credentials.go`、`snmpauth.go`、`ippauth.go`、`trust.go` | 凭据解析、SNMPv3 / IPP 认证、证书信任 |
| `authgate.go` | 认证闸门：每次发送凭据的加锁、登记和取消（文件开头写明锁顺序） |
| `authgate_policy.go`、`authgate_lockout.go`、`authgate_identity.go`、`authgate_uses.go` | 闸门用到的数据：策略检查、失败锁定、设备身份与合并、使用结果（只操作事务，不加锁） |
| `agents.go`、`agent_ingest.go`、`agent_api.go` | 主机客户端的注册、上报处理和接口 |
| `store.go`、`secrets.go`、`rotate.go`、`auth.go`、`resetpw.go` | bbolt 存储、加密、主密钥更换、用户与会话、重设密码 |
| `tlscert.go` | 自签名证书的生成、续期和指纹 |

网页界面在 `internal/server/static/`，原生 ES 模块，不需要构建：`assets/app.js` 是入口（路由表），`ui.js` 界面工具，`core.js` 登录与路由，`notify.js` 通知覆盖检查，`pages/*.js` 每个页面一个文件。改了界面要重新编译程序（文件嵌入在程序里）。

测试也按功能命名（`alerts_test.go`、`credentials_test.go`、`agent_test.go`…），共用的测试夹具在 `test_helpers_test.go`：`newTestApp(t, withClock(clk), withDevice(dev), withConfig(...))` 创建实例，`fakeClock` 是可控时钟。

## 没有真机也能测试

### SNMP 模拟打印机

内置，不需要安装其他软件：

```bash
printerbridge simulate testdata/snmprec          # 在 127.0.0.1:1161 模拟目录里的每台打印机
PB_COMMUNITY=pantum-mono printerbridge get -snmp-port 1161 -no-ipp 127.0.0.1
```

community 就是文件名（不含 `.snmprec`）；只加载一个文件时 `public` 也可以用，适合配合网页界面测试（配置文件里设置 `snmp_port: 1161`，再添加打印机 `127.0.0.1`）。模拟器只读、默认只监听本机。`dump` 导出的文件格式相同，可以直接加载。

### 公开的真机数据集

[LibreNMS](https://github.com/librenms/librenms) 公开了约 60 份打印机的 SNMP 录制数据（惠普、佳能、兄弟、理光、京瓷、柯尼卡美能达、夏普、东芝、施乐、富士胶片、三星、戴尔、爱普生、利盟、OKI、斑马、TSC 等）。它的许可证（GPL-3.0）与本项目不同，所以不随仓库分发，按需下载（固定版本并校验 SHA-256）：

```bash
scripts/fetch-datasets.sh                           # 下载到 testdata/external/librenms/
go test ./internal/datasets/                        # 回归测试：品牌识别、耗材解析、经 UDP 完整采集
printerbridge simulate testdata/external/librenms   # 把这些机型都模拟出来
```

回归测试把每份数据的解析结果与 `testdata/datasets/golden.json` 比较。修改品牌规则或解析代码后，确认差异符合预期再运行 `PB_UPDATE_GOLDEN=1 go test ./internal/datasets/` 更新；品牌识别结果在测试代码中人工确认，不会自动更新。

### IPP 模拟打印机

用 CUPS 自带的 `ippeveprinter`（macOS 自带；Debian / Ubuntu 安装 `cups-ipp-utils`）按 `testdata/ipp/*.conf` 模拟彩色激光、黑白激光和喷墨打印机，只监听本机：

```bash
scripts/sim-ipp.sh                             # 端口 18631 起
printerbridge get -ipp-port 18631 127.0.0.1
PB_IPPEVE=1 go test ./internal/datasets/ -run TestIPPEverywhereSimulator
```

### SNMPv3

认证、错误密码和引擎 ID 固定需要 [snmpsim](https://github.com/lextudio/snmpsim)（`scripts/simulate.sh` 会自动安装），只用认证、不加密：

```bash
# 选项顺序有要求：v3 选项在前，监听地址在最后；SNMP context 名就是数据文件名
snmpsim-command-responder --data-dir=testdata/snmprec --v3-engine-id=auto \
  --v3-user=pbtest --v3-auth-key=pbtestauth123 --v3-auth-proto=SHA --agent-udpv4-endpoint=127.0.0.1:1162
PB_SNMPSIM_V3=1 go test ./internal/collector/snmp/ -run TestV3AgainstSnmpsim
```
