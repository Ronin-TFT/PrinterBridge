package ews

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// 规则上限。
const (
	MaxPages        = 8
	MaxSupplyRules  = 32
	MaxRowsPerRule  = 32
	maxPatternBytes = 256
	maxMapEntries   = 64
	maxPathBytes    = 256
)

// Config 是品牌规则中的 ews 段：从管理网页读取耗材的适配器。
//
//	ews:
//	  enabled: true
//	  models: '(?i)^HP OfficeJet Pro 9\d{3}'   # 只对型号匹配的机器生效（RE2，最长 256 字节）
//	  port: 80                                  # 可选，默认 80（第一版只支持匿名 HTTP）
//	  pages:
//	    - path: /DevMgmt/ConsumableConfigDyn.xml
//	      format: xml                           # html / xml / json
//	      supplies:
//	        - row: //ConsumableInfo             # 每个匹配的元素是一个耗材
//	          name: ConsumableLabelCode/text()  # 以下字段相对于 row
//	          color: { select: ConsumableLabelCode/text(), map: { K: black, C: cyan } }
//	          type: { value: ink }
//	          level: ConsumablePercentageLevelRemaining/text()
//	          level_is_percent: true
type Config struct {
	Enabled bool         `yaml:"enabled"`
	Models  string       `yaml:"models"`
	Port    int          `yaml:"port"`
	Pages   []PageConfig `yaml:"pages"`

	models *regexp.Regexp
}

// PageConfig 是一个要读取的页面。
type PageConfig struct {
	Path     string         `yaml:"path"`
	Format   string         `yaml:"format"`
	Supplies []SupplyConfig `yaml:"supplies"`

	row []*Selector
}

// SupplyConfig 描述如何从页面中取出一组耗材。
type SupplyConfig struct {
	Row      string `yaml:"row"`
	Name     Field  `yaml:"name"`
	Color    Field  `yaml:"color"`
	Type     Field  `yaml:"type"`
	Level    Field  `yaml:"level"`
	Capacity Field  `yaml:"capacity"`
	// LevelIsPercent：余量本身就是百分比
	LevelIsPercent bool `yaml:"level_is_percent"`
	// Slot：明确对应到 SNMP/IPP 已有的、原始名称为该值的耗材（不区分大小写）；
	// 为空时按“颜色 + 类型”唯一匹配
	Slot string `yaml:"slot"`
}

// Field 是一个字段：用选择器取值（select），或固定值（value）；map 把取到的值换成规范值
// （不区分大小写，没有对应项时视为没有取到）。required 为 true 时，没有取到值的行整行跳过
// （例如用 type 的 map 只保留墨盒、粉盒，跳过打印头等其他行）。YAML 中直接写字符串等同于 select。
type Field struct {
	Select   string            `yaml:"select"`
	Value    string            `yaml:"value"`
	Map      map[string]string `yaml:"map"`
	Required bool              `yaml:"required"`

	sel *Selector
	m   map[string]string
}

// UnmarshalYAML 允许把字段直接写成选择器字符串。
func (f *Field) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		f.Select = n.Value
		return nil
	}
	type plain Field
	var p plain
	if err := n.Decode(&p); err != nil {
		return err
	}
	*f = Field(p)
	return nil
}

func (f *Field) empty() bool { return f.Select == "" && f.Value == "" }

func (f *Field) compile(name string) error {
	if f.Select != "" && f.Value != "" {
		return fmt.Errorf("%s：select 和 value 只能写一个", name)
	}
	if f.Select != "" {
		s, err := Compile(f.Select)
		if err != nil {
			return fmt.Errorf("%s：%w", name, err)
		}
		f.sel = s
	}
	if len(f.Value) > MaxTextBytes {
		return fmt.Errorf("%s：value 过长", name)
	}
	if len(f.Map) > maxMapEntries {
		return fmt.Errorf("%s：map 超过 %d 项", name, maxMapEntries)
	}
	f.m = nil
	if len(f.Map) > 0 {
		f.m = map[string]string{}
		for k, v := range f.Map {
			if len(k) > MaxTextBytes || len(v) > MaxTextBytes {
				return fmt.Errorf("%s：map 中的值过长", name)
			}
			f.m[strings.ToLower(strings.TrimSpace(k))] = v
		}
	}
	return nil
}

// get 取字段值。ok 为 false 表示没有取到（或 map 中没有对应项）。
type fieldState int

const (
	fieldOK       fieldState = iota
	fieldAbsent              // 页面上没有这个值（结构与规则不符的迹象）
	fieldUnmapped            // 有值，但不在 map 中（规则有意过滤，如打印头）
	fieldUnused              // 规则没有写这个字段
)

// get 取字段值及其状态。
func (f *Field) get(e *evaluator, row *Node) (string, fieldState, error) {
	if f.empty() {
		return "", fieldUnused, nil
	}
	v, ok := f.Value, f.Value != ""
	if f.sel != nil {
		var err error
		if v, ok, err = e.value(f.sel, row); err != nil {
			return "", fieldAbsent, err
		}
	}
	if !ok || v == "" {
		return "", fieldAbsent, nil
	}
	if f.m != nil {
		mv, ok := f.m[strings.ToLower(strings.TrimSpace(v))]
		if !ok || mv == "" {
			return "", fieldUnmapped, nil
		}
		return mv, fieldOK, nil
	}
	return v, fieldOK, nil
}

// Compile 校验并编译配置。enabled 为 false 时也会完整校验（方便贡献者先提交未启用的规则）。
func (c *Config) Compile() error {
	if c.Enabled && c.Models == "" {
		return errors.New("ews.enabled 时必须用 models 限定适用的型号")
	}
	if len(c.Models) > maxPatternBytes {
		return fmt.Errorf("ews.models 超过 %d 字节", maxPatternBytes)
	}
	if c.Models != "" {
		re, err := regexp.Compile(c.Models)
		if err != nil {
			return fmt.Errorf("ews.models：%w", err)
		}
		c.models = re
	}
	if c.Port == 0 {
		c.Port = 80
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("ews.port %d 无效", c.Port)
	}
	if len(c.Pages) == 0 || len(c.Pages) > MaxPages {
		return fmt.Errorf("ews.pages 要有 1 到 %d 个页面", MaxPages)
	}
	rules := 0
	for i := range c.Pages {
		pg := &c.Pages[i]
		where := fmt.Sprintf("ews.pages[%d]", i)
		if err := CheckPath(pg.Path); err != nil {
			return fmt.Errorf("%s.path：%w", where, err)
		}
		switch pg.Format {
		case FormatHTML, FormatXML, FormatJSON:
		default:
			return fmt.Errorf("%s.format 只能是 html、xml 或 json", where)
		}
		rules += len(pg.Supplies)
		pg.row = make([]*Selector, len(pg.Supplies))
		for j := range pg.Supplies {
			s := &pg.Supplies[j]
			w := fmt.Sprintf("%s.supplies[%d]", where, j)
			row, err := Compile(s.Row)
			if err != nil {
				return fmt.Errorf("%s.row：%w", w, err)
			}
			if row.terminal {
				return fmt.Errorf("%s.row 不能以 text() 或 @属性 结尾", w)
			}
			pg.row[j] = row
			for _, f := range []struct {
				n string
				f *Field
			}{{"name", &s.Name}, {"color", &s.Color}, {"type", &s.Type}, {"level", &s.Level}, {"capacity", &s.Capacity}} {
				if err := f.f.compile(w + "." + f.n); err != nil {
					return err
				}
			}
			if s.Level.empty() {
				return fmt.Errorf("%s 缺少 level", w)
			}
			if s.Name.empty() && s.Color.empty() {
				return fmt.Errorf("%s 至少要有 name 或 color", w)
			}
			if len(s.Slot) > MaxTextBytes {
				return fmt.Errorf("%s.slot 过长", w)
			}
		}
	}
	if rules > MaxSupplyRules {
		return fmt.Errorf("ews 耗材规则超过 %d 条", MaxSupplyRules)
	}
	return nil
}

// CheckPath 检查页面路径：以 / 开头的相对路径，不含 ..、协议、主机、片段、反斜杠、控制字符或模板占位符。
func CheckPath(p string) error {
	if p == "" || len(p) > maxPathBytes {
		return fmt.Errorf("路径为空或超过 %d 字节", maxPathBytes)
	}
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return errors.New("必须以单个 / 开头")
	}
	for i := 0; i < len(p); i++ {
		c := p[i]
		if c <= 0x20 || c >= 0x7f || c == '\\' || c == '#' || c == '{' || c == '}' || c == '$' || c == '<' || c == '>' || c == '"' || c == '\'' {
			return fmt.Errorf("含有不允许的字符 %q", c)
		}
	}
	u, err := url.Parse(p)
	if err != nil {
		return err
	}
	if u.Scheme != "" || u.Host != "" || u.User != nil || u.Opaque != "" {
		return errors.New("不能包含协议或主机")
	}
	dec, err := url.PathUnescape(u.EscapedPath())
	if err != nil {
		return err
	}
	for _, seg := range strings.Split(dec, "/") {
		if seg == ".." || seg == "." {
			return errors.New("不能包含 . 或 .. 路径段")
		}
	}
	if strings.ContainsAny(dec, "\\\x00") {
		return errors.New("含有不允许的字符")
	}
	return nil
}

// ModelMatches 判断型号是否在适用范围内。超过 256 字节的型号不匹配。
func (c *Config) ModelMatches(m string) bool {
	return c.models != nil && m != "" && len(m) <= maxPatternBytes && c.models.MatchString(m)
}

// Reading 是从管理网页读到的一个耗材。
type Reading struct {
	Supply model.Supply
	Slot   string // 见 SupplyConfig.Slot
}

// Extract 按页面规则从解析好的页面中取出耗材。complete 表示页面结构与规则相符、可以作为
// 完整的耗材清单：每条规则都至少匹配到一行，至少采用了一个耗材，且没有行因为缺少字段
// （而不是被 map 有意过滤）被跳过。
// 页面返回了错误提示等意外内容时 complete 为 false，避免把“没读到”当成“耗材已不存在”。
func (pg *PageConfig) Extract(ctx context.Context, root *Node, scope string) (out []Reading, complete bool, err error) {
	e := newEvaluator(ctx)
	complete = true
	for j := range pg.Supplies {
		s := &pg.Supplies[j]
		rows, err := e.nodes(pg.row[j], root)
		if err != nil {
			return nil, false, err
		}
		if len(rows) > MaxRowsPerRule {
			return nil, false, fmt.Errorf("%w：规则 %d 匹配到 %d 行", ErrLimit, j, len(rows))
		}
		if len(rows) == 0 {
			complete = false
		}
		for _, row := range rows {
			r, st, err := s.reading(e, row, scope)
			if err != nil {
				return nil, false, err
			}
			switch st {
			case rowOK:
				out = append(out, r)
			case rowInvalid:
				complete = false
			}
		}
	}
	// 一个耗材都没有采用（例如所有行都被有意过滤）时，无法确认页面就是耗材清单，不算完整：
	// 空清单永远不作为“耗材已不存在”的依据
	if len(out) == 0 {
		complete = false
	}
	return out, complete, nil
}

type rowState int

const (
	rowOK       rowState = iota
	rowFiltered          // 被 map 有意过滤
	rowInvalid           // 缺少必需的值
)

func (s *SupplyConfig) reading(e *evaluator, row *Node, scope string) (Reading, rowState, error) {
	filtered, invalid := false, false
	get := func(f *Field) (string, error) {
		v, st, err := f.get(e, row)
		if f.Required {
			switch st {
			case fieldUnmapped:
				filtered = true
			case fieldAbsent:
				invalid = true
			}
		}
		return v, err
	}
	name, err := get(&s.Name)
	if err != nil {
		return Reading{}, rowInvalid, err
	}
	color, err := get(&s.Color)
	if err != nil {
		return Reading{}, rowInvalid, err
	}
	typ, err := get(&s.Type)
	if err != nil {
		return Reading{}, rowInvalid, err
	}
	lv, lst, err := s.Level.get(e, row)
	if err != nil {
		return Reading{}, rowInvalid, err
	}
	if lst == fieldAbsent { // 余量元素都没有：页面结构与规则不符
		invalid = true
	}
	cv, err := get(&s.Capacity)
	if err != nil {
		return Reading{}, rowInvalid, err
	}
	switch {
	case invalid:
		return Reading{}, rowInvalid, nil
	case filtered:
		return Reading{}, rowFiltered, nil
	}
	if name == "" {
		name = color
	}
	if name == "" {
		return Reading{}, rowInvalid, nil
	}
	sp := model.Supply{
		Name: name, RawName: name, Color: color, Type: typ,
		Level: parseLevel(lv), Capacity: max(parseLevel(cv), 0),
		Source: model.SourceEWS, Scope: scope,
	}
	if s.LevelIsPercent {
		sp.Unit, sp.Capacity = model.UnitPercent, 0
	}
	sp.ComputePercent()
	return Reading{Supply: sp, Slot: s.Slot}, rowOK, nil
}

// parseLevel 解析余量：整数或小数（向下取整），允许末尾的 %；无法解析时返回 LevelUnknown。
func parseLevel(s string) int {
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "%"))
	if s == "" {
		return model.LevelUnknown
	}
	if n, err := strconv.Atoi(s); err == nil {
		if n < 0 || n > 1_000_000_000 {
			return model.LevelUnknown
		}
		return n
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || f < 0 || f > 1e9 {
		return model.LevelUnknown
	}
	return int(f)
}
