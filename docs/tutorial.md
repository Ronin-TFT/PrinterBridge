# PrinterBridge 安装与使用教程

这份教程从零开始，带你把 PrinterBridge 装好并用起来。它面向学校、办公室的 IT 管理员，不需要会编程。

每一步都按同样的格式写：

- **操作**：要点什么、输入什么；
- **应该看到**：做对了会出现什么；
- **如果不是**：常见原因和解决办法。

全部做完大约需要 30–60 分钟。

---

## 目录

0. [准备](#0-准备)
1. [安装服务器](#1-安装服务器)
2. [第一次登录](#2-第一次登录)
3. [添加打印机](#3-添加打印机)
4. [设置通知：企业微信、钉钉、飞书](#4-设置通知企业微信钉钉飞书)
5. [日常处理告警](#5-日常处理告警)
6. [USB 打印机：安装主机客户端](#6-usb-打印机安装主机客户端)
7. [备份、恢复与升级](#7-备份恢复与升级)
8. [常见问题](#8-常见问题)
9. [上线前检查清单](#9-上线前检查清单)

---

## 0. 准备

### 0.1 选一台电脑当服务器

服务器要一直开着，负责定时读取打印机、发通知、提供网页界面。它的要求是：

- **一直开机。** 可以用机房的 Linux 服务器（麒麟、统信 UOS、Ubuntu 等），也可以用一台不关机的 Windows 电脑。配置要求很低，2 核 CPU、2 GB 内存足够管理几百台打印机。
- **IP 地址固定。** 请在路由器上给它绑定 IP，或手动设置静态 IP。地址变了之后，浏览器书签会打不开，主机客户端也连不上，证书也要重新生成。
- **能访问打印机所在的网段。** 需要能访问打印机的 UDP 161 端口（SNMP）和 TCP 631 端口（IPP）。
- **能访问外网（用企业微信、钉钉、飞书通知时需要）。** 只需要能访问 `qyapi.weixin.qq.com`、`oapi.dingtalk.com` 或 `open.feishu.cn`。

下文用 `192.168.1.10` 表示服务器的 IP，请换成你自己的。

### 0.2 下载安装包

在项目的 Releases 页面下载和服务器匹配的安装包：

| 服务器 | 下载哪个 |
|---|---|
| 普通 x86 电脑或服务器（Intel、AMD、兆芯、海光） | `linux-amd64.tar.gz` |
| 鲲鹏、飞腾 | `linux-arm64.tar.gz` |
| 龙芯 3A5000、3A6000 及更新 | `linux-loong64.tar.gz` |
| 龙芯 3A4000 及更早 | `linux-mips64le.tar.gz` |
| Windows 10 / 11 / Server | `windows-amd64.zip` |

不确定 Linux 是哪种 CPU？运行 `uname -m`：结果是 `x86_64` 选 amd64，`aarch64` 选 arm64，`loongarch64` 选 loong64，`mips64` 选 mips64le。

### 0.3 核对文件（推荐）

Releases 页面上有一个 `SHA256SUMS` 文件，用它确认下载的安装包没有损坏、没有被篡改。

- **Linux：** `sha256sum printerbridge-*.tar.gz`
- **Windows（PowerShell）：** `Get-FileHash .\printerbridge-*.zip`

**应该看到：** 算出来的一串字符和 `SHA256SUMS` 里对应文件那一行相同。

**如果不是：** 文件损坏或被替换了，请重新下载，不要安装。

---

## 1. 安装服务器

### 1A. Linux

**操作：**

```bash
tar -xzf printerbridge-v*-linux-amd64.tar.gz
cd printerbridge-v*-linux-amd64
sudo sh scripts/install-linux.sh server -hosts 192.168.1.10
```

`-hosts` 写的是浏览器和客户端访问服务器用的地址。可以写多个，用逗号分开，比如 `192.168.1.10,printers.school.lan`。不写的话，脚本会自动检测本机地址。

脚本会依次做这些事：

1. 创建系统用户 `printerbridge`；
2. 安装程序到 `/usr/local/bin`；
3. 生成配置文件 `/etc/printerbridge/serve.yaml`；
4. 生成自签名 HTTPS 证书；
5. 安装并启动 systemd 服务。

**应该看到：** 最后几行类似下面这样：

```
证书地址：192.168.1.10
证书指纹：sha256:3f2a…（注册客户端时使用）
浏览器 SHA-256 指纹：9C:41:…:7E
浏览器访问（第一次会提示证书不受信任：先核对浏览器显示的 SHA-256 指纹与上面一致，再继续访问）：
  https://192.168.1.10:8787
==> 安装完成。
```

这里有两个指纹，用途不同，请都记下来：

- **证书指纹**（`sha256:` 开头）：第 6 步注册客户端时使用，续期证书后也不变；
- **浏览器 SHA-256 指纹**（`9C:41:…` 这样的形式）：第 2 步在浏览器里核对证书时使用，续期证书后会变。

忘了也没关系，随时可以用下面的命令再查：

```bash
sudo printerbridge cert info -config /etc/printerbridge/serve.yaml
```

**如果不是：**

| 提示 | 处理 |
|---|---|
| `无法在这台电脑上运行` | 下载的安装包和 CPU 不匹配，回到 0.2 重新选择。 |
| `没有找到 systemctl` | 系统没有使用 systemd，需要手动运行 `printerbridge serve -config /etc/printerbridge/serve.yaml`，并自己配置开机启动。 |
| `服务没有正常运行` | 看脚本打印出的日志。最常见的原因是 8787 端口已被占用：把 `/etc/printerbridge/serve.yaml` 里的 `listen` 改成别的端口，再重新运行脚本。 |

**防火墙：** 如果脚本提示防火墙已开启，按提示放行 8787 端口，局域网里的其他电脑才能访问。

### 1B. Windows

以下命令都在**以管理员身份运行**的 PowerShell 中执行：在开始菜单里搜索 PowerShell，右键选择“以管理员身份运行”。

**操作：**

1. 解压 zip，把 `printerbridge.exe` 复制到 `C:\Program Files\PrinterBridge\`：

   ```powershell
   New-Item -ItemType Directory -Force "C:\Program Files\PrinterBridge"
   Copy-Item .\printerbridge.exe "C:\Program Files\PrinterBridge\"
   cd "C:\Program Files\PrinterBridge"
   ```

2. 生成配置和证书：

   ```powershell
   .\printerbridge.exe init -hosts 192.168.1.10
   ```

   **应该看到：** “已生成配置文件：C:\ProgramData\PrinterBridge\serve.yaml”，以及证书地址、证书指纹和浏览器 SHA-256 指纹。请把两个指纹都记下来（用途见上面 Linux 部分的说明）。

3. 安装为 Windows 服务并启动：

   ```powershell
   .\printerbridge.exe service install -- serve -config C:\ProgramData\PrinterBridge\serve.yaml
   .\printerbridge.exe service start -name PrinterBridge
   ```

   **应该看到：** “已安装服务 PrinterBridge”和“当前状态：运行中”。

   这个服务以权限很低的“本地服务”账号运行，开机自动启动，出错后会自动重启。

4. 放行防火墙，让局域网里的其他电脑能访问：

   ```powershell
   New-NetFirewallRule -DisplayName "PrinterBridge" -Direction Inbound -Protocol TCP -LocalPort 8787 -Action Allow -Profile Domain,Private
   ```

**如果不是：**

| 提示 | 处理 |
|---|---|
| `无法连接服务管理器` | PowerShell 不是以管理员身份打开的。 |
| `服务启动后又停止了` | 打开日志 `C:\ProgramData\PrinterBridge\logs\PrinterBridge\PrinterBridge.log`，看最后几行的错误信息。 |
| `服务 PrinterBridge 已经安装` | 先运行 `.\printerbridge.exe service uninstall -name PrinterBridge`，再重新安装。 |

---

## 2. 第一次登录

### 2.1 打开网页

**操作：** 在任意一台电脑的浏览器里打开 `https://192.168.1.10:8787`。

**应该看到：** 浏览器提示“您的连接不是私密连接”或“证书不受信任”。这是正常的，因为证书是服务器自己签发的，不是向证书机构购买的。

**先核对证书，再继续访问。** 局域网里别的电脑可以冒充服务器的 IP，只看地址是不够的；核对指纹后才能确定连的是自己的服务器，否则设置令牌和管理员密码可能被别人截获。

1. 点地址栏左边的“不安全”字样 → “证书无效”（或“证书详情”）；
2. 找到“指纹”下的 **SHA-256** 一行（Chrome、Edge 在“常规”或“详细信息”页，Firefox 在“指纹”部分）；
3. 和安装时显示的“浏览器 SHA-256 指纹”逐段对比（大小写、空格或冒号的差别可以忽略）。忘了可以在服务器上再查一次（Linux：`sudo printerbridge cert info -config /etc/printerbridge/serve.yaml`；Windows：`.\printerbridge.exe cert info -config C:\ProgramData\PrinterBridge\serve.yaml`）；
4. **完全一致**才点“高级”→“继续前往”。不一致或者找不到指纹，不要继续，也不要输入任何密码：改为在服务器本机上用浏览器打开 `https://127.0.0.1:8787` 完成首次设置（这个地址不经过网络，出现证书提示也可以直接继续），或者按下面的方法把证书导入到这台电脑后再访问。

> 想以后不再看到这个提示？可以把 `tls/server.crt` 导入到各台电脑的“受信任的根证书颁发机构”中。在 Linux 上，这个文件在 `/etc/printerbridge/tls/`；在 Windows 上，在 `C:\ProgramData\PrinterBridge\tls\`。
>
> 也可以改用学校、公司自己的正式证书：把 `serve.yaml` 里的 `tls_cert` 和 `tls_key` 改成正式证书的路径即可。

### 2.2 创建管理员

**操作：** 页面显示“首次设置”时，需要填写**设置令牌**。设置令牌只在第一次创建管理员时使用。按你的系统查看：

- **Linux：** `sudo cat /var/lib/printerbridge/setup-token.txt`
- **Windows：** `Get-Content C:\ProgramData\PrinterBridge\data\setup-token.txt`

把令牌粘贴进页面，再设置用户名和密码（至少 10 个字符），点“创建管理员”。

**应该看到：** 页面进入“概览”，并显示“还没有打印机”。设置令牌文件会自动删除。

**如果不是：**

| 现象 | 处理 |
|---|---|
| 浏览器打不开页面 | 先在服务器本机试 `https://127.0.0.1:8787`。本机能打开、别的电脑打不开，说明是防火墙没有放行。本机也打不开，说明服务没在运行，请查看日志。 |
| 页面直接显示登录页 | 说明管理员已经创建过了。忘记密码的处理方法见第 8 节。 |

---

## 3. 添加打印机

### 3.1 扫描网段（推荐）

**操作：**

1. 进入“扫描”页，在“添加网段”中填名称（如“办公室”）和网段（如 `192.168.1.0/24`）；
2. “自动扫描”选“1 天”，这样新接入的打印机每天会被自动发现；
3. 点“添加”，再点这一行的“立即扫描”。

页面上方会列出“本机网段”，可以直接参考。

**应该看到：** 扫描完成后，“打印机”页出现找到的打印机，以及型号、耗材余量。一个 /24 网段一般 1–2 分钟扫完，进度在“任务”页查看。

**如果不是：**

| 现象 | 处理 |
|---|---|
| 一台也没找到 | 在服务器上运行 `printerbridge get 打印机IP`，看能否读到这台打印机。读不到的话，常见原因有三个：打印机关闭了 SNMP；community 不是 `public`（见 3.3）；服务器和打印机之间有防火墙。 |
| 找到了，但显示“仅识别到设备” | 打印机响应了，但读不到耗材数据，通常是 SNMP community 不对，见 3.3。 |

### 3.2 手动添加

**操作：** 在“打印机”页底部的“手动添加打印机”中填 IP 地址，点“添加”。

**应该看到：** 页面跳到这台打印机的详情页，几秒后显示耗材余量。

### 3.3 打印机用了非默认的 SNMP community 或 SNMPv3

**操作：**

1. 进入“凭据”页，点“添加凭据”，选择类型“SNMP v1/v2c community”或“SNMPv3 用户”，填好后保存；
2. 在“绑定”里点“添加绑定”，选择这个凭据，再选择它的范围：指定打印机、某个网段，或默认。只想用于某个品牌时，再填写品牌过滤。

**应该看到：** 绑定后，下次轮询时打印机能读到完整数据。在凭据那一行点“测试”，可以立即验证。

> 为了安全，扫描到的新设备只会使用公开的只读 community（`public`）。确认是自己的打印机后，才会用你保存的凭据去访问。如果“凭据”页有“待批准”的设备，请先核对再批准。

### 3.4 给打印机分组

**操作：** 打开打印机详情页，在“设置”里填“分组”，比如“教学楼”“行政楼”“图书馆”，然后保存。

分组的用处是按楼栋或部门设置不同的告警、通知和维护时段（第 4、5 节会用到）。分组名必须**完全一样**才算同一组，建议事先定好命名。

打印机多时可以批量设置：在“打印机”列表勾选多台（表头的勾选框选中当前筛选出的全部），点“设置分组…”，填写分组后会先列出每台的变化，确认后才修改。同一栏里还可以批量立即轮询、暂停或恢复定时轮询、批准客户端队列。

---

## 4. 设置通知：企业微信、钉钉、飞书

默认情况下，告警只显示在网页上。设置通知后，耗材快用完、打印机连不上时，会自动发消息到工作群。

### 4.1 在群里添加机器人

**企业微信：**

1. 在电脑版企业微信打开要接收告警的群；
2. 点右上角“…”，选择“添加群机器人”，再选“新创建一个机器人”；
3. 起个名字（如“打印机监控”），点“添加”；
4. 复制 **Webhook 地址**，形如 `https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=…`。

**钉钉：**

1. 打开群，进入“群设置”→“机器人”→“添加机器人”，选择“自定义”；
2. 安全设置二选一：
   - 勾选“**加签**”，复制 SEC 开头的密钥；
   - 或勾选“**自定义关键词**”，填“打印机”（PrinterBridge 发出的消息都以“【打印机…】”开头）；
3. 完成后复制 **Webhook 地址**，形如 `https://oapi.dingtalk.com/robot/send?access_token=…`。

**飞书：**

1. 打开群，进入“设置”→“群机器人”→“添加机器人”，选择“自定义机器人”；
2. 复制 **Webhook 地址**，形如 `https://open.feishu.cn/open-apis/bot/v2/hook/…`；
3. 安全设置（推荐二选一）：
   - 开启“**签名校验**”，复制密钥；
   - 或设置关键词“打印机”。

> Webhook 地址就相当于密码，拿到地址的人都能往群里发消息。请不要把它发到群里或写进文档。PrinterBridge 会把它加密保存。

> **限制通用 Webhook 能发到哪里（可选）：** “设置”页的“**通知发送策略**”可以要求只用 https:// 地址（内部的 http 接收方可以单独列出），或只允许发到列出的主机名、`*.域名`、IP 或网段。主机名按地址匹配，IP 和网段按实际连接的地址匹配（域名解析到别处也会被拒绝）。不符合的渠道不能添加；已有的会在“通知”页标出，发送直接失败、不重试。群机器人只能发到官方地址，不受这个设置影响。

### 4.2 在 PrinterBridge 里添加渠道

**操作：**

1. 进入“通知”页，在“添加通知渠道”中选择类型（企业微信群机器人、钉钉群机器人或飞书群机器人）；
2. 填名称，粘贴 Webhook 地址。钉钉、飞书如果开了加签或签名校验，还要把密钥填进“签名密钥”；
3. 点“添加”，然后在列表里点“**发送测试**”。

**应该看到：** 页面提示“测试通知发送成功”，群里收到一条“【打印机监控·测试】…”。

**如果不是：**

| 页面提示 | 处理 |
|---|---|
| `这不是…的地址` | 复制的地址不完整，或选错了类型。 |
| `对方返回错误 310000`（钉钉） | 加签密钥不对，或者没设置加签、又没有设置关键词“打印机”。 |
| `对方返回错误 19021`（飞书） | 签名密钥不对，或者服务器时间不准，请校准服务器时间。 |
| `发送失败：… timeout` / `no such host` | 服务器不能访问外网或不能解析域名，请检查网络和 DNS。 |
| `发送太频繁` | 群机器人每分钟大约只能发 20 条，PrinterBridge 会自动放慢速度并重试。 |

### 4.3 让告警规则发到这个渠道

**操作：** 进入“告警”页的“告警规则”，点“耗材余量不足”这一行的“编辑”，在“发送到”里勾选刚加的渠道，然后保存。“打印机无法连接”和“打印机故障（卡纸、缺纸等）”规则也照样设置一遍。

**应该看到：** 规则那一行显示“发送到 1 个渠道”。

“概览”“告警”“通知”页顶部的“设置通知”清单会显示还差哪几步，全部完成后自动隐藏。没有选择渠道的规则、没有被规则使用的渠道会在这里和对应的表格中标出。打印机详情页的“通知”一栏列出这台打印机出问题时会发到哪些渠道。

### 4.4 按楼栋发到不同的群（可选）

比如希望教学楼的告警发到教学楼群，行政楼的告警发到行政楼群。

**操作：**

1. 先按 4.1、4.2 为每个群添加一个渠道；
2. 在“告警规则”下面点“添加规则”，类型选“打印机离线”，名称填“教学楼离线”，“适用的分组”填“教学楼”，“发送到”只勾选教学楼群；
3. 按同样的方法为每个楼栋添加规则，耗材规则也一样；
4. 最后把原来的三条默认规则**停用**，或者把它们的“适用的分组”留空、只发给总负责人。

> 一台打印机符合多条规则时，每条规则都会各自通知。如果不停用默认规则，同一个问题会收到两条消息。

---

## 5. 日常处理告警

### 5.1 收到告警后：确认

比如收到“三楼打印机青色余量 8%”，你已经订了墨盒，不想每天都收到提醒。

**操作：** 进入“告警”页，在“正在告警”里找到这一条，点“**确认**”，可以写一句备注，比如“已订墨盒，周三换”。

**应该看到：** 这一行显示“已确认”，以及谁在什么时间确认、备注内容。

确认之后：

- **不再提醒**。尚未发出的提醒会被取消；如果某条提醒在你点确认时正在发送，它仍可能送达。
- **问题解决后仍会通知**（规则勾选了“恢复时也通知”时，默认勾选）。比如换上新墨盒后，会照常收到“【打印机恢复】”。
- **再次出现需要重新确认**。告警结束后再出现，算一条新告警。

### 5.2 暂时不想被提醒：暂停

**操作：** 在这条告警的“暂停提醒…”里选择时长：1 小时、4 小时、1 天、3 天或 7 天。

**应该看到：** 显示“暂停提醒到 …”。到期后按原来的提醒间隔继续提醒，不会把暂停期间错过的提醒一次补发。

想提前恢复，点“取消暂停”即可。

### 5.3 晚上、周末断电：维护时段

教室晚上断电，每天早上都会收到一堆“打印机离线”。设置维护时段后就不会了。

**操作：**

1. 进入“告警”页，在“维护时段”下点“添加维护时段”；
2. 名称填“教学楼晚上断电”，类型选“每周重复”，勾选周一到周五，开始 `22:00`，结束 `07:00`。结束早于开始，表示到第二天早上；
3. “适用的分组”填“教学楼”；
4. 再加一条“教学楼周末”：勾选周六、周日，开始 `00:00`，结束 `23:59`；
5. 放假或停电检修时，可以加一条“一次性”时段，填开始和结束的日期时间。

**应该看到：** 正在生效的时段旁边显示“生效中”，对应的打印机在“打印机”页显示“维护中”。

维护时段的规则如下：

- 时段内打印机连不上，**不计入**离线次数，也不会产生离线告警和通知；
- 打印机列表照常显示真实的连接状态（无法连接），只是多一个“维护中”标记；
- 时段内打印机连上了，已有的离线告警照常恢复；
- 时段结束后，要重新连续失败几次（默认 3 次）才会告警，不会一结束就告警；
- 时段内读到的卡纸、缺纸等故障**不计入**（如正在换纸、检修），已排队还没发出的故障通知也不发送；已有的故障告警保持，时段结束后重新读到故障已解除才恢复；
- 耗材不足的告警不受影响，照常发送。

### 5.4 看历史记录

- **“告警”页 → “最近记录”**：每次告警、提醒、恢复的记录；
- **“通知”页 → “最近发送”**：每条通知是否发送成功，失败的原因；
- **“凭据”页 → “操作记录”**：谁在什么时候确认、暂停了告警，谁修改了规则和维护时段。

---

## 6. USB 打印机：安装主机客户端

用 USB 线连在电脑上的打印机没有自己的网络地址，服务器读不到。解决办法是在那台电脑上安装一个“客户端”，由它定时把本机打印机的状态报告给服务器。

前提：服务器是按第 1 节安装的，已经启用 HTTPS。

### 6.1 生成注册码

**操作：** 在网页的“客户端”页“添加客户端”里，“备注”填这台电脑的用途（如“财务室电脑”），点“生成注册码”。

**应该看到：** 页面显示注册码，以及 Windows 和 Linux 两种安装命令。命令里已经带好了服务器地址和证书指纹。

注册码 **15 分钟内有效，只能用一次**。

### 6.2 Windows 电脑

**操作：** 把 `printerbridge.exe` 复制到这台电脑的 `C:\Program Files\PrinterBridge\`，然后以管理员身份打开 PowerShell：

```powershell
cd "C:\Program Files\PrinterBridge"
.\printerbridge.exe agent enroll -server https://192.168.1.10:8787 -server-fingerprint sha256:3f2a…
```

出现“请输入注册码：”时，粘贴网页上的注册码并按回车。

**应该看到：** “注册成功：客户端 ag_…”。然后安装并启动服务：

```powershell
.\printerbridge.exe service install -- agent run
.\printerbridge.exe service start -name PrinterBridgeAgent
```

### 6.3 Linux 电脑

**操作：** 解压安装包，在安装包目录里运行：

```bash
sudo sh scripts/install-linux.sh agent -server https://192.168.1.10:8787 -fingerprint sha256:3f2a…
```

提示时粘贴注册码。

**应该看到：** 依次出现“注册成功”和“安装完成”。

### 6.4 批准打印队列

**操作：** 回到网页的“打印机”页，找到标着“**待批准**”的队列（地址显示为“客户端队列 …”），打开详情页，核对无误后点“批准”。

**应该看到：** 队列通过客户端定时上报参与监控和告警，像网络打印机一样显示状态。

> Windows 客户端一般只能读到缺纸、卡纸、脱机等状态，**读不到墨粉余量**，这是 Windows 打印系统本身的限制。Linux 客户端能否读到余量，取决于打印机驱动。

**如果不是：**

| 提示 | 处理 |
|---|---|
| `注册失败：… 服务器证书指纹不一致` | 指纹抄错了，或服务器换了证书私钥。在服务器上用 `cert info` 核对（命令见 2.1）。 |
| `注册失败：… connection refused` / `timeout` | 这台电脑访问不到服务器的 8787 端口，请检查防火墙。 |
| 网页上一直看不到队列 | 查看客户端日志。Windows 在 `C:\ProgramData\PrinterBridge\logs\PrinterBridgeAgent\`；Linux 运行 `sudo journalctl -u printerbridge-agent`。 |
| 服务自己停了，`service status` 显示需要重新注册 | 管理员在网页上吊销了这个客户端。按 6.5 重新注册。 |

### 6.5 重新注册

服务器换了地址，或这个客户端被吊销时需要重新注册。先按 6.1 生成新的注册码，再在这台电脑上操作，提示时粘贴注册码。

**Linux**（必须用服务账号注册，否则服务读不到密钥）：

```bash
sudo systemctl stop printerbridge-agent
sudo -u printerbridge-agent printerbridge agent enroll -force -state-dir /var/lib/printerbridge-agent -server https://192.168.1.10:8787 -server-fingerprint sha256:3f2a…
sudo systemctl start printerbridge-agent
```

**Windows（管理员 PowerShell）：**

```powershell
.\printerbridge.exe service stop -name PrinterBridgeAgent
.\printerbridge.exe agent enroll -force -server https://192.168.1.10:8787 -server-fingerprint sha256:3f2a…
.\printerbridge.exe service start -name PrinterBridgeAgent
```

**应该看到：** “注册成功”。重新注册会得到新的客户端 ID，原来的队列需要按 6.4 重新批准。

---

## 7. 备份、恢复与升级

### 7.1 要备份什么

| 文件 | Linux 位置 | Windows 位置 | 说明 |
|---|---|---|---|
| 数据库 | `/var/lib/printerbridge/printerbridge.db` | `C:\ProgramData\PrinterBridge\data\printerbridge.db` | 打印机、历史、规则、账号等 |
| **主密钥** | `/etc/printerbridge/master.key` | `C:\ProgramData\PrinterBridge\master.key` | **没有它，数据库里保存的密码、Webhook 地址都无法解密** |
| 配置文件 | `/etc/printerbridge/serve.yaml` | `C:\ProgramData\PrinterBridge\serve.yaml` | |
| HTTPS 证书 | `/etc/printerbridge/tls/` | `C:\ProgramData\PrinterBridge\tls\` | 换了私钥，所有客户端都要重新注册 |

**主密钥要和数据库分开保存**，比如放在不同的 U 盘，或者一个存到加密的网盘、另一个存在本地。这样即使数据库备份泄露，里面的密码也解不开。

### 7.2 怎样备份

用 `printerbridge backup` 备份数据库。数据库正在使用时不能备份，需要先停止服务，整个过程不到一分钟。备份会生成一个目录，里面是数据库副本和 `manifest.json`（程序版本、数据库版本、校验和），然后马上用 `backup verify` 检查一遍。

**Linux：**

```bash
sudo systemctl stop printerbridge
sudo printerbridge backup -config /etc/printerbridge/serve.yaml -out /备份位置/printerbridge-$(date +%F)
sudo printerbridge backup verify -config /etc/printerbridge/serve.yaml /备份位置/printerbridge-$(date +%F)
sudo systemctl start printerbridge
```

**Windows（管理员 PowerShell）：**

```powershell
.\printerbridge.exe service stop -name PrinterBridge
.\printerbridge.exe backup -config C:\ProgramData\PrinterBridge\serve.yaml -out "D:\备份\printerbridge-$(Get-Date -Format yyyy-MM-dd)"
.\printerbridge.exe backup verify -config C:\ProgramData\PrinterBridge\serve.yaml "D:\备份\printerbridge-$(Get-Date -Format yyyy-MM-dd)"
.\printerbridge.exe service start -name PrinterBridge
```

**应该看到：** `backup verify` 显示“备份完好”和“主密钥 … 与备份匹配”。不写 `-out` 时，备份放在数据目录下的 `backups\<时间>`。

`backup` 只备份数据库。**主密钥、配置文件和证书另外复制一次即可**（它们很少变化；更换主密钥或续期证书后再复制一次）：

```bash
sudo cp /etc/printerbridge/master.key /安全的位置/master.key
sudo tar -czf /备份位置/printerbridge-config.tar.gz /etc/printerbridge/serve.yaml /etc/printerbridge/tls
```

建议每周备份一次，修改了重要设置之后也备份一次。备份里有加密的账号信息，请放在只有管理员能访问的地方。

### 7.3 恢复（例如换了一台服务器）

1. 在新服务器上按第 1 节安装；**IP 要和原来的服务器相同**，否则需要重新生成证书、所有客户端重新注册；
2. 停止服务；
3. 把备份的 `master.key`、`serve.yaml`、`tls` 目录放回 7.1 表格里的位置（覆盖新生成的文件），在 Linux 上修正所有者：`sudo chown -R printerbridge: /etc/printerbridge`；
4. 恢复数据库：
   ```bash
   sudo printerbridge backup restore -config /etc/printerbridge/serve.yaml /备份位置/printerbridge-2026-11-20
   ```
   恢复时先把备份复制到数据目录，对这份副本检查校验和、数据库结构，并确认主密钥与备份匹配（不匹配时拒绝恢复，说明第 3 步放回的主密钥不对）。输入 `yes` 确认后，当前数据库先复制一份为 `printerbridge.db.before-restore-<时间>`，再被替换；文件所有者自动沿用原来的。恢复过程中服务无法启动，中途断电也不会丢失数据库；
5. 启动服务，登录网页检查：
   - 打印机列表正常；
   - 在“通知”页点“发送测试”，能收到消息；
   - 在“凭据”页点“测试”，凭据可以正常使用。

> 用旧备份恢复时，备份时间之后的数据会丢失。另外，备份时还没发出的通知在恢复后可能会补发，已超过 24 小时的通知不会再发。

### 7.4 升级

**新版本可能会自动升级数据库，升级后就不能再用旧版本打开**，要退回旧版本只能用升级前的备份恢复。

**Linux：** 下载新版本安装包（先按 7.6 核对下载的文件），解压后运行同一个命令：

```bash
sudo sh scripts/install-linux.sh server
```

脚本会依次：

1. 用新程序生成缺少的配置和证书，再用服务账号检查配置、证书、数据目录和主密钥。没通过时脚本停下，正在运行的旧版本不受影响；
2. 停止服务，把数据库备份到数据目录下的 `backups/pre-upgrade-<时间>`（默认 `/var/lib/printerbridge/backups/`）并检查，包括主密钥是否匹配；旧程序也复制到这个目录（`printerbridge.prev`）。只保留最近 5 份。备份失败时重新启动旧版本，不升级；
3. 这时才替换 `/usr/local/bin/printerbridge`，启动新版本，等待服务就绪（数据库可读、后台任务在运行），并确认运行的是新版本。

**应该看到：** 最后显示“服务已就绪（新版本号）”和“安装完成”，以及升级前备份的位置。

如果新版本没有启动或没有就绪，脚本会显示日志和回退命令，大致是：

```bash
sudo systemctl stop printerbridge
sudo printerbridge backup restore -config /etc/printerbridge/serve.yaml -yes /var/lib/printerbridge/backups/pre-upgrade-<时间>
sudo install -m 755 /var/lib/printerbridge/backups/pre-upgrade-<时间>/printerbridge.prev /usr/local/bin/printerbridge
sudo systemctl start printerbridge
```

主机客户端用 `install-linux.sh agent` 升级（客户端不需要备份数据库）。如果网页服务和客户端装在同一台电脑上，它们共用一个程序：只运行 `install-linux.sh server` 升级即可，脚本会同时重启客户端；这时直接运行 `agent` 升级会被拒绝，以免跳过数据库备份。

**Windows（管理员 PowerShell）：**

```powershell
# 1. 先用新版本检查配置（不会修改任何文件），显示“配置检查通过”再继续
.\新版本目录\printerbridge.exe serve -config C:\ProgramData\PrinterBridge\serve.yaml -check-config
# 2. 停止服务，用旧版本（当前目录的程序）备份，备份里记录的是旧版本号，回退时会提示换回它；再用新版本检查
.\printerbridge.exe service stop -name PrinterBridge
.\printerbridge.exe backup -config C:\ProgramData\PrinterBridge\serve.yaml -out "D:\备份\pre-upgrade-$(Get-Date -Format yyyyMMdd)"
.\新版本目录\printerbridge.exe backup verify -config C:\ProgramData\PrinterBridge\serve.yaml "D:\备份\pre-upgrade-$(Get-Date -Format yyyyMMdd)"
# 3. 把旧的 printerbridge.exe 复制一份留着，再用新的覆盖 C:\Program Files\PrinterBridge\printerbridge.exe
.\printerbridge.exe service start -name PrinterBridge
# 4. 等待服务就绪，并确认是新版本
.\printerbridge.exe ready -config C:\ProgramData\PrinterBridge\serve.yaml
```

**应该看到：** `ready` 显示“服务已就绪（新版本号）”；网页“设置”页的“系统”里，版本号是新版本，“运行状态”为“正常”。没有就绪时：停止服务，用 `backup restore` 恢复第 2 步的备份，换回旧的 `printerbridge.exe`，再启动。

### 7.5 证书续期

自签名证书的有效期约 2 年。到期前 30 天，网页“设置”页会提示“请尽快续期”。

**操作：**

```bash
sudo printerbridge cert renew -config /etc/printerbridge/serve.yaml
sudo systemctl restart printerbridge
```

在 Windows 上，执行 `.\printerbridge.exe cert renew -config C:\ProgramData\PrinterBridge\serve.yaml`，然后停止、启动服务。

续期使用原来的私钥，**证书指纹（`sha256:` 开头）不变，客户端不用重新注册**。但浏览器 SHA-256 指纹会变：续期命令会显示新的值，浏览器再次提示证书不受信任时，按第 2 步用新值核对后再继续访问。之前导入过证书的电脑，需要重新导入新的 `server.crt`。

服务器 IP 变了的话，加 `-hosts 新IP` 续期。

### 7.6 核对下载的安装包

每个版本的发布页上，除了安装包还有：

- `SHA256SUMS`：所有文件的校验和；
- `*.spdx.json`：软件物料清单（SBOM），列出程序包含的全部第三方组件和版本；
- GitHub 构建证明：证明安装包是由本项目的 GitHub Actions 从对应的源码标签构建的，没有被替换。

**核对校验和（Linux）：** 把安装包和 `SHA256SUMS` 下载到同一个目录，运行：

```bash
sha256sum -c SHA256SUMS --ignore-missing
```

应该看到下载的文件后面是 `OK`。Windows 上运行 `Get-FileHash .\printerbridge-v1.2.3-windows-amd64.zip`，与 `SHA256SUMS` 中对应的一行比较。

**核对构建证明（需要安装 GitHub CLI `gh`，在任意电脑上运行即可）：**

```bash
gh attestation verify printerbridge-v1.2.3-linux-amd64.tar.gz --repo Ronin-TFT/PrinterBridge
```

应该看到 `Verification succeeded`。校验和只能发现下载损坏；构建证明还能确认文件确实来自本项目的发布流程。

### 7.7 运行状态和监控

服务提供两个不需要登录的检查地址，供监控系统、负载均衡或脚本使用：

| 地址 | 含义 |
|---|---|
| `/healthz` | 进程在运行就返回 `ok`（不访问数据库） |
| `/readyz` | 数据库可读、计划任务和通知发送在正常运行时返回 200 和 `ready 版本号`；否则返回 503 和未通过的项目（`database`、`scheduler`、`dispatcher`） |

网页“设置”页的“系统”里也能看到“运行状态”。

**Prometheus 指标：** `/api/v1/metrics`，需要 API 令牌（“设置”页创建，只读即可）。

> 创建令牌时建议设置有效期（默认 90 天）。快到期时，令牌列表会提示“即将过期”：点“**更换**”会生成同名、同权限的新令牌，旧令牌再保留 24 小时，这期间新旧都能用；把新令牌写进 `credentials_file` 后，Prometheus 下一次抓取就会用上。令牌的创建、更换和吊销都记在审计日志里。

Prometheus 配置示例：

```yaml
scrape_configs:
  - job_name: printerbridge
    scheme: https
    metrics_path: /api/v1/metrics
    authorization:
      credentials_file: /etc/prometheus/printerbridge.token   # 只放令牌本身
    tls_config:
      ca_file: /etc/prometheus/printerbridge-server.crt        # 服务器的 server.crt
    static_configs:
      - targets: ["192.168.1.10:8787"]
```

常用指标：

| 指标 | 说明 |
|---|---|
| `printerbridge_ready` | 1 表示就绪；可以对 0 告警 |
| `printerbridge_outbox_pending`、`printerbridge_outbox_oldest_pending_age_seconds` | 待发送的通知数、最早一条等了多久（持续增长说明通知渠道有问题） |
| `printerbridge_collection_duration_seconds` | 读取一台打印机的耗时，按接入方式和结果分组 |
| `printerbridge_deliveries_total` | 通知发送次数，按渠道类型和结果（sent / retry / failed）分组 |
| `printerbridge_last_poll_duration_seconds` | 最近一次轮询的总耗时（接近轮询间隔时可以加大 `poll_workers`） |
| `printerbridge_job_queue_wait_seconds`、`printerbridge_job_duration_seconds` | 任务排队等待和运行的时间，按类型分组：`scan`（扫描）、`poll_all`（全部轮询）、`poll_selected`（刷新指定打印机） |
| `printerbridge_job_queue_length{lane}`、`printerbridge_job_running{lane}` | 排队和运行中的任务：`main` 是扫描和全部轮询，`express` 是刷新指定打印机（不用排在长时间的扫描后面） |
| `printerbridge_db_size_bytes`、`printerbridge_db_update_duration_seconds` | 数据库大小、写入耗时 |
| `printerbridge_maintenance_last_*` | 最近一次清理过期数据的结果 |

指标里不含打印机 ID、地址等信息。

---

## 8. 常见问题

**忘记管理员密码怎么办？**

在服务器上停止服务，然后重设：

- **Linux：**
  ```bash
  sudo systemctl stop printerbridge
  sudo -u printerbridge printerbridge reset-password -config /etc/printerbridge/serve.yaml
  sudo systemctl start printerbridge
  ```
- **Windows（管理员 PowerShell）：**
  ```powershell
  .\printerbridge.exe service stop -name PrinterBridge
  .\printerbridge.exe reset-password -config C:\ProgramData\PrinterBridge\serve.yaml
  .\printerbridge.exe service start -name PrinterBridge
  ```

按提示输入两次新密码，输入时屏幕上不显示。重设后，所有已登录的浏览器都会退出。

**服务启动不了，或启动后马上停止？**

先运行检查，它会逐项列出配置、证书、数据目录和主密钥，并指出哪一项有问题（只读取，不修改任何文件）：

- **Linux：** `sudo -u printerbridge printerbridge serve -config /etc/printerbridge/serve.yaml -check-config`
- **Windows：** `.\printerbridge.exe serve -config C:\ProgramData\PrinterBridge\serve.yaml -check-config`

**网页提示“服务器内部错误（编号 req_…）”？**

技术细节没有显示在网页上，而是和这个编号一起记在服务器日志里。在 Linux 上运行 `sudo journalctl -u printerbridge | grep 编号` 查看；在 Windows 上打开 `C:\ProgramData\PrinterBridge\logs\PrinterBridge\PrinterBridge.log` 搜索编号。

**余量显示“未知”或“仅识别到设备”？**

打印机没有通过 SNMP 提供耗材数据，或 community 不对，见 3.3。也可以在服务器上运行 `printerbridge get 打印机IP` 直接读取一次，看能读到哪些数据。

**每天早上收到一批“打印机离线”？**

设置维护时段，见 5.3。

**同一个问题收到两条通知？**

有两条规则同时覆盖了这台打印机，比如默认规则加上楼栋规则。请停用默认规则，或缩小它的分组，见 4.4。

**群里收不到消息，但“发送测试”成功？**

先看“告警”页“正在告警”表格的“通知”列：没有发出时点“为什么？”，会列出原因（规则没有选择渠道、渠道已停用或不符合发送策略、发送失败的错误、已确认或暂停、维护时段等）。也可以逐项检查：

- 规则是否勾选了这个渠道（4.3）；
- 告警是否已被确认或暂停；
- 打印机是否在维护时段内；
- 在“通知”页的“最近发送”里，看这条通知是“已发送”“已取消”还是“失败”，以及原因。

**浏览器每次都提示证书不安全？**

把证书导入各电脑的受信任根证书（见 2.1），或者改用正式证书。

**服务器换了 IP？**

1. 续期证书：
   - **Linux：** `sudo printerbridge cert renew -config /etc/printerbridge/serve.yaml -hosts 新IP`
   - **Windows：** `.\printerbridge.exe cert renew -config C:\ProgramData\PrinterBridge\serve.yaml -hosts 新IP`
2. 重启服务；
3. 主机客户端需要修改服务器地址，目前只能重新注册，见 6.5（服务器地址用新 IP）。

**在哪里看日志？**

| 系统 | 服务器 | 客户端 |
|---|---|---|
| Linux | `sudo journalctl -u printerbridge` | `sudo journalctl -u printerbridge-agent` |
| Windows | `C:\ProgramData\PrinterBridge\logs\PrinterBridge\` | `C:\ProgramData\PrinterBridge\logs\PrinterBridgeAgent\` |

---

## 9. 上线前检查清单

- [ ] 服务器 IP 固定，证书里包含这个 IP（`printerbridge cert info`）
- [ ] 其他电脑能用浏览器打开管理页面
- [ ] 打印机都已加入，主要打印机能读到耗材余量
- [ ] 打印机都设置了分组
- [ ] 至少一个通知渠道“发送测试”成功，并且已勾选到规则上
- [ ] 断电的教室已设置维护时段
- [ ] USB 打印机的客户端已注册，队列已批准
- [ ] 已用 `printerbridge backup` 备份一次数据库并用 `backup verify` 检查，主密钥单独存放
- [ ] 记录了：管理员账号、证书指纹、备份位置、本教程的位置
