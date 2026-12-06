# 命令参考

[← 返回 README](../README.md)

## 命令

| 命令 | 作用 |
|---|---|
| `scan` | 扫描网段，列出打印机及耗材余量 |
| `get <IP>` | 读取单台打印机 |
| `dump <IP>` | 导出原始数据（默认脱敏），用于提交适配 |
| `report <IP>` | 采集、脱敏并打包一份适配数据（zip），用于提交适配；不上传 |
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

## 示例

```bash
printerbridge scan                                  # 扫描本机所在网段
printerbridge scan -cidr 192.168.1.0/24,10.0.5.0/24 # 指定网段（逗号分隔）
printerbridge scan -dry-run                         # 只看会扫描哪些网段、多少台主机
printerbridge get 192.168.1.50                      # 读取单台打印机
printerbridge scan -format csv > printers.csv       # 导出 CSV（带 BOM，Excel 打开不乱码）
```

`scan` 默认只扫描本机所在的 /24；网卡网段更大时会提示，需要全部扫描请用 `-cidr` 指定（最大 /16）。

## `scan` / `get` 常用选项

| 选项 | 说明 |
|---|---|
| `-snmp-version` | `1`、`2c`（默认）、`3` |
| `-v3-user` `-v3-auth` `-v3-priv` | SNMPv3 用户名和算法；密码用环境变量 `PB_V3_AUTH_PASS`、`PB_V3_PRIV_PASS` |
| 环境变量 `PB_COMMUNITY` | SNMP community，默认 `public` |
| `-timeout` / `-retries` | 单次请求超时（默认 2s）/ SNMP 重试次数（默认 1；SNMPv3 不自动重试，避免一次错误密码在设备上计多次失败） |
| `-device-timeout` | 单台设备的总采集时限，默认 30s（会给 IPP 预留时间） |
| `-no-ipp` / `-no-ews` | 关闭 IPP / 打印机管理网页读取 |
| `-format` | `table`（默认）、`json`、`jsonl`（每行一台）、`csv`；`-json`、`-csv` 仍可用 |
| `-profiles` | 额外的品牌规则目录，同 id 覆盖内置规则（也可用环境变量 `PB_PROFILES`，但对 `serve` 无效） |

只有 `scan` 有的选项：

| 选项 | 说明 |
|---|---|
| `-cidr` | 要扫描的网段，逗号分隔（最大 /16） |
| `-no-mdns` | 不使用 mDNS 发现 |
| `-interface` / `-dry-run` | 只扫描指定网卡的网段（mDNS 也只在该网卡上进行）/ 只显示扫描范围。指定 `-cidr` 或 `-interface` 后，范围外的 mDNS 设备不会被采集 |
| `-workers` / `-max-inflight` / `-collect-workers` | 探测并发数（128）/ 探测阶段同时进行的连接上限（256，老旧网络可调小）/ 同时采集的打印机数（16） |

## 退出码

| 代码 | 含义 |
|---|---|
| `0` | 成功（没发现打印机也算成功） |
| `1` | 运行失败 |
| `2` | 用法错误 |
| `3` | 结果不完整（`get` 只读到部分数据，或 `dump` / `report` 超时、SNMP 导出不全） |
| `4` | 主机客户端的密钥被拒绝，需要重新注册（systemd 服务据此不再自动重启） |
| `130` | 被 Ctrl-C 中断（已输出部分结果） |
