# 品牌适配规则

这个目录下的每个 `.yaml` 文件是一条规则，会被编译进程序。**补充新品牌、修正某个机型，只需要改 YAML，不用写 Go 代码。**

## 两类规则

| 类型 | 文件 | 作用 |
|---|---|---|
| 品牌规则 | `hp.yaml`、`pantum.yaml` …… | 识别品牌；修正该品牌的耗材名称、颜色、余量算法、告警 |
| 通用规则 | `common.yaml`（`kind: common`） | 对所有打印机生效：英文耗材名和告警翻译成中文、隐藏“就绪”等非告警 |

每台打印机最多命中一个品牌规则。执行顺序：品牌 `supplies` → 品牌 `translate` → 通用 `translate`；告警同理。

## 品牌是怎么识别的

按顺序检查，先命中的生效：

1. **优先关键词**：`priority` 大于 0 的规则，在型号、厂商名里查找关键词。贴牌机常沿用代工厂的企业号，所以型号里写明的品牌更可信。国产品牌设为 10。
2. **企业号**：SNMP `sysObjectID` 形如 `1.3.6.1.4.1.11.2.3.9.1`，其中 `11` 是 IANA 分配给 HP 的企业号。
3. **其余关键词**：所有规则，依次在型号、厂商名、描述、主机名里查找。靠前的文本先用；同一段文本命中多个品牌时，`priority` 大的优先。

关键词不区分大小写。匹配时文本两端会补空格，所以 `' hp '` 只匹配独立的单词 “HP”，不会误中 “Chopper”。

## 字段说明

```yaml
id: pantum                # 唯一标识，和文件名一致
vendor: Pantum            # 品牌英文名
vendor_zh: 奔图           # 品牌中文名
priority: 10              # 可选，默认 0

match:
  enterprise: ['40000']   # sysObjectID 企业号，可多个；不确定就留空
  keywords: ['pantum', '奔图']

prefer_ipp_supplies: false  # true：即使 SNMP 有耗材数据也再查 IPP（SNMP 数据经常不准的品牌）

extra_oids:               # 厂商私有 OID，只在标准 MIB 缺这个字段时使用
  model: ''
  serial: ''
  page_count: ''

supplies:                 # 按原始耗材名匹配，每个耗材只用第一条命中的规则
  - match: '(?i)^Toner$'  # Go 正则（RE2 语法）
    rename: '黑色粉盒'     # 新名称；可用 ${1} 引用分组
    color: black          # black / cyan / magenta / yellow / multi
    type: toner           # toner / ink / opc / wasteToner / fuser ……
    hide: false           # true：不显示这个耗材
    level_is_percent: true  # 余量本身就是百分比，忽略打印机报的最大容量

translate:                # 名称替换，按顺序全部执行；可用 types 限定耗材类型
  - { match: '(?i)\bcartridge\b', text: '粉盒', types: [toner] }

alerts:                   # 告警文本替换，按顺序全部执行
  - { match: '(?i)^Toner Low$', text: '墨粉不足' }

hide_alerts:              # 匹配的告警不显示
  - '(?i)^ready$'

ews:                      # 可选：从打印机管理网页读取耗材（SNMP、IPP 都读不到余量时才用）
  enabled: false          # 有真机验证过才改成 true
  models: '(?i)^HP OfficeJet'   # 必填（启用时）：只对型号匹配的机器生效
  port: 80                # 第一版只支持匿名 HTTP，只发 GET，不登录
  pages:                  # 最多 8 个页面，合计最多 32 条耗材规则
    - path: /DevMgmt/ConsumableConfigDyn.xml   # 以 / 开头的固定路径，不能含 ..、主机名或占位符
      format: xml         # html / xml / json
      supplies:
        - row: //ConsumableInfo              # 每个匹配的元素是一个耗材（最多 32 行）
          color: { select: ConsumableLabelCode/text(), map: { K: black, C: cyan }, required: true }
          type: { select: ConsumableTypeEnum/text(), map: { ink: ink }, required: true }
          level: ConsumablePercentageLevelRemaining/text()
          level_is_percent: true
          # name: 选择器；slot: 'Black Cartridge' 明确对应 SNMP/IPP 已有的耗材

verified: false           # 有真机验证过才改成 true
tested_models: []         # 验证过的型号，例如 ['P3301DN', 'M6506NW']
notes: ''                 # 给维护者看的说明
```

拼错字段名会直接报错，不会被悄悄忽略。

> **注意分组引用**：替换文本里紧跟中文时必须写 `${1}耗材`，不能写 `$1耗材`。后者会被 Go 当成名为 “1耗材” 的分组，结果替换成空字符串。程序加载规则时会检查这种写法。

## 怎么调试一条规则

不需要打印机，用别人提交的 dump 文件就行：

```bash
# 把新规则放在任意目录，同 id 会覆盖内置规则
printerbridge parse -profiles ./my-rules testdata/snmprec/pantum-mono.snmprec

# 同时有 SNMP 和 IPP 数据时一起传入
printerbridge parse -profiles ./my-rules xxx.snmprec xxx.ipp.json

# 检查规则能否加载、看看都命中了哪些关键词
printerbridge profiles -profiles ./my-rules
```

用户在自己单位里也可以这样做：把修正规则放在一个目录里，运行时加 `-profiles 目录`，或者设置环境变量 `PB_PROFILES`，不用等新版本发布。

`PB_PROFILES` 只对命令行有效。网页服务要用 `serve -profiles /绝对路径`，或在配置文件里设置 `profiles_dir`。

## 提交规则的要求

- 改动必须附上对应的 dump 文件（放进 `testdata/snmprec/`），并在 `internal/profile/profile_test.go` 里加断言
- 企业号只写有把握的；查不到可靠来源就只用关键词
- 真机验证过才能把 `verified` 改成 `true`，并在 `tested_models` 里写明型号

## 管理网页（ews）选择器

选择器是 XPath 的一个很小的子集，不支持函数和正则：

- `//ConsumableInfo`：任意深度的元素；`a/b`：子元素；`*`：任意元素；`.`：当前元素
- `tr[2]`：第 2 个；`td[@class='level']`：属性等于某值；`td[@class]`：有某属性
- 结尾可以是 `text()`（元素及其后代的文本）或 `@属性名`；字段不写结尾时取 `text()`
- 名称不区分大小写，XML 命名空间前缀会被忽略；JSON 的键名就是元素名，数组的每一项与数组同名

字段写法：直接写选择器字符串，或 `{ select: 选择器, map: {原值: 规范值}, required: true }`，或固定值 `{ value: ink }`。
`required: true` 的字段取不到对应值的行会被跳过（例如用 `type` 的 `map` 只保留墨盒、跳过打印头）。

只有管理网页上 SNMP、IPP 都没有给出余量的耗材才会被填入；已有余量不会被覆盖，对应关系有歧义时宁可保持未知。
写好规则后，用 `printerbridge dump -ews <IP>` 检查提取结果（见 [CONTRIBUTING.md](../CONTRIBUTING.md#导出管理网页结构)）。
