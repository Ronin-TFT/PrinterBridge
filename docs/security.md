# 安全、密钥与备份

[← 返回 README](../README.md)

凭据、Webhook 地址和签名密钥在数据库中加密保存（AES-256-GCM），接口和界面都不会再显示明文。主密钥默认在数据目录的 `master.key`（可用 `-key-file` 放到别处）。

## 备份与主密钥

- **备份**：数据库 `printerbridge.db` 和主密钥文件**都要备份，且分开存放**。只有数据库无法解密凭据；只有密钥没有数据。启动时会核对两者是否匹配，不匹配会拒绝启动而不是覆盖。
- **更换主密钥**：停止服务后运行 `printerbridge rotate-key`（与 `serve` 使用相同的 `-config` / `-data-dir` / `-key-file`）。它在一个事务中用新密钥重新加密全部字段；旧密钥改名为 `master.key.old-<时间>` 保留，之前的数据库备份仍需要它。中途中断时服务会拒绝启动并提示，再运行一次即可。
- **备份与恢复步骤**：见[教程第 7 节](tutorial.md#7-备份恢复与升级)（先停止服务，再复制数据库；主密钥单独存放）。

## 证书、密码与服务账号

- **HTTPS 证书**：`init` 生成的自签名证书有效期 800 天，到期前 30 天“设置”页提示续期。`printerbridge cert renew` 用原私钥重新签发，指纹不变，客户端不用重新注册；`cert info` 查看地址、到期时间和指纹。
- **忘记管理员密码**：停止服务后运行 `printerbridge reset-password`（新密码从终端输入，不回显），所有会话随之退出。
- **服务账号**：Linux 以专用的 `printerbridge` 用户运行；Windows 网页服务以“本地服务”（LocalService）账号运行，安装时把配置、数据、日志目录设为只允许 SYSTEM、Administrators 和该账号访问；主机客户端以 LocalSystem 运行。
- **权限**：数据目录和密钥文件应只允许运行服务的账号访问。Linux 上为 0700 / 0600；Windows 上启动时检查，Everyone、Users 能读取时在日志中警告。
- **密码不进命令行**：SNMP community 和密码只从环境变量读取（`PB_COMMUNITY`、`PB_V3_AUTH_PASS`、`PB_V3_PRIV_PASS`），不会出现在程序参数里。但直接输入 `export PB_V3_AUTH_PASS=密码` 仍可能留在 shell 历史中，建议隐藏输入：

  ```bash
  read -rs PB_V3_AUTH_PASS && export PB_V3_AUTH_PASS    # bash / zsh，输入时不显示
  ```

  ```powershell
  $env:PB_V3_AUTH_PASS = [pscredential]::new("x", (Read-Host "密码" -AsSecureString)).GetNetworkCredential().Password
  ```

## 已知的安全边界

- **SNMP v1 / v2c 是明文**：community 会以明文出现在网络上，只能防止误用，不能防止窃听。需要保密时请用 SNMPv3（认证 + 加密）。
- **设备身份核对不是加密验证**：匿名读到的序列号可以被伪造，它只用来发现“换了一台设备”；SNMPv3 引擎 ID 批准和 HTTPS 证书批准才是更强的保证。修改凭据或绑定后，已经开始的请求最多还会持续 10 秒，担心泄露时请在设备上同时更换密码。
