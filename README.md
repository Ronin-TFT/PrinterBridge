# PrinterBridge

局域网打印机监控工具：**一个程序，看住所有打印机。**

扫一遍网段，就知道哪台缺粉、卡纸、离线；出了问题，自动通知到企业微信、钉钉或飞书群。面向中小企业 IT 和学校机房，不装数据库，采集和监控不需要外网。

> 早期开发（v0.1 之前），尚未发布正式版本。

## 功能

- **自动发现**：扫描网段和 mDNS，自动识别型号
- **读取耗材**：SNMP、IPP、打印机网页依次尝试，读不到就显示“未知”，不会错显示成 0%
- **网页界面**：一屏看全部打印机，余量历史曲线，批量分组
- **告警通知**：企业微信、钉钉、飞书、Webhook；按分组发到不同的群；支持确认、暂停和维护时段
- **USB 打印机**：在接打印机的电脑上装一个客户端，经 HTTPS 上报
- **凭据安全**：加密保存，先核对设备身份再发送，失败自动暂停
- **国产与信创**：内置 20 多个品牌规则；支持 x86_64、ARM64、LoongArch、MIPS64

## 快速开始

没有正式版本前，请[从源码编译](docs/development.md#从源码编译)。

**先用命令行看看效果：**

```bash
printerbridge scan                   # 扫描本机所在网段
printerbridge get 192.168.1.50       # 读取单台打印机
```

```
■ 192.168.1.50  HP Color LaserJet Pro M454dw（惠普）  [空闲]
  [██████░░░░]  62%  黑色粉盒 HP W2030A
  [█░░░░░░░░░]   8%  青色粉盒 HP W2031A
  ⚠ 墨粉/墨水不足；青色耗材不足
```

> 在单位网络里扫描网段前，请先和网络管理员确认，部分安全设备会把扫描识别为攻击。

**再试网页界面**（只允许本机访问）：

```bash
printerbridge serve
```

打开 <http://127.0.0.1:8787>，用终端里显示的设置令牌创建管理员。

**正式安装**到服务器：按[安装与使用教程](docs/tutorial.md)一步步来，约 30–60 分钟。

## 三种用法

三种用法是同一个程序文件。

| 用法 | 适合 | 命令 |
|---|---|---|
| 命令行 | 临时盘点、排查某台打印机 | `printerbridge scan` / `get` |
| 网页服务 | 长期监控、告警通知 | `printerbridge serve` |
| 主机客户端 | USB 打印机 | `printerbridge agent` |

```mermaid
flowchart LR
  CLI[命令行] --> NP[网络打印机]
  SRV[网页服务] --> NP
  SRV --> SQ[共享打印队列]
  USB[USB 打印机] --- AG[主机客户端]
  AG -- HTTPS 上报 --> SRV
  SRV --> MSG[企业微信 / 钉钉 / 飞书 / Webhook]
```

## 文档

| 想做什么 | 看这里 |
|---|---|
| 安装、添加打印机、设置通知、备份升级 | [安装与使用教程](docs/tutorial.md) |
| 查网页功能的细节 | [网页界面功能说明](docs/guide.md) |
| 监控 USB 打印机 | [主机客户端](docs/agent.md) |
| 查命令、选项和退出码 | [命令参考](docs/commands.md) |
| 写脚本、接 Webhook | [API 与 Webhook](docs/api.md) |
| 了解加密、备份和安全边界 | [安全、密钥与备份](docs/security.md) |
| Windows 命令速查 | [deploy/windows.md](deploy/windows.md) |
| 编译、看代码结构、没有真机时测试 | [开发](docs/development.md) |
| 写品牌适配规则 | [profiles/README.md](profiles/README.md) |
| 看后续计划 | [路线图](docs/roadmap.md) |

## 帮助适配你的打印机

真机数据是这个项目最缺的，尤其是奔图、联想、得力等国产品牌。提交一份只要几分钟，不用写代码：

```bash
printerbridge report 192.168.1.50
```

按提示对照面板填写墨量，检查脱敏后的内容，把生成的 zip 附到 [Issue](https://github.com/Ronin-TFT/PrinterBridge/issues/new/choose)。程序不上传任何数据。详见 [CONTRIBUTING.md](CONTRIBUTING.md)。

## 许可证

[Apache-2.0](LICENSE)
