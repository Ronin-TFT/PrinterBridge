# 参与贡献

## 提交打印机数据（最需要）

1. 运行 `printerbridge dump <打印机IP>`。如果 community 不是 `public`，加上 `-community xxx`。
2. 打开生成的 `.snmprec` 和 `.ipp.json`，确认没有你不想公开的信息。默认已经替换了序列号、主机名、位置、IP 和 MAC。
3. 新建 Issue，标题写「设备数据：品牌 型号」，附上：
   - 导出的文件
   - 打印机面板或管理网页（浏览器打开 `http://打印机IP`）上显示的墨量、总页数截图
   - 打印机类型：激光 / 喷墨，黑白 / 彩色
   - `printerbridge get <IP>` 的输出，以及哪里不对

**不要**上传加了 `-no-redact` 的文件，也不要在 Issue 里贴管理员密码或 SNMPv3 密码。

## 提交代码

- 先运行 `gofmt -w .`、`go vet ./...`、`go test ./...`
- 修复某个机型的解析问题时，请把对应的 snmprec 文件放进 `testdata/snmprec/`，并在测试里加上断言
- 品牌识别、耗材名称修正、中文翻译都在 `profiles/*.yaml`，格式见 [profiles/README.md](profiles/README.md)
- 可以用 `printerbridge parse -profiles 目录 文件.snmprec` 离线调试规则
- 新增 IPP 状态翻译改 `internal/collector/ipp/client.go` 里的 `reasonNames`
- 不要依赖 cgo，保证所有平台（含 loong64）可以交叉编译

## 测试数据来源说明

`testdata/snmprec/` 下标注为“合成数据”的文件是按 RFC 3805 手写的，用来覆盖解析逻辑。
请不要从其他项目直接复制录制文件，除非其许可证允许并在文件头注明来源。
