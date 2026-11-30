package profile

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector/snmp"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// 内置规则必须全部能加载（YAML 语法、正则、id 唯一）。
func TestBuiltinProfilesLoad(t *testing.T) {
	r, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if len(r.brands) < 15 || len(r.common) != 1 {
		t.Errorf("品牌规则 %d 个，通用规则 %d 个", len(r.brands), len(r.common))
	}
	pens := map[string]string{}
	for _, b := range r.brands {
		if len(b.Match.Enterprise) == 0 && len(b.Match.Keywords) == 0 {
			t.Errorf("%s 没有任何匹配条件", b.ID)
		}
		for _, e := range b.Match.Enterprise {
			if other, dup := pens[e]; dup {
				t.Errorf("企业号 %s 同时出现在 %s 和 %s", e, other, b.ID)
			}
			pens[e] = b.ID
		}
	}
}

func TestMatch(t *testing.T) {
	r := MustDefault()
	cases := []struct {
		p    model.Printer
		want string
	}{
		{model.Printer{SysObjectID: "1.3.6.1.4.1.11.2.3.9.1"}, "hp"},
		{model.Printer{SysObjectID: ".1.3.6.1.4.1.1602.4.7"}, "canon"},
		{model.Printer{Model: "Pantum P3301DN Series"}, "pantum"},
		{model.Printer{Model: "奔图 M6506NW"}, "pantum"},
		{model.Printer{Model: "HP LaserJet Pro M404dn"}, "hp"},
		{model.Printer{Model: "FUJI XEROX DocuPrint P355 d"}, "fujifilm"},
		{model.Printer{Model: "Xerox WorkCentre 6515"}, "xerox"},
		{model.Printer{Model: "bizhub C300i"}, "konica-minolta"},
		{model.Printer{Vendor: "EPSON", Model: "L6270 Series"}, "epson"},
		// 贴牌机沿用代工厂的企业号时，型号里明确的品牌优先
		{model.Printer{SysObjectID: "1.3.6.1.4.1.253.8.62", Model: "FUJI XEROX DocuPrint P355 d"}, "fujifilm"},
		{model.Printer{SysObjectID: "1.3.6.1.4.1.2435.2.3.9.1", Model: "Lenovo LJ2405D"}, "lenovo"},
		{model.Printer{SysObjectID: "1.3.6.1.4.1.2435.2.3.9.1", Model: "MFC-L2700DW"}, "brother"},
		{model.Printer{Model: "Chopper 9000"}, ""},    // 不能因为包含 "hp" 字母误判
		{model.Printer{Model: "Smoking Printer"}, ""}, // 不能误判为 OKI
	}
	for _, c := range cases {
		got := ""
		if p := r.Match(&c.p); p != nil {
			got = p.ID
		}
		if got != c.want {
			t.Errorf("Match(%+v) = %q，期望 %q", c.p, got, c.want)
		}
	}
}

func loadFixture(t *testing.T, name string) *model.Printer {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "testdata", "snmprec", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	v, err := snmp.ReadSnmprec(f)
	if err != nil {
		t.Fatal(err)
	}
	return snmp.Parse(v)
}

func names(p *model.Printer) []string {
	var out []string
	for _, s := range p.Supplies {
		out = append(out, s.Name)
	}
	return out
}

func TestApplyHP(t *testing.T) {
	r := MustDefault()
	p := loadFixture(t, "hp-color-laser.snmprec")
	if b := r.Apply(p); b == nil || b.ID != "hp" {
		t.Fatalf("应命中 hp 规则，得到 %v", b)
	}
	if p.Vendor != "HP" || p.VendorZH != "惠普" || p.Profile != "hp" {
		t.Errorf("品牌字段 = %q %q %q", p.Vendor, p.VendorZH, p.Profile)
	}
	want := []string{"黑色粉盒 HP W2030A", "青色粉盒 HP W2031A", "品红粉盒 HP W2033A", "黄色粉盒 HP W2032A"}
	if got := names(p); !reflect.DeepEqual(got, want) {
		t.Errorf("耗材名称 = %q，期望 %q", got, want)
	}
	if p.Supplies[0].RawName != "Black Cartridge HP W2030A" {
		t.Errorf("应保留原始名称，得到 %q", p.Supplies[0].RawName)
	}
	if want := []string{"墨粉/墨水不足", "青色耗材不足"}; !reflect.DeepEqual(p.Alerts, want) {
		t.Errorf("告警 = %q，期望 %q", p.Alerts, want)
	}
	// 重复应用结果不变
	before := append([]model.Supply(nil), p.Supplies...)
	r.Apply(p)
	if !reflect.DeepEqual(before, p.Supplies) {
		t.Error("Apply 不是幂等的")
	}
}

func TestApplyPantum(t *testing.T) {
	r := MustDefault()
	p := loadFixture(t, "pantum-mono.snmprec")
	r.Apply(p)
	if p.Profile != "pantum" || p.VendorZH != "奔图" {
		t.Errorf("品牌 = %q %q", p.Profile, p.VendorZH)
	}
	if want := []string{"黑色粉盒", "硒鼓"}; !reflect.DeepEqual(names(p), want) {
		t.Errorf("耗材名称 = %q", names(p))
	}
}

func TestTranslateByType(t *testing.T) {
	r := MustDefault()
	p := &model.Printer{Supplies: []model.Supply{
		{Name: "Black Cartridge", Type: "inkCartridge"},
		{Name: "Black Cartridge", Type: "toner"},
		{Name: "Waste Toner Box", Type: "wasteToner"},
		{Name: "Drum Unit", Type: "opc"},
		{Name: "Photo Black ink", Type: "ink"},
	}}
	r.Apply(p)
	want := []string{"黑色墨盒", "黑色粉盒", "废粉盒", "硒鼓", "照片黑墨水"}
	if got := names(p); !reflect.DeepEqual(got, want) {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestAlerts(t *testing.T) {
	r := MustDefault()
	p := &model.Printer{Alerts: []string{
		"Sleep mode on", "Ready", "Paper jam in tray 2", "Tray 2 empty",
		"Front cover open", "Replace black cartridge", "Waste toner container nearly full", "就绪",
		"Drum near end of life", "Drum end of life",
	}}
	r.Apply(p)
	want := []string{"卡纸 in tray 2", "纸盒2 缺纸", "Front 机盖打开", "请更换黑色耗材", "废粉盒将满", "硒鼓寿命将尽", "硒鼓寿命已尽"}
	if !reflect.DeepEqual(p.Alerts, want) {
		t.Errorf("got %q\nwant %q", p.Alerts, want)
	}
}

func TestUserOverride(t *testing.T) {
	dir := t.TempDir()
	yaml := `id: pantum
vendor: Pantum
vendor_zh: 奔图（自定义）
match:
  keywords: [pantum]
supplies:
  - match: '^硒鼓$'
    rename: '感光鼓组件'
  - match: '粉盒'
    hide: true
`
	if err := os.WriteFile(filepath.Join(dir, "my.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := loadFixture(t, "pantum-mono.snmprec")
	r.Apply(p)
	if p.VendorZH != "奔图（自定义）" {
		t.Errorf("用户规则未覆盖内置规则：%q", p.VendorZH)
	}
	if want := []string{"感光鼓组件"}; !reflect.DeepEqual(names(p), want) {
		t.Errorf("耗材 = %q", names(p))
	}
}

func TestBadProfile(t *testing.T) {
	cases := map[string]string{
		"缺少 id":   "vendor: X\n",
		"未知字段":    "id: x\nvendor: X\nmatchh: {}\n",
		"正则错误":    "id: x\nvendor: X\nsupplies: [{match: '('}]\n",
		"kind 错误": "id: x\nkind: foo\n",
		"分组引用歧义":  "id: x\nvendor: X\nalerts: [{match: '(a)', text: '$1耗材'}]\n",
	}
	for name, y := range cases {
		if _, err := Parse([]byte(y), name); err == nil {
			t.Errorf("%s：应报错", name)
		}
	}
}

// C3：非幂等的自定义告警规则在多次 Apply 后不能重复替换。
func TestApplyAlertsIdempotent(t *testing.T) {
	dir := t.TempDir()
	y := "id: acme\nvendor: Acme\nmatch: { keywords: [acme] }\nalerts:\n  - { match: 'Paper jam', text: 'Paper jam (check tray)' }\n"
	if err := os.WriteFile(filepath.Join(dir, "a.yaml"), []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := &model.Printer{Model: "Acme P1", Alerts: []string{"Paper jam"}}
	for i := 0; i < 3; i++ {
		r.Apply(p)
	}
	if len(p.Alerts) != 1 || p.Alerts[0] != "卡纸 (check tray)" {
		t.Errorf("告警 = %q", p.Alerts)
	}
}

// 主机名、描述里出现高优先级品牌的关键词，不能推翻企业号；型号里出现时才可以（贴牌机）。
func TestPriorityKeywordNeedsModelEvidence(t *testing.T) {
	r := MustDefault()
	hp := &model.Printer{Model: "HP LaserJet Pro M404dn", SysObjectID: "1.3.6.1.4.1.11.2.3.9.1", Hostname: "toshiba-office", Description: "pantum room printer"} // Description 相当于 IPP printer-info
	if got := r.Match(hp); got == nil || got.ID != "hp" {
		t.Fatalf("主机名/描述不应推翻企业号：%v", got)
	}
	oem := &model.Printer{Model: "TOSHIBA e-STUDIO305CS", SysObjectID: "1.3.6.1.4.1.641.2.71107164"}
	if got := r.Match(oem); got == nil || got.ID != "toshiba" {
		t.Fatalf("型号写明的贴牌品牌应优先：%v", got)
	}
	// 没有企业号时，描述和主机名里的关键词仍然可以识别
	noOID := &model.Printer{Hostname: "pantum-p3301"}
	if got := r.Match(noOID); got == nil || got.ID != "pantum" {
		t.Fatalf("没有企业号时按主机名识别：%v", got)
	}
}

// 经 snmp.Parse 的完整路径：没有 hrDeviceDescr 时型号取自只读的 sysDescr（固件给出），
// 仍可识别贴牌品牌；管理员可写的 sysName 不能推翻企业号。
func TestPriorityViaSNMPParse(t *testing.T) {
	r := MustDefault()
	oem := snmp.Vars{
		snmp.OIDSysDescr:    []byte("TOSHIBA e-STUDIO305CS version NH63.GM.N639"),
		snmp.OIDSysObjectID: "1.3.6.1.4.1.641.2.71107164",
		snmp.OIDSysName:     []byte("hp-office"),
	}
	if got := r.Match(snmp.Parse(oem)); got == nil || got.ID != "toshiba" {
		t.Fatalf("sysDescr 写明的贴牌品牌应优先：%v", got)
	}
	named := snmp.Vars{
		snmp.OIDSysDescr:    []byte("HP ETHERNET MULTI-ENVIRONMENT"),
		snmp.OIDSysObjectID: "1.3.6.1.4.1.11.2.3.9.1",
		snmp.OIDSysName:     []byte("toshiba-office"),
	}
	if got := r.Match(snmp.Parse(named)); got == nil || got.ID != "hp" {
		t.Fatalf("sysName 不应推翻企业号：%v", got)
	}
}
