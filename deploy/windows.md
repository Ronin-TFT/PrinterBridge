# 在 Windows 上安装

完整的图文步骤见 [docs/tutorial.md](../docs/tutorial.md)，这里是命令速查。以下命令都在**以管理员身份运行**的 PowerShell 中执行。

## 网页服务

```powershell
# 1. 放置程序（普通用户不能修改的位置；service install 只接受 Program Files 下的程序）
New-Item -ItemType Directory -Force "C:\Program Files\PrinterBridge"
Copy-Item .\printerbridge.exe "C:\Program Files\PrinterBridge\"
cd "C:\Program Files\PrinterBridge"

# 2. 生成配置和 HTTPS 证书（默认在 C:\ProgramData\PrinterBridge）；-hosts 写这台电脑的局域网 IP
.\printerbridge.exe init -hosts 192.168.1.10

# 3. 安装并启动服务（以“本地服务”账号运行，开机自动启动，出错自动重启）
.\printerbridge.exe service install -- serve -config C:\ProgramData\PrinterBridge\serve.yaml
.\printerbridge.exe service start -name PrinterBridge

# 4. 首次设置令牌
Get-Content C:\ProgramData\PrinterBridge\data\setup-token.txt

# 5. 允许局域网访问
New-NetFirewallRule -DisplayName "PrinterBridge" -Direction Inbound -Protocol TCP -LocalPort 8787 -Action Allow -Profile Domain,Private
```

日志：`C:\ProgramData\PrinterBridge\logs\PrinterBridge\PrinterBridge.log`。
`master.key` 用于解密已保存的密码和通知地址，请单独备份。

## 主机客户端（USB 打印机）

```powershell
New-Item -ItemType Directory -Force "C:\Program Files\PrinterBridge"
Copy-Item .\printerbridge.exe "C:\Program Files\PrinterBridge\"
cd "C:\Program Files\PrinterBridge"

# 在网页“客户端”页生成注册码，然后注册（提示时粘贴注册码）
.\printerbridge.exe agent enroll -server https://192.168.1.10:8787 -server-fingerprint sha256:…

.\printerbridge.exe service install -- agent run
.\printerbridge.exe service start -name PrinterBridgeAgent
```

客户端以 LocalSystem 运行，注册信息在 `C:\ProgramData\PrinterBridge\agent`（只允许 SYSTEM 和 Administrators 访问）。
Windows 版只读取打印后台程序的状态（缺纸、卡纸、脱机等），一般读不到墨粉余量；“Microsoft Print to PDF”等虚拟打印机会被跳过。

## 常用命令

在程序所在目录（`C:\Program Files\PrinterBridge`）运行。

| 操作 | 命令 |
|---|---|
| 查看状态 | `.\printerbridge.exe service status -name PrinterBridge` |
| 停止 / 启动 | `.\printerbridge.exe service stop -name …` / `.\printerbridge.exe service start -name …` |
| 升级 | **先备份数据库**，按[教程 7.4](../docs/tutorial.md#74-升级)操作；直接替换程序后可能无法退回旧版本 |
| 卸载 | `.\printerbridge.exe service uninstall -name …`（保留配置和数据） |

客户端的密钥被吊销后，服务会正常停止且不再自动重启，`service status` 会显示原因；[重新注册](../docs/tutorial.md#65-重新注册)后再启动即可。
