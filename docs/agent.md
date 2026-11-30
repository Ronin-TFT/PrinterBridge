# 主机客户端（USB 打印机）

[← 返回 README](../README.md)

直接用 USB 线连在 Windows / Linux 电脑上的打印机没有网络地址。在那台电脑上运行客户端，它定时读取本机打印队列，**通过 HTTPS 主动上报**给服务器（服务器不需要访问那台电脑）。

| 系统 | 读取方式 | 能读到 |
|---|---|---|
| Linux | 本机 CUPS（`/run/cups/cups.sock` 或 `http://127.0.0.1:631`），不需要 root，不读取打印数据 | 状态；驱动支持时有墨粉余量 |
| Windows | 打印后台程序 | 缺纸、卡纸、脱机等状态（取决于驱动是否及时更新）。**通常读不到墨粉余量** |

## 使用步骤

1. 服务器配置 HTTPS（`tls_cert` / `tls_key`）。客户端接口只在服务器自己提供 HTTPS 时启用，没有明文选项，暂不支持经反向代理接入。
2. 管理员在网页“客户端”页生成注册码（15 分钟内有效，只能用一次）。
3. 在连接打印机的电脑上安装。“客户端”页会显示带好服务器地址和证书指纹的命令：

   **Linux**（一条命令完成创建账号、注册和启动）：

   ```bash
   sudo sh scripts/install-linux.sh agent -server https://192.168.1.10:8787 -fingerprint sha256:…
   ```

   **Windows**（管理员 PowerShell）：

   ```powershell
   .\printerbridge.exe agent enroll -server https://192.168.1.10:8787 -server-fingerprint sha256:…
   .\printerbridge.exe service install -- agent run
   .\printerbridge.exe service start -name PrinterBridgeAgent
   ```

   提示时粘贴注册码。注册码只从标准输入读取，不要写在命令行里。

4. 新上报的队列显示为“待批准”，管理员批准后才参与告警。

想先看看会上报什么，运行 `printerbridge agent collect`。要换服务器地址或密钥被吊销时，见[教程 6.5 重新注册](tutorial.md#65-重新注册)。

## 运行中的行为

- 上报间隔由服务器决定（`agent.report_interval`，默认 1 分钟）。超过 3 个周期没有新数据，队列显示为无法连接；本机报告脱机时按一次失败计入。
- 断网期间的读数在重新连上后补进历史（最多 1 小时、1 MB），但**不会用旧数据触发或解除告警**。
- 一直没有批准、也 7 天没有新数据的待批准队列会自动删除；每个客户端最多 512 个队列记录。
- 客户端密钥只保存在本机状态目录（Linux 权限 600；Windows 只允许 SYSTEM 和 Administrators 访问，启动时检查）。在“客户端”页吊销后，它的上报全部被拒绝，`agent run` 以退出码 4 结束，需要重新注册。
