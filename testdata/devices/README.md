# 设备数据

每个目录是一台打印机的录制数据（已脱敏），加上人工核对的期望结果。**加一个机型只要加一个目录，不用改代码。**

```
testdata/devices/pantum-p3300dn/
├── snmp.snmprec     SNMP 录制数据
├── ipp.json         IPP 录制数据（snmp.snmprec 和 ipp.json 至少有一个）
└── expected.yaml    面板上的实际数值和应有的识别结果
```

仓库里的 `_example` 目录是格式示例，不是真机数据。

## 有打印机：提交数据

运行 `printerbridge report <打印机IP>`，把生成的 zip 附到 Issue。详见 [CONTRIBUTING.md](../../CONTRIBUTING.md)。

## 维护者：把收到的数据放进来

1. 解开 zip，把里面的目录放到这里，删掉 `recognized.json`（只供查看）。
2. 通读 `snmp.snmprec`、`ipp.json` 和 `expected.yaml`，确认没有单位名称、人名等信息；确认提交者在 Issue 里同意按 Apache-2.0 公开。
3. 在 `expected.yaml` 里填 `profile`（应命中的品牌规则 ID）。
4. 运行测试：

   ```bash
   go test ./internal/device/
   ```

5. 还对不上的项写进 `known_gaps`，先收数据，以后再修规则。修好后测试会提醒删掉。
6. 全部对上、已核对过，把 `verified` 改为 `true`。

## expected.yaml 字段

| 字段 | 说明 |
|---|---|
| `schema` | 固定为 `1` |
| `source` | `device`（真机）或 `synthetic`（手写示例） |
| `vendor`、`model` | 品牌、型号。`model` 必填，与识别出的型号一方包含另一方即算对（只比较英文字母和数字）；`vendor` 与识别出的中文或英文品牌一方包含另一方即算对 |
| `technology` | `laser`、`inkjet`、`other` |
| `color` | `color`、`mono` |
| `profile` | 应命中的品牌规则 ID；不填不检查 |
| `page_count` | 面板上的总页数；误差在 10 页或 1% 以内算对 |
| `supplies` | 面板上的余量，每项有 `color`、`percent`；可选 `type`（如 `opc`，不填表示墨粉 / 墨水）和 `tolerance`（允许误差，默认 5 个百分点） |
| `known_gaps` | 目前还不对的项：`profile`、`vendor`、`model`、`page_count`、`supplies` |
| `verified` | 维护者已核对；要求填了 `profile` 且没有 `known_gaps` |
| `incomplete` | 采集没有读全 |
| `tool_version`、`notes` | 导出时的程序版本、补充说明 |

没有填写的项不检查；拼错字段名会报错。

## 测试检查什么

- 品牌、型号、总页数和余量与 `expected.yaml` 一致；
- 没有残留的 IP、MAC、主机名等（再脱敏一次不应有变化）。这个检查认不出单位名称和人名，仍要人工通读；
- 目录里没有多余文件。
