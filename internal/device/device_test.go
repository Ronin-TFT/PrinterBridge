package device

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/profile"
	"github.com/Ronin-TFT/PrinterBridge/internal/redact"
)

const root = "../../testdata/devices"

var dirName = regexp.MustCompile(`^_?[a-z0-9]+(-[a-z0-9]+)*$`)

// TestDevices 核对 testdata/devices/ 下的每一份设备数据。加一个机型只要加一个目录。
func TestDevices(t *testing.T) {
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	reg := profile.MustDefault()
	n := 0
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		n++
		t.Run(ent.Name(), func(t *testing.T) {
			dir := filepath.Join(root, ent.Name())
			d, err := Load(dir)
			if err != nil {
				t.Fatal(err)
			}
			if !dirName.MatchString(ent.Name()) || new(redact.Scrubber).Text(ent.Name()) != ent.Name() {
				t.Errorf("目录名只能用小写字母、数字和连字符，且不含标识")
			}
			files, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range files {
				switch f.Name() {
				case SNMPFile, IPPFile, ExpectedFile:
				default:
					t.Errorf("不应有文件 %s（recognized.json 等不入库）", f.Name())
				}
			}
			for _, x := range d.Unredacted() {
				t.Errorf("还有没脱敏的内容：%s", x)
			}
			if id := d.Expected.Profile; id != "" && reg.Get(id) == nil {
				t.Errorf("没有品牌规则 %q", id)
			}
			for _, msg := range Check(reg, d.Parse(reg), d.Expected) {
				t.Error(msg)
			}
		})
	}
	if n == 0 {
		t.Fatal("testdata/devices 没有任何数据")
	}
}

func TestParseExpected(t *testing.T) {
	ok := "schema: 1\nsource: device\nvendor: X\nmodel: Y\nverified: false\n"
	if _, err := ParseExpected([]byte(ok)); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]string{
		"拼错字段":          ok + "pagecount: 1\n",
		"schema":        strings.Replace(ok, "schema: 1", "schema: 2", 1),
		"source":        strings.Replace(ok, "device", "web", 1),
		"没有型号":          strings.Replace(ok, "model: Y", "model: ''", 1),
		"类型":            ok + "technology: magic\n",
		"颜色":            ok + "supplies: [{color: pink, percent: 1}]\n",
		"耗材类型":          ok + "supplies: [{color: black, type: 192.168.1.20, percent: 1}]\n",
		"越界":            ok + "supplies: [{color: black, percent: 101}]\n",
		"重复":            ok + "supplies: [{color: black, percent: 1}, {color: black, percent: 2}]\n",
		"known_gaps":    ok + "known_gaps: [other]\n",
		"负页数":           ok + "page_count: -1\n",
		"verified 缺规则":  strings.Replace(ok, "verified: false", "verified: true", 1),
		"verified 还有问题": strings.Replace(ok, "verified: false", "verified: true\nprofile: hp\nknown_gaps: [supplies]", 1),
		"多个文档":          ok + "---\nschema: 1\n",
	} {
		if _, err := ParseExpected([]byte(bad)); err == nil {
			t.Errorf("%s：应报错", name)
		}
	}
}

func TestCheck(t *testing.T) {
	reg := profile.MustDefault()
	pages := int64(1000)
	p := &model.Printer{Profile: "pantum", PageCount: 1005, Supplies: []model.Supply{
		{Color: "black", Type: "opc", Percent: 90},
		{Color: "black", Type: "toner", Percent: 62},
	}}
	e := Expected{Profile: "pantum", PageCount: &pages, Supplies: []Supply{{Color: "black", Percent: 60}}}
	if got := Check(reg, p, e); len(got) != 0 {
		t.Fatalf("应全部符合：%v", got)
	}
	// 鼓的 90% 不能冒充墨粉
	e.Supplies[0].Percent = 90
	if got := Check(reg, p, e); len(got) != 1 {
		t.Fatalf("应有一处不符：%v", got)
	}
	e.KnownGaps = []string{GapSupplies}
	if got := Check(reg, p, e); len(got) != 0 {
		t.Fatalf("已知问题不算失败：%v", got)
	}
	e.Supplies[0].Percent = 60
	if got := Check(reg, p, e); len(got) != 1 || !strings.Contains(got[0], "known_gaps") {
		t.Fatalf("修好后应要求删掉 known_gaps：%v", got)
	}
	e.KnownGaps = nil
	e.Supplies[0] = Supply{Color: "black", Type: "opc", Percent: 90}
	p.PageCount, p.Profile = 2000, "hp"
	if got := Check(reg, p, e); len(got) != 2 {
		t.Fatalf("品牌和页数都应不符：%v", got)
	}
	p = &model.Printer{Vendor: "Pantum", VendorZH: "奔图"}
	for v, want := range map[string]int{"pantum": 0, "奔图": 0, "奔图 Pantum": 0, "Canon": 1} {
		if got := Check(reg, p, Expected{Vendor: v}); len(got) != want {
			t.Errorf("品牌 %q：%v", v, got)
		}
	}
	p = &model.Printer{Profile: "hp", Vendor: "HP", VendorZH: "惠普"}
	for v, want := range map[string]int{"Hewlett-Packard": 0, "惠普": 0, "Canon": 1} {
		if got := Check(reg, p, Expected{Vendor: v}); len(got) != want {
			t.Errorf("品牌 %q：%v", v, got)
		}
	}
	// 型号一方包含另一方即可；完全不同算不符
	p = &model.Printer{Model: "Pantum P3300DN Series"}
	for m, want := range map[string]int{"P3300DN": 0, "奔图 P3300DN": 0, "M404": 1, "奔图": 0} {
		if got := Check(reg, p, Expected{Model: m}); len(got) != want {
			t.Errorf("型号 %q：%v", m, got)
		}
	}
	// 未知余量（-1）不能当作 0%
	p = &model.Printer{Supplies: []model.Supply{{Color: "black", Type: "toner", Percent: -1}}}
	if got := Check(reg, p, Expected{Supplies: []Supply{{Color: "black", Percent: 0}}}); len(got) != 1 {
		t.Fatalf("未知不等于 0%%：%v", got)
	}
}

func TestUnredacted(t *testing.T) {
	dir := t.TempDir()
	w := func(name, s string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w(ExpectedFile, "schema: 1\nsource: device\nvendor: X\nmodel: Y\nverified: false\n")
	w(SNMPFile, "1.3.6.1.2.1.1.5.0|4|REDACTED\n1.3.6.1.2.1.1.1.0|4|host at 192.168.1.5\n")
	d, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := d.Unredacted(); len(got) != 1 {
		t.Fatalf("应指出 IP 没有脱敏：%v", got)
	}
	for _, bad := range []string{
		"1.3.6.1.2.1.43.1|64|192.168.1.20",
		"1.3.6.1.2.1.43.1|9|secret",
		"# from 192.168.1.20",
		"1.3.6.1.2.1.43.1|4x|001122334455",
		"1.3.6.1.2.1.43.1|4|a\n1.3.6.1.2.1.43.1|4|b",
		"1.3.6.1.2.1.43.1|6|Office",
		"1.3.6.1.2.1.43.1|5|Office",
	} {
		w(SNMPFile, "1.3.6.1.2.1.1.5.0|4|REDACTED\n"+bad+"\n")
		if d, err = Load(dir); err != nil {
			t.Fatal(err)
		}
		if len(d.Unredacted()) == 0 {
			t.Errorf("没有发现：%s", bad)
		}
	}
	w(ExpectedFile, "schema: 1\nsource: device\nvendor: X\nmodel: Y\nverified: false\nnotes: at 192.168.1.20\n")
	w(SNMPFile, "1.3.6.1.2.1.1.5.0|4|REDACTED\n")
	if d, err = Load(dir); err != nil {
		t.Fatal(err)
	}
	if got := d.Unredacted(); len(got) != 2 {
		t.Errorf("notes 里的 IP 没有发现：%v", got)
	}
	for _, extra := range []string{"# Contact Alice at 192.168.1.20\n", "notes: \"\\x31\\x39\\x32.168.1.20\"\n"} {
		w(ExpectedFile, "schema: 1\nsource: device\nvendor: X\nmodel: Y\nverified: false\n"+extra)
		if d, err = Load(dir); err != nil {
			t.Fatal(err)
		}
		if got := d.Unredacted(); len(got) != 1 {
			t.Errorf("没有发现 %q：%v", extra, got)
		}
	}
	w(ExpectedFile, "schema: 1\nsource: device\nvendor: X\nmodel: Y\nverified: false\n")
	w(SNMPFile, "1.3.6.1.2.1.1.5.0|4|REDACTED\n1.3.6.1.2.1.1.1.0|4|host at 0.0.0.0\n")
	w(IPPFile, `{"printer-name":[{"Tag":66,"Int":0,"Str":"Office","Valid":true}]}`)
	if d, err = Load(dir); err != nil {
		t.Fatal(err)
	}
	if got := d.Unredacted(); len(got) != 1 || !strings.Contains(got[0], "printer-name") {
		t.Fatalf("应指出 printer-name 不能导出：%v", got)
	}
}
