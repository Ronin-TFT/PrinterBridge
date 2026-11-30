// Package device 定义“设备数据”目录：一台真机的录制数据（已脱敏）加上人工核对的期望结果。
//
// printerbridge report 生成这样的目录（打包成 zip），放进 testdata/devices/ 后由测试自动核对，
// 不需要改 Go 代码。格式说明见 testdata/devices/README.md。
package device

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/snmp"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/profile"
	"github.com/Ronin-TFT/PrinterBridge/internal/redact"
)

// 目录里的文件名
const (
	SNMPFile     = "snmp.snmprec"
	IPPFile      = "ipp.json"
	ExpectedFile = "expected.yaml"
)

// Schema 是 expected.yaml 的格式版本。
const Schema = 1

// DefaultTolerance 是余量允许的误差（百分点）：面板常按 5% 或 10% 一格显示，读数和看面板也不在同一时刻。
const DefaultTolerance = 5

// 可以写进 known_gaps 的检查项
const (
	GapProfile   = "profile"
	GapVendor    = "vendor"
	GapModel     = "model"
	GapPageCount = "page_count"
	GapSupplies  = "supplies"
)

// Expected 是人工核对的结果（expected.yaml）。没有填写的项不检查。
type Expected struct {
	Schema int `yaml:"schema"`
	// Source：device 真机录制，synthetic 手写的示例
	Source  string `yaml:"source"`
	Vendor  string `yaml:"vendor"`
	Model   string `yaml:"model"`
	Tech    string `yaml:"technology,omitempty"` // laser / inkjet / other
	Color   string `yaml:"color,omitempty"`      // color / mono
	Profile string `yaml:"profile,omitempty"`    // 应命中的品牌规则 ID，由维护者填写
	// Verified：维护者已核对过识别结果
	Verified  bool     `yaml:"verified"`
	PageCount *int64   `yaml:"page_count,omitempty"`
	Supplies  []Supply `yaml:"supplies,omitempty"`
	// KnownGaps 是目前还不对的检查项，先收数据、以后再修规则；修好后必须从这里删掉
	KnownGaps   []string `yaml:"known_gaps,omitempty"`
	Incomplete  bool     `yaml:"incomplete,omitempty"` // 采集没有读全
	ToolVersion string   `yaml:"tool_version,omitempty"`
	Notes       string   `yaml:"notes,omitempty"`
}

// Supply 是面板上看到的一种耗材。
type Supply struct {
	Color     string `yaml:"color"`
	Type      string `yaml:"type,omitempty"` // 空表示墨粉 / 墨水
	Percent   int    `yaml:"percent"`
	Tolerance int    `yaml:"tolerance,omitempty"`
}

// Device 是一份设备数据。
type Device struct {
	Vars     snmp.Vars
	Attrs    ipp.Attributes
	Expected Expected
	raw      []string // 原始文件中按行检查出的问题（类型、注释等解析后看不到的内容）
}

// 耗材类型是驼峰写法的英文单词，如 opc、wasteToner
var supplyType = regexp.MustCompile(`^[a-z][A-Za-z]{1,29}$`)

var colors = []string{"black", "cyan", "magenta", "yellow", "multi"}

var colorNames = map[string]string{"black": "黑色", "cyan": "青色", "magenta": "品红", "yellow": "黄色", "multi": "彩色"}

// percentText 把解析出的余量写成文字：-1 表示没有百分比。
func percentText(ps []int) string {
	out := make([]string, len(ps))
	for i, p := range ps {
		if out[i] = "未知"; p >= 0 {
			out[i] = fmt.Sprintf("%d%%", p)
		}
	}
	return strings.Join(out, "、")
}

// ParseExpected 解析并检查 expected.yaml；拼错的字段名会报错。
func ParseExpected(b []byte) (Expected, error) {
	var e Expected
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&e); err != nil {
		return e, err
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return e, errors.New("只能有一个 YAML 文档")
	}
	return e, e.check()
}

func (e *Expected) check() error {
	if e.Schema != Schema {
		return fmt.Errorf("schema 应为 %d", Schema)
	}
	if e.Source != "device" && e.Source != "synthetic" {
		return errors.New("source 应为 device 或 synthetic")
	}
	if strings.TrimSpace(e.Model) == "" {
		return errors.New("缺少 model")
	}
	if !slices.Contains([]string{"", "laser", "inkjet", "other"}, e.Tech) {
		return fmt.Errorf("technology 不支持 %q", e.Tech)
	}
	if !slices.Contains([]string{"", "color", "mono"}, e.Color) {
		return fmt.Errorf("color 不支持 %q", e.Color)
	}
	if e.PageCount != nil && *e.PageCount < 0 {
		return errors.New("page_count 不能为负数")
	}
	seen := map[string]bool{}
	for _, s := range e.Supplies {
		if !slices.Contains(colors, s.Color) {
			return fmt.Errorf("耗材 color 不支持 %q", s.Color)
		}
		if s.Percent < 0 || s.Percent > 100 || s.Tolerance < 0 || s.Tolerance > 50 {
			return fmt.Errorf("%s：percent 应为 0–100，tolerance 应为 0–50", s.Color)
		}
		if s.Type != "" && !supplyType.MatchString(s.Type) {
			return fmt.Errorf("耗材 type 不支持 %q", s.Type)
		}
		k := s.Color + "/" + s.Type
		if seen[k] {
			return fmt.Errorf("耗材重复：%s", k)
		}
		seen[k] = true
	}
	for _, g := range e.KnownGaps {
		if g != GapProfile && g != GapVendor && g != GapModel && g != GapPageCount && g != GapSupplies {
			return fmt.Errorf("known_gaps 不支持 %q", g)
		}
	}
	if e.Verified && len(e.KnownGaps) > 0 {
		return errors.New("还有 known_gaps 时不能标 verified")
	}
	if e.Verified && e.Profile == "" {
		return errors.New("verified 需要填写 profile")
	}
	return nil
}

// Load 读取一个设备数据目录。
func Load(dir string) (*Device, error) {
	b, err := os.ReadFile(filepath.Join(dir, ExpectedFile))
	if err != nil {
		return nil, err
	}
	d := &Device{}
	// 连注释一起检查
	var sc redact.Scrubber
	for i, line := range strings.Split(string(b), "\n") {
		if sc.Text(line) != line {
			d.raw = append(d.raw, fmt.Sprintf("%s 第 %d 行", ExpectedFile, i+1))
		}
	}
	if d.Expected, err = ParseExpected(b); err != nil {
		return nil, fmt.Errorf("%s：%w", ExpectedFile, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, SNMPFile)); err == nil {
		if d.Vars, err = snmp.ReadSnmprec(bytes.NewReader(b)); err != nil {
			return nil, fmt.Errorf("%s：%w", SNMPFile, err)
		}
		d.raw = append(d.raw, rawIssues(string(b))...)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if b, err := os.ReadFile(filepath.Join(dir, IPPFile)); err == nil {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&d.Attrs); err != nil {
			return nil, fmt.Errorf("%s：%w", IPPFile, err)
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s：后面有多余内容", IPPFile)
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if len(d.Vars) == 0 && len(d.Attrs) == 0 {
		return nil, fmt.Errorf("没有 %s 或 %s", SNMPFile, IPPFile)
	}
	return d, nil
}

// Parse 按实时采集的步骤解析录制数据。
func (d *Device) Parse(reg *profile.Registry) *model.Printer {
	p, _ := collector.ParseOffline(reg, d.Vars, d.Attrs)
	return p
}

// rawIssues 检查读成变量后看不出来的内容：IpAddress 类型的值、不认识的类型、注释。
func rawIssues(s string) []string {
	var out []string
	var sc redact.Scrubber
	seen := map[string]bool{}
	for i, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		where := fmt.Sprintf("%s 第 %d 行", SNMPFile, i+1)
		if strings.HasPrefix(line, "#") {
			if sc.Text(line) != line {
				out = append(out, where+"（注释）")
			}
			continue
		}
		f := strings.SplitN(line, "|", 3)
		if len(f) != 3 {
			continue
		}
		// 重复的 OID 只有最后一个会被解析，前面的会躲过检查
		if oid := strings.TrimPrefix(f[0], "."); seen[oid] {
			out = append(out, where+"（OID 重复）")
		} else {
			seen[oid] = true
		}
		switch f[1] {
		case "2", "4", "4x", "65", "66", "67", "70":
		case "5":
			if f[2] != "" {
				out = append(out, where+"（Null 不应有值）")
			}
		case "6":
			if strings.Trim(f[2], "0123456789.") != "" {
				out = append(out, where+"（不是 OID）")
			}
		case "64":
			if f[2] != redact.IP("") {
				out = append(out, where+"（IP 地址）")
			}
		default:
			out = append(out, where+"（不认识的类型）")
		}
	}
	return out
}

// Unredacted 检查录制数据是否还有没脱敏的内容（再脱敏一次不应有变化），返回有问题的位置。
func (d *Device) Unredacted() []string {
	out := slices.Clone(d.raw)
	var sc redact.Scrubber
	e := d.Expected
	// 用转义写的内容按行看不出来，解析后再检查一遍
	for name, s := range map[string]string{"vendor": e.Vendor, "model": e.Model, "notes": e.Notes, "tool_version": e.ToolVersion} {
		if sc.Text(s) != s {
			out = append(out, ExpectedFile+" "+name)
		}
	}
	if len(d.Vars) > 0 {
		cp := snmp.Vars{}
		for k, v := range d.Vars {
			cp[k] = v
		}
		snmp.Redact(cp, nil)
		for k, v := range cp {
			if !reflect.DeepEqual(v, d.Vars[k]) {
				out = append(out, SNMPFile+" "+k)
			}
		}
	}
	if len(d.Attrs) > 0 {
		cp := ipp.Redact(d.Attrs)
		for k, v := range d.Attrs {
			if !reflect.DeepEqual(cp[k], v) {
				out = append(out, IPPFile+" "+k)
			}
		}
	}
	slices.Sort(out)
	return out
}

// Problem 是一处与期望不符的地方。
type Problem struct {
	Item string // Gap* 之一
	Msg  string
}

// normModel 只留小写的 ASCII 字母和数字，用于比较型号。
func normModel(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, strings.ToLower(s))
}

// Compare 比较解析结果与期望，列出全部不符之处（不考虑 known_gaps）。
func Compare(reg *profile.Registry, p *model.Printer, e Expected) []Problem {
	var out []Problem
	add := func(item, format string, a ...any) {
		out = append(out, Problem{item, fmt.Sprintf(format, a...)})
	}
	if e.Profile != "" && p.Profile != e.Profile {
		add(GapProfile, "品牌规则是 %q，应为 %q", p.Profile, e.Profile)
	}
	if w := strings.ToLower(strings.TrimSpace(e.Vendor)); w != "" {
		ok := false
		for _, g := range []string{p.Vendor, p.VendorZH} {
			// “HP 惠普”“Pantum”“奔图”都算对：一方包含另一方即可
			if g = strings.ToLower(strings.TrimSpace(g)); g != "" && (strings.Contains(w, g) || strings.Contains(g, w)) {
				ok = true
			}
		}
		// 品牌的别名（如 Hewlett-Packard）：用命中的品牌规则自己的关键词判断
		if b := reg.Get(p.Profile); !ok && b != nil {
			for _, k := range b.Match.Keywords {
				ok = ok || strings.Contains(" "+w+" ", k)
			}
		}
		if !ok {
			add(GapVendor, "品牌是 %q %q，应为 %q", p.Vendor, p.VendorZH, e.Vendor)
		}
	}
	// 面板上的型号常比固件给出的短（P3300DN / Pantum P3300DN Series），一方包含另一方即可
	if w, g := normModel(e.Model), normModel(p.Model); w != "" && (g == "" || !strings.Contains(g, w) && !strings.Contains(w, g)) {
		add(GapModel, "型号是 %q，应为 %q", p.Model, e.Model)
	}
	if e.PageCount != nil {
		want := *e.PageCount
		diff := p.PageCount - want
		if diff < 0 {
			diff = -diff
		}
		// 看面板和采集之间可能又打印了几页
		if diff > max(10, want/100) {
			add(GapPageCount, "总页数是 %d，面板为 %d", p.PageCount, want)
		}
	}
	for _, w := range e.Supplies {
		tol := w.Tolerance
		if tol == 0 {
			tol = DefaultTolerance
		}
		var got []int
		ok := false
		for _, s := range p.Supplies {
			if s.Color != w.Color || (w.Type != "" && s.Type != w.Type) || (w.Type == "" && !collector.IsMarker(s)) {
				continue
			}
			got = append(got, s.Percent)
			if s.Percent >= 0 && s.Percent-w.Percent <= tol && w.Percent-s.Percent <= tol {
				ok = true
			}
		}
		switch {
		case len(got) == 0:
			add(GapSupplies, "没有读到%s耗材，面板为 %d%%", colorNames[w.Color], w.Percent)
		case !ok:
			add(GapSupplies, "%s余量读到 %s，面板为 %d%%（允许误差 %d）", colorNames[w.Color], percentText(got), w.Percent, tol)
		}
	}
	return out
}

// Check 在 Compare 的基础上处理 known_gaps：已知的问题不算失败，但已经修好的必须从列表删掉。
func Check(reg *profile.Registry, p *model.Printer, e Expected) []string {
	var out []string
	failing := map[string]bool{}
	for _, x := range Compare(reg, p, e) {
		failing[x.Item] = true
		if !slices.Contains(e.KnownGaps, x.Item) {
			out = append(out, x.Msg)
		}
	}
	for _, g := range e.KnownGaps {
		if !failing[g] {
			out = append(out, fmt.Sprintf("%s 已经符合期望，请从 known_gaps 删掉", g))
		}
	}
	return out
}
