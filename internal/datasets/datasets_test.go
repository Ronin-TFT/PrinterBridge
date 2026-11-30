// Package datasets 用真实打印机的 SNMP 录制数据做回归测试。
//
// 数据来源：
//   - testdata/snmprec/：本项目自带的录制数据，总是参与测试；
//   - testdata/external/librenms/：LibreNMS 公开的测试数据（GPL-3.0，不入库），
//     运行 scripts/fetch-datasets.sh 下载后自动参与测试；没有下载时跳过。
//
// 每个文件按实时采集相同的离线步骤解析（标准 MIB → 品牌私有 OID → 品牌规则 → 通用规则），
// 结果摘要与 testdata/datasets/golden.json 比较。修改解析或品牌规则后，确认差异符合预期，
// 再用 PB_UPDATE_GOLDEN=1 go test ./internal/datasets/ 更新。
package datasets

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"unicode"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/snmp"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/profile"
)

const (
	goldenPath  = "../../testdata/datasets/golden.json"
	builtinDir  = "../../testdata/snmprec"
	externalDir = "../../testdata/external/librenms"
	lockPath    = "../../testdata/datasets/librenms.lock"
)

// Supply 是耗材的比较摘要。
type Supply struct {
	Name    string `json:"name"`
	Color   string `json:"color,omitempty"`
	Type    string `json:"type,omitempty"`
	Percent int    `json:"percent"`
	Note    string `json:"note,omitempty"`
}

// Summary 是一台打印机解析结果中需要稳定不变的部分。
type Summary struct {
	IsPrinter bool     `json:"is_printer"`
	Profile   string   `json:"profile,omitempty"`
	Model     string   `json:"model,omitempty"`
	HasSerial bool     `json:"has_serial,omitempty"`
	PageCount int64    `json:"page_count,omitempty"`
	Status    string   `json:"status,omitempty"`
	Alerts    []string `json:"alerts,omitempty"`
	Supplies  []Supply `json:"supplies,omitempty"`
}

// wantProfile 是人工确认过的品牌识别结果（不随 golden 自动更新）。
// 键是文件名（不含扩展名）；空字符串表示不应命中任何品牌规则。
var wantProfile = map[string]string{
	// 自带数据
	"pantum-mono":    "pantum",
	"hp-color-laser": "hp",
	// LibreNMS
	"brother":                 "brother",
	"brother_hl5370dw":        "brother",
	"canonprinter_d1180":      "canon",
	"canonprinter_ir-adv":     "canon",
	"canonprinter_lbp":        "canon",
	"canonprinter_mf":         "canon",
	"canonprinter_tm":         "canon",
	"dell-laser":              "dell",
	"dell-laser_color":        "dell",
	"dell-laser_mfp":          "dell",
	"dell-laser_s5830dn":      "dell",
	"developprinter":          "konica-minolta", // Develop 是柯尼卡美能达旗下品牌
	"epson":                   "epson",
	"fujifilmprinter_c7580":   "fujifilm",
	"fujifilmprinter_c810":    "fujifilm",
	"jetdirect":               "hp",
	"jetdirect_1":             "kyocera", // 京瓷机器外接 HP JetDirect 打印服务器，sysObjectID 是京瓷
	"jetdirect_2":             "hp",
	"jetdirect_context":       "hp",
	"jetdirect_m130nw":        "hp",
	"jetdirect_m252dw":        "hp",
	"jetdirect_m480":          "hp",
	"jetdirect_m880":          "hp",
	"konica":                  "konica-minolta",
	"konica_2":                "konica-minolta",
	"konica_c250i":            "konica-minolta",
	"kyocera":                 "kyocera",
	"lexmarkprinter":          "lexmark",
	"okilan":                  "oki",
	"ricoh":                   "ricoh",
	"ricoh_aficio":            "ricoh",
	"ricoh_mpc2503":           "ricoh",
	"ricoh_mpc3002":           "ricoh",
	"samsungprinter_c":        "samsung",
	"samsungprinter_clx":      "samsung",
	"samsungprinter_m4080fx":  "samsung",
	"samsungprinter_ml":       "samsung",
	"samsungprinter_s":        "samsung",
	"samsungprinter_scx":      "samsung",
	"sharp":                   "sharp",
	"sharp_mx2614n":           "sharp",
	"sharp_mx3140n":           "sharp",
	"sharp_mxc301w":           "sharp",
	"sharp_mxm266nv":          "sharp",
	"toshiba-tec_estudio2505": "toshiba",
	"toshiba-tec_estudio305":  "toshiba", // Lexmark 代工，sysObjectID 是 Lexmark
	"toshiba-tec_ev4":         "toshiba",
	"toshiba-tec_fv4":         "toshiba",
	"toshiba-tec_sx5t":        "toshiba",
	"tsc":                     "tsc",
	"utax":                    "kyocera", // UTAX 是京瓷旗下品牌
	"xerox":                   "xerox",
	"xerox_apeosport":         "fujifilm", // 原富士施乐
	"xerox_color":             "xerox",
	"xerox_docuprint":         "fujifilm",
	"xerox_phaser":            "xerox",
	"xerox_workcentre":        "xerox",
	"zebra":                   "zebra",
	"zebra_1":                 "zebra",
}

func summarize(reg *profile.Registry, v snmp.Vars) Summary {
	// 与 printerbridge parse 和实时采集使用同一套步骤
	p := snmp.Parse(v)
	collector.ApplyExtraVars(reg.Match(p), v, p)
	reg.Apply(p)
	return summarizePrinter(snmp.IsPrinter(v), p)
}

func summarizePrinter(isPrinter bool, p *model.Printer) Summary {
	s := Summary{
		IsPrinter: isPrinter,
		Profile:   p.Profile,
		Model:     p.Model,
		HasSerial: p.Serial != "",
		PageCount: p.PageCount,
		Alerts:    p.Alerts,
	}
	if p.Status != model.StatusUnknown {
		s.Status = string(p.Status)
	}
	for _, x := range p.Supplies {
		s.Supplies = append(s.Supplies, Supply{Name: x.Name, Color: x.Color, Type: x.Type, Percent: x.Percent, Note: x.Note})
	}
	return s
}

func files(t *testing.T) (map[string]string, bool) {
	t.Helper()
	out := map[string]string{}
	add := func(dir string) bool {
		m, _ := filepath.Glob(filepath.Join(dir, "*.snmprec"))
		for _, f := range m {
			out[strings.TrimSuffix(filepath.Base(f), ".snmprec")] = f
		}
		return len(m) > 0
	}
	if !add(builtinDir) {
		t.Fatal("缺少自带的录制数据 testdata/snmprec")
	}
	return out, addLocked(t, out)
}

// addLocked 只加入与 librenms.lock 中 SHA-256 一致的外部数据；不一致说明文件损坏或被改动，测试失败。
func addLocked(t *testing.T, out map[string]string) bool {
	t.Helper()
	lock, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(string(lock), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || strings.HasPrefix(f[0], "#") || f[0] == "commit" {
			continue
		}
		path := filepath.Join(externalDir, f[1])
		b, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != f[0] {
			t.Errorf("%s 与 librenms.lock 中的 SHA-256 不一致，请重新运行 scripts/fetch-datasets.sh", path)
			continue
		}
		out[strings.TrimSuffix(f[1], ".snmprec")] = path
		found = true
	}
	return found
}

func load(t *testing.T, path string) snmp.Vars {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	v, err := snmp.ReadSnmprec(f)
	if err != nil {
		t.Fatalf("%s：%v", path, err)
	}
	return v
}

func TestDatasets(t *testing.T) {
	reg := profile.MustDefault()
	all, external := files(t)
	if !external {
		t.Log("没有下载公开数据集，只测试自带数据；运行 scripts/fetch-datasets.sh 后可覆盖更多机型")
	}

	got := map[string]Summary{}
	names := make([]string, 0, len(all))
	for n := range all {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		s := summarize(reg, load(t, all[n]))
		got[n] = s
		checkInvariants(t, n, s)
		if want, ok := wantProfile[n]; !ok {
			t.Errorf("%s：没有人工确认的品牌，请在 wantProfile 中补充", n)
		} else if s.Profile != want {
			t.Errorf("%s：品牌识别为 %q，应为 %q", n, s.Profile, want)
		}
	}

	golden := map[string]Summary{}
	if b, err := os.ReadFile(goldenPath); err == nil {
		if err := json.Unmarshal(b, &golden); err != nil {
			t.Fatalf("golden.json 格式错误：%v", err)
		}
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}

	if os.Getenv("PB_UPDATE_GOLDEN") == "1" {
		// 只更新本次实际测试到的文件，未下载的数据集保留原记录
		for n, s := range got {
			golden[n] = s
		}
		b, err := json.MarshalIndent(golden, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goldenPath, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("已更新 %s（%d 个文件）", goldenPath, len(got))
		return
	}

	for _, n := range names {
		want, ok := golden[n]
		if !ok {
			t.Errorf("%s：golden.json 中没有记录，确认解析结果后用 PB_UPDATE_GOLDEN=1 更新", n)
			continue
		}
		if g := got[n]; !reflect.DeepEqual(g, want) {
			gb, _ := json.MarshalIndent(g, "", "  ")
			wb, _ := json.MarshalIndent(want, "", "  ")
			t.Errorf("%s：解析结果与 golden 不同\n实际：%s\n期望：%s", n, gb, wb)
		}
	}
}

// checkInvariants 检查不依赖具体机型的约束。
func checkInvariants(t *testing.T, name string, s Summary) {
	t.Helper()
	for _, x := range s.Supplies {
		if x.Percent < -1 || x.Percent > 100 {
			t.Errorf("%s：耗材 %q 百分比越界：%d", name, x.Name, x.Percent)
		}
		if strings.TrimSpace(x.Name) != x.Name || strings.Contains(x.Name, "  ") {
			t.Errorf("%s：耗材名多余空白：%q", name, x.Name)
		}
		for _, r := range x.Name {
			if unicode.IsControl(r) || r == unicode.ReplacementChar {
				t.Errorf("%s：耗材名含不可显示字符：%q", name, x.Name)
				break
			}
		}
	}
	if s.PageCount < 0 {
		t.Errorf("%s：页数为负：%d", name, s.PageCount)
	}
}

// TestBrandCoverage 统计每个品牌规则被多少份真实数据覆盖，供维护者参考（-v 查看）。
func TestBrandCoverage(t *testing.T) {
	reg := profile.MustDefault()
	all, _ := files(t)
	count := map[string]int{}
	for _, f := range all {
		count[summarize(reg, load(t, f)).Profile]++
	}
	var none []string
	for _, p := range reg.Profiles() {
		if p.Kind == "brand" && count[p.ID] == 0 {
			none = append(none, p.ID)
		}
	}
	sort.Strings(none)
	t.Logf("没有真实数据覆盖的品牌规则：%s", strings.Join(none, "、"))
}
