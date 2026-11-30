# PrinterBridge

跨品牌、信创友好的局域网打印机发现与耗材监控工具。

面向中小企业 IT 和学校机房：**一个文件、不装数据库、不连外网**，扫一遍就知道哪台打印机缺粉、卡纸、离线。

> 状态：早期开发（v0.1 之前）。命令行、网页界面和主机客户端都已可用，尚未发布正式版本。

**第一次使用？** 按 [安装与使用教程](docs/tutorial.md) 一步步来：从下载、安装、添加打印机，到接入企业微信 / 钉钉 / 飞书通知、备份升级，每一步都写了应该看到什么、出错怎么办。

## 目录

- [能做什么](#能做什么)
- [三种用法](#三种用法)
- [快速开始：命令行](#快速开始命令行)
- [网页界面与自动化](#网页界面与自动化)
- [主机客户端（USB 打印机）](#主机客户端usb-打印机)
- [安全、密钥与备份](#安全密钥与备份)
- [命令参考](#命令参考)
- [帮助适配你的打印机](#帮助适配你的打印机)
- [开发](#开发)
- [路线图](#路线图)

## 能做什么

| | |
|---|---|
| **自动发现** | 网段 SNMP 探测、打印端口探测（9100 / 631 / 515）和 mDNS（Bonjour）同时进行，结果合并去重 |
| **读取耗材** | 优先 SNMP Printer-MIB（RFC 3805），读不到时改用 IPP（`marker-levels`），再不行可用打印机管理网页（EWS）兜底 |
| **数值可信** | 区分“有余量但给不出数值”（-3）和“未知”（-2），不会错显示成 0%；过期的读数会标出来 |
| **品牌适配** | 用 YAML 描述品牌识别和数据修正，内置 20 多个品牌（含奔图、联想、得力、光电通、汉光、立思辰等国产 / 信创品牌）；可用 `-profiles` 加载自己的规则，不用等新版本 |
| **中文** | 耗材名称、状态和告警自动翻译成中文（如激光机上的 “Black Cartridge” 显示为“黑色粉盒”），保留原始名称；GBK 编码能正确识别 |
| **网页界面** | 定时轮询与扫描、余量历史曲线、余量不足 / 离线告警、只读 / 可操作两种 API 令牌 |
| **告警通知** | 企业微信、钉钉、飞书群机器人和通用 Webhook；按分组发到不同的群；告警可确认、暂停提醒；晚上和周末断电可设维护时段，不再误报离线 |
| **好部署** | `init` 一条命令生成配置和 HTTPS 证书；Linux 安装脚本（systemd）、Windows 原生服务；发布包附 SHA256 校验和 |
| **USB 打印机** | 共享队列（CUPS / IPP）直接添加；没共享的，在那台电脑上运行主机客户端上报 |
| **凭据安全** | SNMP v1 / v2c / v3、IPP 账号加密保存；发送前核对设备身份；连续失败自动暂停，不会把设备账号锁死 |
| **导出** | 表格、JSON、JSONL，或带 BOM 的 CSV（Excel 直接打开不乱码） |
| **信创** | 纯 Go、无 cgo，可交叉编译到 x86_64（兆芯、海光）、ARM64（鲲鹏、飞腾）、LoongArch 和 MIPS64（龙芯） |

## 三种用法

```mermaid
flowchart LR
  subgraph 局域网
    NP[网络打印机<br/>SNMP / IPP / 管理网页]
    SQ[共享打印队列<br/>CUPS / IPP]
    subgraph 办公电脑
      AG[printerbridge agent] --- USB[USB 打印机]
    end
  end
  CLI[printerbridge scan / get<br/>命令行，一次性] --> NP
  SRV[printerbridge serve<br/>网页界面 + 定时任务] --> NP
  SRV --> SQ
  AG -- HTTPS 主动上报 --> SRV
  SRV -- 群机器人 / Webhook --> 通知[企业微信 / 钉钉 / 飞书 / 自动化]
```

| 用法 | 适合 | 命令 |
|---|---|---|
| **命令行** | 临时盘点、写脚本、排查某台打印机 | `printerbridge scan` / `get` |
| **网页服务** | 长期监控、历史曲线、告警通知 | `printerbridge serve` |
| **主机客户端** | 用 USB 线连在 Windows / Linux 电脑上、没有网络地址的打印机 | `printerbridge agent` |

三种用法是同一个程序文件。

## 快速开始：命令行

从 [Releases](https://github.com/Ronin-TFT/PrinterBridge/releases) 下载对应系统的文件（正式发布前请[从源码编译](#从源码编译)）。

```bash
printerbridge scan                                  # 扫描本机所在网段
printerbridge scan -cidr 192.168.1.0/24,10.0.5.0/24 # 指定网段（逗号分隔）
printerbridge scan -dry-run                         # 只看会扫描哪些网段、多少台主机
printerbridge get 192.168.1.50                      # 读取单台打印机
printerbridge scan -format csv > printers.csv       # 导出 Excel 可用的 CSV
```

输出示例：

```
■ 192.168.1.50  HP Color LaserJet Pro M454dw（惠普）  [空闲]
  名称：NPI3A2B1C  位置：3F Office  总页数：18342  来源：snmp
  [██████░░░░]  62%  黑色粉盒 HP W2030A
  [█░░░░░░░░░]   8%  青色粉盒 HP W2031A
  [█████░░░░░]  45%  品红粉盒 HP W2033A
  [ ? ? ? ? ] 有余量  黄色粉盒 HP W2032A
  ⚠ 墨粉/墨水不足；青色耗材不足
```

默认只扫描本机所在的 /24；网卡网段更大时会提示，需要全部扫描请用 `-cidr` 指定（最大 /16）。常用选项见[命令参考](#命令参考)。

> 在单位网络里扫描网段前，请先和网络管理员确认，部分安全设备会把扫描识别为攻击。

## 网页界面与自动化

**正式安装**（详见[教程](docs/tutorial.md)第 1 节）：

```bash
# Linux：创建用户和目录、生成配置和自签名 HTTPS 证书、安装并启动 systemd 服务
sudo sh scripts/install-linux.sh server -hosts 192.168.1.10
```

```powershell
# Windows（管理员 PowerShell）
.\printerbridge.exe init -hosts 192.168.1.10
.\printerbridge.exe service install -- serve -config C:\ProgramData\PrinterBridge\serve.yaml
.\printerbridge.exe service start -name PrinterBridge
```

`init` 只创建缺少的文件，不会覆盖已有的配置、证书和数据；输出里有访问地址和证书指纹。首次打开网页时用**设置令牌**创建管理员（在数据目录的 `setup-token.txt` 里，创建后自动删除）。

**临时试用**：`printerbridge serve` 直接启动，只允许本机访问 `http://127.0.0.1:8787`，设置令牌打印在终端里。

配置示例见 [deploy/serve.example.yaml](deploy/serve.example.yaml)，Windows 命令速查见 [deploy/windows.md](deploy/windows.md)。

### 加入打印机

- **扫描**：添加网段并设置自动扫描间隔，发现的打印机自动加入清单；也可以在“打印机”页按 IP 手动添加。
- **共享打印队列**：USB 打印机接在电脑上、通过 CUPS 或 IPP 共享时，按队列地址添加（如 `ipp://192.168.1.20:631/printers/Office`）。只访问这个地址本身，不尝试其他路径或那台电脑上的其他服务。队列在线不代表打印机已连接；能否读到余量取决于驱动。
- **没有共享的 USB 打印机**：用[主机客户端](#主机客户端usb-打印机)。
- **访问范围**：只向局域网私有地址（10/8、172.16/12、192.168/16、fc00::/7）和已添加的扫描网段发起请求，始终拒绝本机回环、链路本地和云厂商元数据地址。打印机使用公网地址时，在配置文件 `network.allowed_networks` 中加入对应网段。

### 轮询、告警与通知

- **轮询**：默认每 15 分钟读取一次所有打印机，余量记入历史（默认保留 30 天）。
- **告警**：耗材余量 ≤15% 连续 2 次即告警，回到 20% 以上恢复；连续 3 次连不上判定离线。阈值可在界面调整。
- **群机器人通知**：企业微信、钉钉（支持加签）、飞书（支持签名校验）群机器人，消息以“【打印机告警】”等开头，便于设置关键词。同一个机器人发送间隔至少 3 秒；被限流时一分钟后重试。
- **按分组通知**：规则可以限定打印机分组，比如“教学楼离线”只发到教学楼群。一台打印机符合多条规则时，每条各自通知。
- **处理告警**：在“告警”页**确认**（有人在处理，不再提醒；规则开启了恢复通知时，恢复后仍通知），或**暂停提醒** 1 小时到 7 天。告警结束时确认和暂停自动清除；操作记入审计日志。
- **维护时段**：每周重复（如工作日 22:00–07:00）或一次性（如放假），可限定分组，按指定时区（默认 Asia/Shanghai）计算。时段内连不上不计入离线、不发离线通知，连通状态照常显示；耗材告警不受影响。
- **通用 Webhook 通知**：收到的 JSON 含 `schema_version`、`event_id`、`state`、`printer`、`rule`、`subject`、`message`，接收方请按 `event_id` 去重。
  - 设置签名密钥后，请求头 `X-PrinterBridge-Signature` 为 `sha256=HMAC-SHA256(密钥, 时间戳 + "." + 请求体)`，时间戳在 `X-PrinterBridge-Timestamp`。
  - 发送失败按 10 秒、1 分钟、5 分钟、30 分钟、每小时重试（各加减 10% 的随机间隔，避免同时重试），24 小时后放弃。一个渠道连不上时，它其余的通知一起推迟，不影响其他渠道；最多 4 个渠道同时发送。
- **API**：在“设置”中创建令牌，用 `Authorization: Bearer <令牌>` 访问 `/api/v1/printers` 等接口。只读令牌只能读取；operate 令牌还能触发扫描和轮询。
  - 令牌可以设置有效期（30 天到 2 年，或不过期）。“更换”生成同名、同权限的新令牌，旧令牌再保留一段过渡期（默认 24 小时，接口 `POST /api/v1/tokens/{id}/rotate` 的 `overlap_hours` 可设 0–168）。
- **通知设置检查**：概览、告警、通知页会列出还没完成的步骤（采集、添加渠道、测试、规则勾选渠道、每台打印机离线和耗材不足都有通知），并标出没有渠道的规则、没有规则使用的渠道和最近一次发送失败的渠道（渠道改了地址或签名密钥后，需要重新测试或发出一次通知才算确认能收到）。“正在告警”表格的“通知”列说明每条告警的通知是否发出、为什么没有发出；打印机详情页说明这台打印机出问题时会通知到哪里。接口：`GET /api/v1/notify/check`（管理员）。
- **批量操作**：在打印机列表勾选多台后，可以立即轮询、设置分组、暂停或恢复定时轮询、批准客户端队列。修改前先显示每台会怎样变化（分组变化会关闭的告警数）；提交时只修改与预览时一致的打印机，期间被别人改过的不修改。
  - 接口：`POST /api/v1/printers/bulk`，`{"ids": [...], "action": "set_group|enable|disable|approve", "group": "...", "dry_run": true}` 预览，返回每台的 `result`、`revision` 和（设置分组时）`effect`；再带上 `"revisions": {"<id>": <revision>}` 和 `"effects": {"<id>": "<effect>"}` 提交，期间打印机被修改、或要关闭的告警变了（如规则的分组被改了）的不修改，标为 `conflict`。轮询指定的打印机：`POST /api/v1/polls`，`{"printer_ids": [...]}`（客户端上报的队列跳过）。
- **通知发送策略**（可选）：通用 Webhook 可以限定为只用 https://（列出的内部接收方除外），或只允许发到列出的主机名、`*.域名`、IP 或网段；IP 和网段在连接时按实际地址检查。

### 凭据与设备身份

在“凭据”页添加 SNMP community、SNMPv3 账号或 IPP 队列账号，再用“绑定”决定哪些设备用哪个凭据：**指定打印机 → 最长匹配网段 → 默认**。

- **先核对身份再发送凭据**：能匿名读到序列号时自动核对；SNMPv3 需要管理员批准设备的引擎 ID；都做不到时由管理员在详情页确认。
- **扫描到的新设备**只使用公开只读 community（如 `public`），确认身份并加入清单后才会使用其他凭据；待确认的设备列在“凭据”页的“待批准”中。
- **防锁死**：同一设备上的同一账号连续认证失败 2 次后暂停 15 分钟（之后加倍，最长 6 小时）。
- **需要登录的共享队列**：只有匿名读取被拒绝时才使用账号，且不跟随重定向。`ipps://` 只把账号发给已批准或已校验的证书；`ipp://` 明文队列需要管理员在详情页单独允许“以明文发送账号”，并确认设备身份。
- **证书**：通过 HTTPS 访问的打印机，首次看到的证书显示在详情页，管理员核对指纹后批准；证书变化后需要重新批准。
- 所有修改都有操作记录。

## 主机客户端（USB 打印机）

直接用 USB 线连在 Windows / Linux 电脑上的打印机没有网络地址。在那台电脑上运行客户端，它定时读取本机打印队列，**通过 HTTPS 主动上报**给服务器（服务器不需要访问那台电脑）。

| 系统 | 读取方式 | 能读到 |
|---|---|---|
| Linux | 本机 CUPS（`/run/cups/cups.sock` 或 `http://127.0.0.1:631`），不需要 root，不读取打印数据 | 状态；驱动支持时有墨粉余量 |
| Windows | 打印后台程序 | 缺纸、卡纸、脱机等状态（取决于驱动是否及时更新）。**通常读不到墨粉余量** |

**使用步骤**

1. 服务器配置 HTTPS（`tls_cert` / `tls_key`）。客户端接口只在服务器自己提供 HTTPS 时启用，没有明文选项，暂不支持经反向代理接入。
2. 管理员在网页“客户端”页生成注册码（15 分钟内有效，只能用一次）。
3. 在连接打印机的电脑上注册（Linux 用运行服务的账号，Windows 用管理员身份），提示时粘贴注册码。自签名证书需要带上服务器证书指纹（服务器启动日志和“客户端”页都会显示）：

   ```bash
   printerbridge agent enroll -server https://192.168.1.10:8787 -server-fingerprint sha256:…
   ```

   注册码只从标准输入读取，不要写在命令行里。

4. 安装为系统服务：Windows 运行 `printerbridge service install -- agent run` 再 `service start -name PrinterBridgeAgent`；Linux 用 `sudo sh scripts/install-linux.sh agent -server … -fingerprint …`（注册和安装一步完成）。网页“客户端”页生成注册码时会显示这些命令。想先看看会上报什么，运行 `printerbridge agent collect`。
5. 新上报的队列显示为“待批准”，管理员批准后才参与告警。

**运行中的行为**

- 上报间隔由服务器决定（`agent.report_interval`，默认 1 分钟）。超过 3 个周期没有新数据，队列显示为无法连接；本机报告脱机时按一次失败计入。
- 断网期间的读数在重新连上后补进历史（最多 1 小时、1 MB），但**不会用旧数据触发或解除告警**。
- 一直没有批准、也 7 天没有新数据的待批准队列会自动删除；每个客户端最多 512 个队列记录。
- 客户端密钥只保存在本机状态目录（Linux 权限 600；Windows 只允许 SYSTEM 和 Administrators 访问，启动时检查）。在“客户端”页吊销后，它的上报全部被拒绝，`agent run` 以退出码 4 结束，需要重新注册。

## 安全、密钥与备份

凭据、Webhook 地址和签名密钥在数据库中加密保存（AES-256-GCM），接口和界面都不会再显示明文。主密钥默认在数据目录的 `master.key`（可用 `-key-file` 放到别处）。

- **备份**：数据库 `printerbridge.db` 和主密钥文件**都要备份，且分开存放**。只有数据库无法解密凭据；只有密钥没有数据。启动时会核对两者是否匹配，不匹配会拒绝启动而不是覆盖。
- **更换主密钥**：停止服务后运行 `printerbridge rotate-key`（与 `serve` 使用相同的 `-config` / `-data-dir` / `-key-file`）。它在一个事务中用新密钥重新加密全部字段；旧密钥改名为 `master.key.old-<时间>` 保留，之前的数据库备份仍需要它。中途中断时服务会拒绝启动并提示，再运行一次即可。
- **备份与恢复步骤**：见[教程](docs/tutorial.md)第 7 节（先停止服务，再复制数据库；主密钥单独存放）。
- **HTTPS 证书**：`init` 生成的自签名证书有效期 800 天，到期前 30 天“设置”页提示续期。`printerbridge cert renew` 用原私钥重新签发，指纹不变，客户端不用重新注册；`cert info` 查看地址、到期时间和指纹。
- **忘记管理员密码**：停止服务后运行 `printerbridge reset-password`（新密码从终端输入，不回显），所有会话随之退出。
- **服务账号**：Linux 以专用的 `printerbridge` 用户运行；Windows 网页服务以“本地服务”（LocalService）账号运行，安装时把配置、数据、日志目录设为只允许 SYSTEM、Administrators 和该账号访问；主机客户端以 LocalSystem 运行。
- **权限**：数据目录和密钥文件应只允许运行服务的账号访问。Linux 上为 0700 / 0600；Windows 上启动时检查，Everyone、Users 能读取时在日志中警告。
- **密码不进命令行**：SNMP community 和密码只从环境变量读取（`PB_COMMUNITY`、`PB_V3_AUTH_PASS`、`PB_V3_PRIV_PASS`），不会留在 shell 历史和进程列表里。
- **SNMP v1 / v2c 是明文**：community 会以明文出现在网络上，只能防止误用，不能防止窃听。需要保密时请用 SNMPv3（认证 + 加密）。
- **设备身份核对不是加密验证**：匿名读到的序列号可以被伪造，它只用来发现“换了一台设备”；SNMPv3 引擎 ID 批准和 HTTPS 证书批准才是更强的保证。修改凭据或绑定后，已经开始的请求最多还会持续 10 秒，担心泄露时请在设备上同时更换密码。

## 命令参考

| 命令 | 作用 |
|---|---|
| `scan` | 扫描网段，列出打印机及耗材余量 |
| `get <IP>` | 读取单台打印机 |
| `dump <IP>` | 导出原始数据（默认脱敏），用于提交适配 |
| `parse <文件>` | 离线解析 `.snmprec` / `.ipp.json`，调试品牌规则用 |
| `profiles` | 列出已加载的品牌适配规则 |
| `simulate <文件或目录>` | 用录制数据模拟打印机（没有真机时测试用） |
| `init` | 生成网页服务的配置文件和自签名 HTTPS 证书（不覆盖已有文件） |
| `serve` | 网页界面和自动化 |
| `cert info / renew` | 查看 / 续期 HTTPS 证书（续期不改变指纹） |
| `service install / start / stop / status / uninstall` | （Windows）安装和管理 Windows 服务 |
| `reset-password` | 忘记管理员密码时重设（需先停止服务） |
| `rotate-key` | 更换主密钥并重新加密（需先停止服务） |
| `backup / backup verify / backup restore` | 备份数据库、检查备份、从备份恢复（需先停止服务；主密钥另外保存） |
| `ready` | 等待本机服务就绪并确认版本（升级后检查用） |
| `agent enroll / run / status / collect` | 主机客户端 |
| `version` | 显示版本 |

运行 `printerbridge <命令> -h` 查看各命令的全部选项。

**`scan` / `get` 常用选项**

| 选项 | 说明 |
|---|---|
| `-snmp-version` | `1`、`2c`（默认）、`3` |
| `-v3-user` `-v3-auth` `-v3-priv` | SNMPv3 用户名和算法；密码用环境变量 `PB_V3_AUTH_PASS`、`PB_V3_PRIV_PASS` |
| 环境变量 `PB_COMMUNITY` | SNMP community，默认 `public` |
| `-timeout` / `-retries` | 单次请求超时（默认 2s）/ SNMP 重试次数（默认 1；SNMPv3 不自动重试，避免一次错误密码在设备上计多次失败） |
| `-device-timeout` | 单台设备的总采集时限，默认 30s（会给 IPP 预留时间） |
| `-no-ipp` / `-no-mdns` | 关闭 IPP / mDNS |
| `-format` | `table`（默认）、`json`、`jsonl`（每行一台）、`csv`；`-json`、`-csv` 仍可用 |
| `-interface` / `-dry-run` | 只扫描指定网卡的网段（mDNS 也只在该网卡上进行）/ 只显示扫描范围。指定 `-cidr` 或 `-interface` 后，范围外的 mDNS 设备不会被采集 |
| `-workers` / `-max-inflight` / `-collect-workers` | 探测并发数（128）/ 探测阶段同时进行的连接上限（256，老旧网络可调小）/ 同时采集的打印机数（16） |
| `-profiles` | 额外的品牌规则目录，同 id 覆盖内置规则（也可用环境变量 `PB_PROFILES`） |

**退出码**

| 代码 | 含义 |
|---|---|
| `0` | 成功（没发现打印机也算成功） |
| `1` | 运行失败 |
| `2` | 用法错误 |
| `3` | 结果不完整（`get` 只读到部分数据） |
| `4` | 主机客户端的密钥被拒绝，需要重新注册（systemd 服务据此不再自动重启） |
| `130` | 被 Ctrl-C 中断（已输出部分结果） |

## 帮助适配你的打印机

真机数据是这个项目最缺的。如果你的打印机识别不全或数值不对：

```bash
printerbridge dump 192.168.1.50
```

会生成 `<品牌>-<型号>.snmprec`（以及 IPP 的 `.ipp.json`）。**序列号、主机名、位置、IP、MAC 会自动脱敏**，检查一遍后附在 [Issue](https://github.com/Ronin-TFT/PrinterBridge/issues) 里即可，最好同时附上打印机面板或管理网页上显示的墨量截图。详见 [CONTRIBUTING.md](CONTRIBUTING.md)。

SNMP 和 IPP 都读不到余量、但打印机管理网页上能看到时，可以再导出管理网页的结构：

```bash
printerbridge dump -ews 192.168.1.50
printerbridge dump -ews -ews-path /status.html 192.168.1.50
```

`-ews` 只导出提取结果和页面结构指纹（元素路径，不含页面文字）；加 `-ews-raw` 会另外导出脱敏后的页面文字，自动脱敏不能保证去掉所有个人信息，分享前请逐项检查。导出只发 GET 请求，不登录、不带 Cookie。

## 开发

### 从源码编译

需要 Go 1.26 或更新版本，不需要 cgo。

```bash
go build -o printerbridge ./cmd/printerbridge

# 交叉编译示例：龙芯 / 鲲鹏
GOOS=linux GOARCH=loong64 CGO_ENABLED=0 go build -o printerbridge-loong64 ./cmd/printerbridge
GOOS=linux GOARCH=arm64   CGO_ENABLED=0 go build -o printerbridge-arm64   ./cmd/printerbridge
```

提交前请运行 `gofmt -l .`、`go vet ./...`（CI 还会在 Windows / macOS 目标上运行 vet）和 `go test -race ./...`。

### 代码结构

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
internal/datasets/        基于真机录制数据的回归测试
profiles/                 品牌适配规则（YAML，编译进程序），格式见 profiles/README.md
deploy/                   systemd 服务、Windows 命令速查、配置示例
docs/                     tutorial.md（安装与使用教程）、设计文档
testdata/                 模拟数据（snmprec/）、IPP 模拟配置（ipp/）、公开数据集锁定文件（datasets/）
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

### 没有真机也能测试

**SNMP 模拟打印机**（内置，不需要安装其他软件）：

```bash
printerbridge simulate testdata/snmprec          # 在 127.0.0.1:1161 模拟目录里的每台打印机
PB_COMMUNITY=pantum-mono printerbridge get -snmp-port 1161 -no-ipp 127.0.0.1
```

community 就是文件名（不含 `.snmprec`）；只加载一个文件时 `public` 也可以用，适合配合网页界面测试（配置文件里设置 `snmp_port: 1161`，再添加打印机 `127.0.0.1`）。模拟器只读、默认只监听本机。`dump` 导出的文件格式相同，可以直接加载。

**公开的真机数据集**：[LibreNMS](https://github.com/librenms/librenms) 公开了约 60 份打印机的 SNMP 录制数据（惠普、佳能、兄弟、理光、京瓷、柯尼卡美能达、夏普、东芝、施乐、富士胶片、三星、戴尔、爱普生、利盟、OKI、斑马、TSC 等）。它的许可证（GPL-3.0）与本项目不同，所以不随仓库分发，按需下载（固定版本并校验 SHA-256）：

```bash
scripts/fetch-datasets.sh                           # 下载到 testdata/external/librenms/
go test ./internal/datasets/                        # 回归测试：品牌识别、耗材解析、经 UDP 完整采集
printerbridge simulate testdata/external/librenms   # 把这些机型都模拟出来
```

回归测试把每份数据的解析结果与 `testdata/datasets/golden.json` 比较。修改品牌规则或解析代码后，确认差异符合预期再运行 `PB_UPDATE_GOLDEN=1 go test ./internal/datasets/` 更新；品牌识别结果在测试代码中人工确认，不会自动更新。

**IPP 模拟打印机**：用 CUPS 自带的 `ippeveprinter`（macOS 自带；Debian / Ubuntu 安装 `cups-ipp-utils`）按 `testdata/ipp/*.conf` 模拟彩色激光、黑白激光和喷墨打印机，只监听本机：

```bash
scripts/sim-ipp.sh                             # 端口 18631 起
printerbridge get -ipp-port 18631 127.0.0.1
PB_IPPEVE=1 go test ./internal/datasets/ -run TestIPPEverywhereSimulator
```

**SNMPv3**：认证、错误密码和引擎 ID 固定需要 [snmpsim](https://github.com/lextudio/snmpsim)（`scripts/simulate.sh` 会自动安装），只用认证、不加密：

```bash
# 选项顺序有要求：v3 选项在前，监听地址在最后；SNMP context 名就是数据文件名
snmpsim-command-responder --data-dir=testdata/snmprec --v3-engine-id=auto \
  --v3-user=pbtest --v3-auth-key=pbtestauth123 --v3-auth-proto=SHA --agent-udpv4-endpoint=127.0.0.1:1162
PB_SNMPSIM_V3=1 go test ./internal/collector/snmp/ -run TestV3AgainstSnmpsim
```

## 路线图

- [x] SNMP / IPP 采集、网段扫描、mDNS 发现、dump 导出
- [x] YAML 品牌适配规则、中文翻译、离线解析（`parse`）
- [x] 历史记录与定时采集、定时扫描
- [x] 网页界面（设备总览、分组、历史曲线）
- [x] 告警与通用 Webhook 通知
- [x] 企业微信 / 钉钉 / 飞书群机器人；告警确认、暂停提醒、维护时段、按分组通知
- [x] 部署：`init` 生成配置和证书、Linux 安装脚本、Windows 原生服务、发布流水线
- [x] 凭据管理（SNMPv3、IPP 账号）、设备身份核对、证书信任
- [x] 打印机管理网页（EWS）兜底解析框架（匿名读取；首个适配器 HP LEDM 待真机验证后启用）
- [x] 主机客户端：上报 Windows / Linux 电脑上 USB 打印机的状态
- [ ] v0.1：发布多平台二进制（流水线已就绪，待打标签）；Windows 服务和安装脚本的真机验证
- [ ] 主机客户端：Windows / Linux 真机验证、经反向代理接入、Windows 读取墨粉余量（实验性）
- [ ] 邮件告警；一台客户端或一个网段整体掉线时合并成一条通知
- [ ] 耗材用完时间预测
- [ ] deb / rpm 包，麒麟、统信实测

## 许可证

[Apache-2.0](LICENSE)
