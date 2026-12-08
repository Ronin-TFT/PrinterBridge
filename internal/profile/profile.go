// Package profile 实现品牌适配规则：用 YAML 描述“怎么识别这个品牌”和“它的数据要怎么修正”，
// 社区可以只改 YAML 就补充新品牌、新机型，而不用改 Go 代码。
//
// 规则分两类：
//   - 品牌规则（profiles/<品牌>.yaml）：通过 sysObjectID 企业号或关键词匹配，每台打印机最多命中一个；
//   - 通用规则（profiles/common.yaml，kind: common）：对所有打印机生效，主要是中文翻译。
//
// 应用顺序：品牌 supplies 规则 → 品牌 translate → 通用 translate；告警同理。
package profile

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ews"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/profiles"
)

// Profile 是一个品牌（或通用）适配规则文件。
type Profile struct {
	ID       string `yaml:"id"`
	Kind     string `yaml:"kind"` // "brand"（默认）或 "common"
	Vendor   string `yaml:"vendor"`
	VendorZH string `yaml:"vendor_zh"`
	Priority int    `yaml:"priority"` // 关键词同时命中多个品牌时，数值大的优先

	Match struct {
		// Enterprise 是 sysObjectID 中 1.3.6.1.4.1.<企业号> 的企业号（IANA PEN）
		Enterprise []string `yaml:"enterprise"`
		// Keywords 在型号、sysDescr、IPP 厂商等文本中匹配（不区分大小写）
		Keywords []string `yaml:"keywords"`
	} `yaml:"match"`

	// PreferIPPSupplies：该品牌的 SNMP 耗材数据经常不可用，总是尝试用 IPP 补充
	PreferIPPSupplies bool `yaml:"prefer_ipp_supplies"`

	// ExtraOIDs：厂商私有 OID，在标准 MIB 没有对应数据时使用
	ExtraOIDs struct {
		Model     string `yaml:"model"`
		Serial    string `yaml:"serial"`
		PageCount string `yaml:"page_count"`
	} `yaml:"extra_oids"`

	Supplies   []SupplyRule `yaml:"supplies"`
	Translate  []TextRule   `yaml:"translate"`
	Alerts     []TextRule   `yaml:"alerts"`
	HideAlerts []string     `yaml:"hide_alerts"`

	// EWS：从打印机管理网页读取耗材的适配器（SNMP、IPP 都读不到余量时使用），见 internal/collector/ews
	EWS *ews.Config `yaml:"ews"`

	Verified     bool     `yaml:"verified"`      // 是否经过真机验证
	TestedModels []string `yaml:"tested_models"` // 真机验证过的型号
	Notes        string   `yaml:"notes"`

	File       string `yaml:"-"`
	hideAlerts []*regexp.Regexp
}

// SupplyRule 对名称匹配的耗材做修正。每个耗材只应用第一条命中的规则。
type SupplyRule struct {
	Match          string `yaml:"match"`            // 正则，匹配原始名称
	Rename         string `yaml:"rename"`           // 新名称，可用 $1 引用分组；空表示不改
	Color          string `yaml:"color"`            // 强制颜色：black、cyan、magenta、yellow、multi
	Type           string `yaml:"type"`             // 强制类型：toner、ink、opc、wasteToner 等
	Hide           bool   `yaml:"hide"`             // 不显示该耗材
	LevelIsPercent bool   `yaml:"level_is_percent"` // 余量本身就是百分比（忽略最大容量）
	re             *regexp.Regexp
}

// TextRule 是一条正则替换。
type TextRule struct {
	Match string   `yaml:"match"`
	Text  string   `yaml:"text"`
	Types []string `yaml:"types"` // 仅用于 translate：只对这些耗材类型生效，空表示全部
	re    *regexp.Regexp
}

func (t TextRule) appliesTo(supplyType string) bool {
	if len(t.Types) == 0 {
		return true
	}
	for _, x := range t.Types {
		if x == supplyType {
			return true
		}
	}
	return false
}

// hanSpace 匹配两个汉字之间的空格，翻译后“黑色 硒鼓”合并为“黑色硒鼓”。
var hanSpace = regexp.MustCompile(`(\p{Han}) +(\p{Han})`)

func tidy(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	for i := 0; i < 2; i++ { // 两遍处理重叠的情况，如“黑 色 鼓”
		s = hanSpace.ReplaceAllString(s, "$1$2")
	}
	return s
}

// ambiguousRef 匹配 "$1耗材" 这种写法：Go 会把 "1耗材" 当成分组名，导致替换为空。
var ambiguousRef = regexp.MustCompile(`\$[0-9A-Za-z_]*[^\x00-\x7F{]`)

func checkRef(field, s string) error {
	if m := ambiguousRef.FindString(s); m != "" {
		return fmt.Errorf("%s 中的 %q 会被当成分组名，请写成 ${n} 的形式", field, m)
	}
	return nil
}

func (p *Profile) compile() error {
	if p.ID == "" {
		return fmt.Errorf("缺少 id")
	}
	if p.Kind == "" {
		p.Kind = "brand"
	}
	if p.Kind != "brand" && p.Kind != "common" {
		return fmt.Errorf("kind 只能是 brand 或 common：%q", p.Kind)
	}
	if p.Kind == "brand" && p.Vendor == "" {
		return fmt.Errorf("品牌规则缺少 vendor")
	}
	var err error
	for i := range p.Supplies {
		if p.Supplies[i].re, err = regexp.Compile(p.Supplies[i].Match); err != nil {
			return fmt.Errorf("supplies[%d].match：%w", i, err)
		}
		if err := checkRef(fmt.Sprintf("supplies[%d].rename", i), p.Supplies[i].Rename); err != nil {
			return err
		}
	}
	for i := range p.Translate {
		if p.Translate[i].re, err = regexp.Compile(p.Translate[i].Match); err != nil {
			return fmt.Errorf("translate[%d].match：%w", i, err)
		}
		if err := checkRef(fmt.Sprintf("translate[%d].text", i), p.Translate[i].Text); err != nil {
			return err
		}
	}
	for i := range p.Alerts {
		if p.Alerts[i].re, err = regexp.Compile(p.Alerts[i].Match); err != nil {
			return fmt.Errorf("alerts[%d].match：%w", i, err)
		}
		if err := checkRef(fmt.Sprintf("alerts[%d].text", i), p.Alerts[i].Text); err != nil {
			return err
		}
	}
	p.hideAlerts = nil
	for i, s := range p.HideAlerts {
		re, err := regexp.Compile(s)
		if err != nil {
			return fmt.Errorf("hide_alerts[%d]：%w", i, err)
		}
		p.hideAlerts = append(p.hideAlerts, re)
	}
	for i, k := range p.Match.Keywords {
		p.Match.Keywords[i] = strings.ToLower(k)
	}
	if p.EWS != nil {
		if p.Kind != "brand" {
			return fmt.Errorf("ews 只能写在品牌规则中")
		}
		if err := p.EWS.Compile(); err != nil {
			return err
		}
	}
	return nil
}

// Registry 是加载好的全部规则。
type Registry struct {
	brands []*Profile
	common []*Profile
}

// MaxFileBytes 是单个规则文件的大小上限。
const MaxFileBytes = 64 << 10

// Parse 解析单个 YAML 规则。
func Parse(data []byte, file string) (*Profile, error) {
	if len(data) > MaxFileBytes {
		return nil, fmt.Errorf("%s：规则文件超过 %d 字节", file, MaxFileBytes)
	}
	var p Profile
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true) // 拼错字段名时直接报错，方便贡献者发现问题
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("%s：%w", file, err)
	}
	p.File = file
	if err := p.compile(); err != nil {
		return nil, fmt.Errorf("%s：%w", file, err)
	}
	return &p, nil
}

// Load 加载内置规则；extraDir 不为空时再加载该目录下的 *.yaml，同 id 的规则会覆盖内置规则。
func Load(extraDir string) (*Registry, error) {
	byID := map[string]*Profile{}
	err := fs.WalkDir(profiles.FS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !isYAML(path) {
			return err
		}
		data, err := fs.ReadFile(profiles.FS, path)
		if err != nil {
			return err
		}
		p, err := Parse(data, "内置:"+path)
		if err != nil {
			return err
		}
		if old, dup := byID[p.ID]; dup {
			return fmt.Errorf("规则 id 重复：%s（%s 和 %s）", p.ID, old.File, p.File)
		}
		byID[p.ID] = p
		return nil
	})
	if err != nil {
		return nil, err
	}
	if extraDir != "" {
		entries, err := os.ReadDir(extraDir)
		if err != nil {
			return nil, fmt.Errorf("读取规则目录失败：%w", err)
		}
		for _, e := range entries {
			if e.IsDir() || !isYAML(e.Name()) {
				continue
			}
			path := filepath.Join(extraDir, e.Name())
			data, err := readLimited(path)
			if err != nil {
				return nil, err
			}
			p, err := Parse(data, path)
			if err != nil {
				return nil, err
			}
			byID[p.ID] = p // 覆盖内置
		}
	}
	r := &Registry{}
	for _, p := range byID {
		if p.Kind == "common" {
			r.common = append(r.common, p)
		} else {
			r.brands = append(r.brands, p)
		}
	}
	sort.Slice(r.brands, func(i, j int) bool {
		if r.brands[i].Priority != r.brands[j].Priority {
			return r.brands[i].Priority > r.brands[j].Priority
		}
		return r.brands[i].ID < r.brands[j].ID
	})
	sort.Slice(r.common, func(i, j int) bool { return r.common[i].ID < r.common[j].ID })
	return r, nil
}

// MustDefault 加载内置规则，失败时 panic（内置规则由测试保证正确）。
func MustDefault() *Registry {
	r, err := Load("")
	if err != nil {
		panic(err)
	}
	return r
}

func isYAML(name string) bool {
	return strings.HasSuffix(name, ".yaml") || strings.HasSuffix(name, ".yml")
}

// Profiles 返回全部规则（品牌在前，通用在后）。
func (r *Registry) Profiles() []*Profile {
	return append(append([]*Profile{}, r.brands...), r.common...)
}

// Get 按 id 查找规则。
func (r *Registry) Get(id string) *Profile {
	for _, p := range r.Profiles() {
		if p.ID == id {
			return p
		}
	}
	return nil
}

// Match 为打印机找品牌规则。优先级：
//  1. priority > 0 的规则（国产/OEM 品牌、Fujifilm 等）按关键词命中型号或厂商名——贴牌机常常沿用
//     代工厂的 sysObjectID，明确写在型号里的品牌比企业号更可信。只看设备固件给出的型号和厂商：
//     主机名（sysName、IPP printer-name）和 IPP 描述（printer-info）可由管理员随意设置
//     （如把惠普打印机命名为 “toshiba-office”），不能推翻企业号。SNMP 没有 hrDeviceDescr 时型号
//     取自 sysDescr，它在 SNMPv2-MIB（RFC 3418）中是只读对象，由固件给出，因此仍算型号证据——
//     东芝 e-STUDIO305CS（Lexmark 代工、Lexmark 企业号）就只在 sysDescr 中写明品牌；
//  2. sysObjectID 企业号精确匹配；
//  3. 所有规则（按优先级）在全部文本中按关键词匹配。
//
// 文本按“型号 → 厂商 → 描述 → 主机名”的顺序检查，越具体的文本越先用。
func (r *Registry) Match(p *model.Printer) *Profile {
	if r == nil || p == nil {
		return nil
	}
	texts := []string{p.Model, p.Vendor, p.Description, p.Hostname}
	if b := r.matchKeywords(texts[:2], func(b *Profile) bool { return b.Priority > 0 }); b != nil {
		return b
	}
	if pen := enterprise(p.SysObjectID); pen != "" {
		for _, b := range r.brands {
			for _, e := range b.Match.Enterprise {
				if e == pen {
					return b
				}
			}
		}
	}
	return r.matchKeywords(texts, func(*Profile) bool { return true })
}

func (r *Registry) matchKeywords(texts []string, include func(*Profile) bool) *Profile {
	for _, text := range texts {
		if text == "" {
			continue
		}
		l := " " + strings.ToLower(text) + " "
		for _, b := range r.brands {
			if !include(b) {
				continue
			}
			for _, k := range b.Match.Keywords {
				if strings.Contains(l, k) {
					return b
				}
			}
		}
	}
	return nil
}

// enterprise 从 sysObjectID 取出企业号。
func enterprise(oid string) string {
	oid = strings.TrimPrefix(oid, ".")
	const prefix = "1.3.6.1.4.1."
	if !strings.HasPrefix(oid, prefix) {
		return ""
	}
	rest := oid[len(prefix):]
	if i := strings.IndexByte(rest, '.'); i >= 0 {
		rest = rest[:i]
	}
	return rest
}

// Apply 识别品牌并应用规则，返回命中的品牌规则（可能为 nil）。可以重复调用。
func (r *Registry) Apply(p *model.Printer) *Profile {
	if r == nil || p == nil {
		return nil
	}
	b := r.Match(p)
	if b != nil {
		p.Profile = b.ID
		p.Vendor = b.Vendor
		p.VendorZH = b.VendorZH
	}
	chain := r.common
	if b != nil {
		chain = append([]*Profile{b}, r.common...)
	}

	supplies := p.Supplies[:0]
	for _, s := range p.Supplies {
		if s.RawName == "" {
			s.RawName = s.Name
		}
		s.Name = s.RawName
		hidden := false
		if b != nil {
			for _, rule := range b.Supplies {
				if !rule.re.MatchString(s.RawName) {
					continue
				}
				if rule.Hide {
					hidden = true
				}
				if rule.Rename != "" {
					s.Name = rule.re.ReplaceAllString(s.RawName, rule.Rename)
				}
				if rule.Color != "" {
					s.Color = rule.Color
				}
				if rule.Type != "" {
					s.Type = rule.Type
				}
				if rule.LevelIsPercent {
					s.Capacity = 100
					s.Note = ""
					s.ComputePercent()
				}
				break
			}
		}
		if hidden {
			continue
		}
		for _, pr := range chain {
			for _, t := range pr.Translate {
				if t.appliesTo(s.Type) {
					s.Name = t.re.ReplaceAllString(s.Name, t.Text)
				}
			}
		}
		s.Name = tidy(s.Name)
		supplies = append(supplies, s)
	}
	p.Supplies = supplies

	// 告警和耗材名称一样，每次都从原始文本重新生成，保证 Apply 可以安全地重复调用
	// 空列表也初始化为非 nil，表示“已经应用过规则，原始告警就是空的”
	if p.RawAlerts == nil {
		p.RawAlerts = append([]string{}, p.Alerts...)
	}
	var alerts []string
	seen := map[string]bool{}
alertLoop:
	for _, a := range p.RawAlerts {
		for _, pr := range chain {
			for _, re := range pr.hideAlerts {
				if re.MatchString(a) {
					continue alertLoop
				}
			}
		}
		for _, pr := range chain {
			for _, t := range pr.Alerts {
				a = t.re.ReplaceAllString(a, t.Text)
			}
		}
		a = tidy(a)
		if a != "" && !seen[a] {
			seen[a] = true
			alerts = append(alerts, a)
		}
	}
	p.Alerts = alerts
	return b
}

// readLimited 只读取普通文件，最多 MaxFileBytes+1 字节（超出的由 Parse 报错）：
// 误放的大文件或指向 FIFO、设备的链接不会卡住启动或占满内存。
func readLimited(path string) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s 不是普通文件", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
}
