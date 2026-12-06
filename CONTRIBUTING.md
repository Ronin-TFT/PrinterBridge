# 参与贡献

## 提交打印机数据（最需要）

几分钟，不用写代码：

1. 在能访问打印机的电脑上运行：

   ```bash
   printerbridge report 打印机IP
   ```

   community 不是 `public` 时，先用环境变量设置：
   - Linux / macOS：`read -rs PB_COMMUNITY && export PB_COMMUNITY`（输入时不显示，也不留在 shell 历史里）
   - Windows PowerShell：`$env:PB_COMMUNITY = Read-Host "community"`

2. 按提示对照面板填写型号、墨量、总页数，不知道的直接回车。
3. 检查程序列出的文字，没有问题输入 `yes`，得到一个 `*-report.zip`。序列号、主机名、位置、联系人、IP、MAC、邮箱和网址会自动脱敏，但自动脱敏不能保证去掉所有信息。程序不上传任何数据。
4. [新建 Issue](https://github.com/Ronin-TFT/PrinterBridge/issues/new/choose)，选“提交设备数据”，把 zip 拖进去。

数值全对也欢迎提交，可以把这个机型标为真机验证。**不要**在 Issue 里贴管理员密码或 SNMPv3 密码，也不要上传用 `dump -no-redact` 导出的文件。

收到的数据怎样变成测试，见 [testdata/devices/README.md](testdata/devices/README.md)。

### 导出管理网页结构

SNMP 和 IPP 都读不到余量、但打印机管理网页上能看到时，可以再导出管理网页的结构：

```bash
printerbridge dump -ews 192.168.1.50
printerbridge dump -ews -ews-path /status.html 192.168.1.50
```

- `-ews` 只导出提取结果和页面结构指纹（元素路径，不含页面文字）。
- 加 `-ews-raw` 会另外导出脱敏后的页面文字。自动脱敏不能保证去掉所有个人信息，分享前请逐项检查。
- 导出只发 GET 请求，不登录、不带 Cookie。

## 提交代码

- 先运行 `gofmt -w .`、`go vet ./...`、`go test ./...`
- 修复某个机型的解析问题时，请把对应的数据放进 [testdata/devices/](testdata/devices/README.md)（加一个目录即可，测试会自动核对）
- 品牌识别、耗材名称修正、中文翻译都在 `profiles/*.yaml`，格式见 [profiles/README.md](profiles/README.md)
- 可以用 `printerbridge parse -profiles 目录 文件.snmprec` 离线调试规则
- 新增 IPP 状态翻译改 `internal/collector/ipp/client.go` 里的 `reasonNames`
- 不要依赖 cgo，保证所有平台（含 loong64）可以交叉编译

## 测试数据来源说明

`testdata/snmprec/` 下标注为“合成数据”的文件是按 RFC 3805 手写的，用来覆盖解析逻辑。
请不要从其他项目直接复制录制文件，除非其许可证允许并在文件头注明来源。
