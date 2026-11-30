package collector

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/profile"
)

func sup(name, typ, color string, pct int) model.Supply {
	return model.Supply{Name: name, Type: typ, Color: color, Percent: pct, Level: pct, Capacity: 100}
}

// SNMP 中硒鼓有数值、墨粉未知时，仍应查询 IPP 并只替换未知的墨粉。
func TestCombinePerSupply(t *testing.T) {
	sn := &model.Printer{Supplies: []model.Supply{
		sup("Toner", "toner", "black", -1),
		sup("Drum", "opc", "", 80),
	}}
	if !NeedIPP(sn.Supplies) {
		t.Fatal("墨粉未知时应需要 IPP")
	}
	ip := &model.Printer{Supplies: []model.Supply{sup("Black toner", "tonerCartridge", "black", 35)}}
	out := Combine(sn, ip, false)
	if len(out.Supplies) != 2 || out.Supplies[0].Percent != 35 || out.Supplies[1].Percent != 80 {
		t.Errorf("合并结果 = %+v", out.Supplies)
	}
	if out.Supplies[0].Name != "Toner" {
		t.Error("应保留 SNMP 的耗材名称")
	}
}

func TestCombinePreferIPP(t *testing.T) {
	sn := &model.Printer{Supplies: []model.Supply{sup("Black", "ink", "black", 90), sup("Cyan", "ink", "cyan", 50)}}
	ip := &model.Printer{Supplies: []model.Supply{sup("Black ink", "ink", "black", 20)}}
	out := Combine(sn, ip, false)
	if out.Supplies[0].Percent != 90 {
		t.Error("不偏好 IPP 时应保留 SNMP 的已知数值")
	}
	sn = &model.Printer{Supplies: []model.Supply{sup("Black", "ink", "black", 90), sup("Cyan", "ink", "cyan", 50)}}
	out = Combine(sn, ip, true)
	if out.Supplies[0].Percent != 20 || out.Supplies[1].Percent != 50 {
		t.Errorf("偏好 IPP 时应用 IPP 数值、缺失的保留 SNMP：%+v", out.Supplies)
	}
}

func TestCombineNoSNMPSupplies(t *testing.T) {
	sn := &model.Printer{Model: "X"}
	ip := &model.Printer{Model: "Y", Supplies: []model.Supply{sup("Black", "ink", "black", 20)}}
	out := Combine(sn, ip, false)
	if out.Model != "X" || len(out.Supplies) != 1 {
		t.Errorf("结果 = %+v", out)
	}
	if Combine(nil, ip, false) != ip || Combine(sn, nil, false) != sn {
		t.Error("一侧为 nil 时应返回另一侧")
	}
}

func TestNeedIPP(t *testing.T) {
	if !NeedIPP(nil) {
		t.Error("没有耗材时需要 IPP")
	}
	if NeedIPP([]model.Supply{sup("Black", "toner", "black", 50), sup("Waste", "wasteToner", "", -1)}) {
		t.Error("只有非主要耗材未知时不需要 IPP")
	}
}

// B3：同色的硒鼓不能把余量填给墨粉。
func TestMergeTypeCompatible(t *testing.T) {
	sn := []model.Supply{sup("Black Toner", "toner", "black", -1), sup("Cyan Toner", "toner", "cyan", 50)}
	ip := []model.Supply{sup("Black Drum", "opc", "black", 80), sup("Black Toner", "tonerCartridge", "black", 10)}
	out := mergeSupplies(sn, ip, false)
	if out[0].Percent != 10 {
		t.Errorf("墨粉应为 10%%，得到 %d", out[0].Percent)
	}
}

// 同色同类候选不止一个时不猜。
func TestMergeAmbiguous(t *testing.T) {
	sn := []model.Supply{sup("Black", "ink", "black", -1), sup("Cyan", "ink", "cyan", 50)}
	ip := []model.Supply{sup("Photo Black", "ink", "black", 70), sup("Matte Black", "ink", "black", 20)}
	if out := mergeSupplies(sn, ip, false); out[0].Percent != -1 {
		t.Errorf("有歧义时应保持未知，得到 %d", out[0].Percent)
	}
}

// B4：SNMP 只读到黑色时，IPP 的其他颜色要保留。
func TestMergeKeepsUnmatchedIPP(t *testing.T) {
	sn := []model.Supply{sup("Black", "inkCartridge", "black", -1)}
	ip := []model.Supply{
		sup("Black", "inkCartridge", "black", 40), sup("Cyan", "inkCartridge", "cyan", 30),
		sup("Magenta", "inkCartridge", "magenta", 20), sup("Yellow", "inkCartridge", "yellow", 10),
	}
	out := mergeSupplies(sn, ip, false)
	if len(out) != 4 || out[0].Percent != 40 {
		t.Errorf("结果 = %+v", out)
	}
}

// B5：类型为 unknown 的有色耗材也算主要耗材；三色墨盒在偏好 IPP 时也能替换。
func TestMergeUnknownTypeAndMulti(t *testing.T) {
	if !NeedIPP([]model.Supply{sup("Black", "unknown", "black", -1)}) {
		t.Error("unknown 类型的黑色耗材余量未知时应需要 IPP")
	}
	sn := []model.Supply{sup("Black", "ink", "black", 50), sup("Tri-color", "inkCartridge", "multi", 90)}
	ip := []model.Supply{sup("Black", "ink", "black", 45), sup("Tri-color", "inkCartridge", "multi", 30)}
	out := mergeSupplies(sn, ip, true)
	if out[1].Percent != 30 {
		t.Errorf("三色墨盒应为 30%%，得到 %d", out[1].Percent)
	}
}

// 黑白机：SNMP 的耗材名不带颜色，两边都只有一个主要耗材时直接配对。
func TestMergeMono(t *testing.T) {
	sn := []model.Supply{sup("Toner", "toner", "", -1), sup("Drum", "opc", "", 70)}
	ip := []model.Supply{sup("Black Toner", "tonerCartridge", "black", 25)}
	out := mergeSupplies(sn, ip, false)
	if out[0].Percent != 25 || out[0].Color != "black" || len(out) != 2 {
		t.Errorf("结果 = %+v", out)
	}
}

func testRegistry(t *testing.T, yaml string) *profile.Registry {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.yaml"), []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := profile.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// B6：品牌规则给无色 “Toner” 指定颜色后，应能和 IPP 的黑色墨粉合并。
func TestProfileBeforeMerge(t *testing.T) {
	reg := testRegistry(t, `id: acme
vendor: Acme
match: { keywords: [acme] }
supplies:
  - { match: '^Toner$', color: black, type: toner }
`)
	sn := &model.Printer{Model: "Acme P1", Supplies: []model.Supply{
		sup("Toner", "", "", -1), sup("Cyan", "toner", "cyan", 50),
	}}
	reg.Apply(sn)
	if !NeedIPP(sn.Supplies) {
		t.Fatal("应需要 IPP")
	}
	ip := &model.Printer{Supplies: []model.Supply{sup("Black", "tonerCartridge", "black", 33), sup("Cyan", "tonerCartridge", "cyan", 40)}}
	reg.Apply(ip)
	out := Combine(sn, ip, PreferIPP(reg, sn, ip))
	if out.Supplies[0].Percent != 33 || out.Supplies[1].Percent != 50 {
		t.Errorf("结果 = %+v", out.Supplies)
	}
}

// B8：偏好规则以 SNMP 命中的品牌为准，SNMP 没命中时才看 IPP。
func TestPreferIPPRule(t *testing.T) {
	reg := profile.MustDefault()
	epsonIPP := &model.Printer{Vendor: "EPSON", Model: "L6270 Series"}
	if !PreferIPP(reg, &model.Printer{Model: "Unknown Box"}, epsonIPP) {
		t.Error("SNMP 未识别品牌时应采用 IPP 识别的 Epson 偏好")
	}
	if PreferIPP(reg, &model.Printer{Model: "HP LaserJet M404"}, epsonIPP) {
		t.Error("SNMP 已识别为 HP 时不应被 IPP 的身份覆盖")
	}
}

// C2：两个 SNMP 黑色墨水对一个 IPP 黑色墨水时，与顺序无关地保持未知。
func TestMergeReverseAmbiguity(t *testing.T) {
	ip := []model.Supply{sup("Black", "ink", "black", 20), sup("Cyan", "ink", "cyan", 30)}
	for _, sn := range [][]model.Supply{
		{sup("Photo Black", "ink", "black", -1), sup("Matte Black", "ink", "black", -1)},
		{sup("Matte Black", "ink", "black", -1), sup("Photo Black", "ink", "black", -1)},
		{sup("Photo Black", "ink", "black", 60), sup("Matte Black", "ink", "black", -1)},
	} {
		out := mergeSupplies(sn, ip, false)
		if out[1].Percent != -1 {
			t.Errorf("有歧义时应保持未知：%+v", out)
		}
		for _, s := range out {
			if s.Color == "cyan" && s.Percent != 30 {
				t.Errorf("无歧义的青色应追加：%+v", out)
			}
		}
	}
}

// 单耗材配对时颜色必须一致（或一方未标明）。
func TestMergeSingleColorMismatch(t *testing.T) {
	sn := []model.Supply{sup("Black", "ink", "black", -1)}
	ip := []model.Supply{sup("Cyan", "ink", "cyan", 30)}
	out := mergeSupplies(sn, ip, false)
	if len(out) != 2 || out[0].Percent != -1 || out[1].Color != "cyan" || out[1].Percent != 30 {
		t.Errorf("结果 = %+v", out)
	}
}

// apply → merge → apply 后，原始告警不能混入翻译后的文本。
func TestApplyMergeApplyAlerts(t *testing.T) {
	reg := testRegistry(t, "id: acme\nvendor: Acme\nmatch: { keywords: [acme] }\nalerts:\n  - { match: 'foo', text: 'foo!' }\n")
	base := &model.Printer{Model: "Acme P1"}
	reg.Apply(base)
	extra := &model.Printer{Model: "Acme P1", Alerts: []string{"foo"}}
	reg.Apply(extra)
	out := Merge(base, extra)
	reg.Apply(out)
	if len(out.RawAlerts) != 1 || out.RawAlerts[0] != "foo" {
		t.Errorf("原始告警 = %q", out.RawAlerts)
	}
	if len(out.Alerts) != 1 || out.Alerts[0] != "foo!" {
		t.Errorf("告警 = %q", out.Alerts)
	}
}

// SNMP 阶段要给 IPP 预留时间。
func TestSNMPStageReservesIPP(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	o := DefaultOptions()
	o.IPPTimeout = 3 * time.Second
	sctx, scancel := SNMPStage(ctx, o)
	defer scancel()
	d1, _ := ctx.Deadline()
	d2, _ := sctx.Deadline()
	if gap := d1.Sub(d2); gap < 5900*time.Millisecond || gap > 6100*time.Millisecond {
		t.Errorf("预留 %s，期望约 6s", gap)
	}
	o.DisableIPP = true
	sctx2, c2 := SNMPStage(ctx, o)
	defer c2()
	if d3, _ := sctx2.Deadline(); !d3.Equal(d1) {
		t.Errorf("禁用 IPP 时不应缩短时限")
	}
}

// 取消时，Collect 返回的错误要保留 context.Canceled，命令行据此返回 130。
func TestCollectKeepsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	o := DefaultOptions()
	o.SNMP.Port = 1 // 不会被真正访问
	_, err := Collect(ctx, "127.0.0.1", o)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
}
