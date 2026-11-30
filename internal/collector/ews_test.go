package collector

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ews"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/profile"
)

func reading(name, color, typ string, pct int, slot string) ews.Reading {
	s := model.Supply{Name: name, RawName: name, Color: color, Type: typ, Level: pct, Unit: model.UnitPercent, Source: model.SourceEWS, Scope: "ews:x"}
	s.ComputePercent()
	return ews.Reading{Supply: s, Slot: slot}
}

func unknown(name, color, typ string) model.Supply {
	s := model.Supply{Name: name, RawName: name, Color: color, Type: typ, Level: model.LevelUnknown, Source: model.SourceSNMP, Scope: model.ScopeSNMP}
	s.ComputePercent()
	return s
}

func TestFillFromEWS(t *testing.T) {
	// 按颜色 + 类型唯一匹配，只填未知的余量；名称和清单范围不变
	p := &model.Printer{Supplies: []model.Supply{unknown("Black Ink", "black", "ink"), {Name: "Cyan", Color: "cyan", Type: "ink", Percent: 70, Level: 70, Unit: model.UnitPercent}}}
	n, d := FillFromEWS(p, []ews.Reading{reading("K", "black", "ink", 60, ""), reading("C", "cyan", "ink", 10, "")})
	if n != 1 || d != 0 || p.Supplies[0].Percent != 60 || p.Supplies[0].Source != model.SourceEWS || p.Supplies[0].Name != "Black Ink" || p.Supplies[0].Scope != model.ScopeSNMP {
		t.Fatalf("补齐黑色：%d %+v", n, p.Supplies[0])
	}
	if p.Supplies[1].Percent != 70 {
		t.Fatalf("已知余量不应被覆盖：%+v", p.Supplies[1])
	}

	// 没有对应项的读数作为新耗材加入
	p = &model.Printer{Supplies: []model.Supply{unknown("Black Ink", "black", "ink")}}
	if n, _ := FillFromEWS(p, []ews.Reading{reading("Tri-color", "multi", "ink", 15, "")}); n != 1 || len(p.Supplies) != 2 || p.Supplies[1].Scope != "ews:x" {
		t.Fatalf("加入新耗材：%d %+v", n, p.Supplies)
	}

	// 两个已有候选（颜色未知的主要耗材都兼容）：有歧义，丢弃
	p = &model.Printer{Supplies: []model.Supply{unknown("Cartridge 1", "", "ink"), unknown("Cartridge 2", "", "ink")}}
	if n, _ := FillFromEWS(p, []ews.Reading{reading("K", "black", "ink", 60, "")}); n != 0 || len(p.Supplies) != 2 || p.Supplies[0].Percent >= 0 {
		t.Fatalf("多个候选应丢弃：%d %+v", n, p.Supplies)
	}

	// 两个读数颜色类型相同：丢弃，不重复加入
	p = &model.Printer{}
	if n, _ := FillFromEWS(p, []ews.Reading{reading("K1", "black", "ink", 60, ""), reading("K2", "black", "ink", 50, "")}); n != 0 || len(p.Supplies) != 0 {
		t.Fatalf("重复读数应丢弃：%d %+v", n, p.Supplies)
	}

	// 两个读数指向同一个已有耗材（颜色不同但已有耗材颜色未知）：丢弃
	p = &model.Printer{Supplies: []model.Supply{unknown("Toner", "", "toner")}}
	if n, _ := FillFromEWS(p, []ews.Reading{reading("K", "black", "toner", 60, ""), reading("C", "cyan", "toner", 50, "")}); n != 0 || p.Supplies[0].Percent >= 0 {
		t.Fatalf("多个读数指向同一项应丢弃：%d %+v", n, p.Supplies)
	}

	// 颜色相同、类型兼容（一个未知）的两个读数：可能是同一个耗材，丢弃而不是重复加入，并报告丢弃
	p = &model.Printer{}
	if n, d := FillFromEWS(p, []ews.Reading{reading("K", "black", "ink", 60, ""), reading("K?", "black", "", 50, "")}); n != 0 || d != 2 || len(p.Supplies) != 0 {
		t.Fatalf("兼容的重复读数应丢弃：%d %d %+v", n, d, p.Supplies)
	}

	// 明确的 slot 映射；找不到时丢弃，不加入
	p = &model.Printer{Supplies: []model.Supply{unknown("Toner Cartridge HP 26A", "", "toner")}}
	if n, _ := FillFromEWS(p, []ews.Reading{reading("x", "black", "toner", 33, "toner cartridge hp 26a"), reading("y", "cyan", "toner", 1, "Nope")}); n != 1 || p.Supplies[0].Percent != 33 || len(p.Supplies) != 1 {
		t.Fatalf("slot 映射：%d %+v", n, p.Supplies)
	}
}

func TestSanitizeError(t *testing.T) {
	got := SanitizeError(`Get "http://user:pw@10.0.0.5:80/a/b?token=x#f": EOF ` + strings.Repeat("长", 400))
	if strings.Contains(got, "pw") || strings.Contains(got, "token") || !strings.Contains(got, "http://10.0.0.5:80/a/b") || len([]rune(got)) > 301 {
		t.Fatalf("%s", got)
	}
}

// ippUnknownServer 在任意路径上返回型号和余量未知的墨盒。
func ippUnknownServer(t *testing.T, makeModel string) *httptest.Server {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req bytes.Buffer
		_, _ = req.ReadFrom(r.Body)
		b := req.Bytes()
		if len(b) < 8 {
			http.Error(w, "bad", 400)
			return
		}
		reqID := uint32(b[4])<<24 | uint32(b[5])<<16 | uint32(b[6])<<8 | uint32(b[7])
		var e ipp.Encoder
		e.Header(ipp.StatusOK, reqID)
		e.Group(ipp.TagOperation)
		e.Str(ipp.TagCharset, "attributes-charset", "utf-8")
		e.Group(ipp.TagPrinter)
		e.Str(ipp.TagText, "printer-make-and-model", makeModel)
		e.Int(ipp.TagEnum, "printer-state", 3)
		e.Str(ipp.TagName, "marker-names", "black ink")
		e.Int(ipp.TagInteger, "marker-levels", -2)
		e.Str(ipp.TagName, "marker-colors", "#000000")
		e.Str(ipp.TagKeyword, "marker-types", "ink-cartridge")
		w.Header().Set("Content-Type", "application/ipp")
		_, _ = w.Write(e.Bytes())
	})
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

func portOf(srv *httptest.Server) int {
	u, _ := url.Parse(srv.URL)
	p, _ := strconv.Atoi(u.Port())
	return p
}

const testLEDM = `<?xml version="1.0" encoding="UTF-8"?>
<c:ConsumableConfigDyn xmlns:c="urn:c" xmlns:d="urn:d">
 <c:ConsumableInfo><d:ConsumableTypeEnum>ink</d:ConsumableTypeEnum><d:ConsumableLabelCode>K</d:ConsumableLabelCode>
  <d:ConsumablePercentageLevelRemaining>55</d:ConsumablePercentageLevelRemaining></c:ConsumableInfo>
 <c:ConsumableInfo><d:ConsumableTypeEnum>ink</d:ConsumableTypeEnum><d:ConsumableLabelCode>CMY</d:ConsumableLabelCode>
  <d:ConsumablePercentageLevelRemaining>12</d:ConsumablePercentageLevelRemaining></c:ConsumableInfo>
</c:ConsumableConfigDyn>`

// ewsRegistry 加载内置规则，并用测试目录中的 HP 规则（启用 ews、指向测试服务器端口）覆盖。
func ewsRegistry(t *testing.T, port int, enabled bool) *profile.Registry {
	dir := t.TempDir()
	y := `id: hp
vendor: HP
match:
  keywords: ['hp officejet']
ews:
  enabled: ` + strconv.FormatBool(enabled) + `
  models: '(?i)^HP OfficeJet'
  port: ` + strconv.Itoa(port) + `
  pages:
    - path: /DevMgmt/ConsumableConfigDyn.xml
      format: xml
      supplies:
        - row: //ConsumableInfo
          name: { select: ConsumableLabelCode/text(), map: { K: 'Black Cartridge', CMY: 'Tri-color Cartridge' } }
          color: { select: ConsumableLabelCode/text(), map: { K: black, CMY: multi }, required: true }
          type: { select: ConsumableTypeEnum/text(), map: { ink: ink }, required: true }
          level: ConsumablePercentageLevelRemaining/text()
          level_is_percent: true
`
	if err := os.WriteFile(filepath.Join(dir, "hp.yaml"), []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := profile.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

func TestCollectEWSFallback(t *testing.T) {
	ippSrv := ippUnknownServer(t, "HP OfficeJet Pro 9010")
	var mu sync.Mutex
	hits := 0
	ewsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		if r.URL.Path != "/DevMgmt/ConsumableConfigDyn.xml" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(testLEDM))
	}))
	defer ewsSrv.Close()

	o := queueOpts()
	o.DisableSNMP = true
	o.IPPPort = portOf(ippSrv)
	o.Profiles = ewsRegistry(t, portOf(ewsSrv), true)
	p, err := Collect(context.Background(), "127.0.0.1", o)
	if err != nil {
		t.Fatal(err)
	}
	st := p.Stage(model.SourceEWS)
	if st == nil || st.Outcome != model.OutcomeOK || st.InventoryScope != "ews:hp" {
		t.Fatalf("EWS 阶段：%+v", p.Stages)
	}
	if len(p.Supplies) != 2 || p.Supplies[0].Percent != 55 || p.Supplies[0].Source != model.SourceEWS || p.Supplies[0].Scope != model.ScopeIPP {
		t.Fatalf("黑色应由 EWS 补齐：%+v", p.Supplies)
	}
	if p.Supplies[1].Percent != 12 || p.Supplies[1].Scope != "ews:hp" || !p.HasSource(model.SourceEWS) {
		t.Fatalf("三色应作为 EWS 清单中的新耗材：%+v", p.Supplies)
	}

	// 未启用、型号不匹配、或关闭 EWS 时不访问管理网页
	for name, mod := range map[string]func(*Options){
		"未启用":   func(o *Options) { o.Profiles = ewsRegistry(t, portOf(ewsSrv), false) },
		"关闭":    func(o *Options) { o.DisableEWS = true },
		"型号不匹配": func(o *Options) { o.IPPPort = portOf(ippUnknownServer(t, "HP LaserJet M404")) },
	} {
		mu.Lock()
		hits = 0
		mu.Unlock()
		o2 := o
		mod(&o2)
		p, err := Collect(context.Background(), "127.0.0.1", o2)
		mu.Lock()
		h := hits
		mu.Unlock()
		if err != nil || h != 0 || p.Stage(model.SourceEWS) != nil {
			t.Errorf("%s：不应读取管理网页（%d 次）%v", name, h, err)
		}
	}
}

// 管理网页失败只记录在 EWS 阶段，不影响其他数据。
func TestCollectEWSFailureIsOptional(t *testing.T) {
	ippSrv := ippUnknownServer(t, "HP OfficeJet Pro 9010")
	ewsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("<a>", 100)))
	}))
	defer ewsSrv.Close()
	o := queueOpts()
	o.DisableSNMP = true
	o.IPPPort = portOf(ippSrv)
	o.Profiles = ewsRegistry(t, portOf(ewsSrv), true)
	p, err := Collect(context.Background(), "127.0.0.1", o)
	if err != nil {
		t.Fatal(err)
	}
	st := p.Stage(model.SourceEWS)
	if st == nil || st.Outcome != model.OutcomeFailed || st.Code != "limit" || p.CollectError != "" {
		t.Fatalf("EWS 失败：%+v %q", st, p.CollectError)
	}
	if ipp := p.Stage(model.SourceIPP); ipp.Outcome != model.OutcomeOK || len(p.Supplies) != 1 || p.Supplies[0].Percent >= 0 {
		t.Fatalf("其他数据不受影响：%+v", p.Supplies)
	}
}

// 读数因歧义被丢弃时，EWS 清单不算完整读取（避免之前由管理网页加入的耗材被误判为已移除）。
func TestEWSDroppedReadingsNotComplete(t *testing.T) {
	ewsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(testLEDM))
	}))
	defer ewsSrv.Close()
	o := queueOpts()
	reg := ewsRegistry(t, portOf(ewsSrv), true)
	pr := reg.Match(&model.Printer{Model: "HP OfficeJet Pro 9010"})
	if pr == nil {
		t.Fatal("应命中测试规则")
	}
	// 已有一个颜色未知的墨盒：黑色和三色两个读数都指向它，全部丢弃
	result := &model.Printer{Model: "HP OfficeJet Pro 9010", Supplies: []model.Supply{unknown("Ink", "", "ink")}}
	st := runEWS(context.Background(), "127.0.0.1", o, pr, result)
	if st.Outcome != model.OutcomeOK || st.InventoryComplete || result.Supplies[0].Percent >= 0 {
		t.Fatalf("有读数被丢弃时不应算完整：%+v %+v", st, result.Supplies)
	}
	// 没有丢弃时算完整
	result = &model.Printer{Model: "HP OfficeJet Pro 9010"}
	if st := runEWS(context.Background(), "127.0.0.1", o, pr, result); !st.InventoryComplete || len(result.Supplies) != 2 {
		t.Fatalf("全部采用时应算完整：%+v %+v", st, result.Supplies)
	}
}

// 管理网页返回了与规则不符的内容（如错误提示）：阶段成功但清单不完整，之前的 EWS 耗材不会被判为已移除。
func TestEWSUnexpectedPageNotComplete(t *testing.T) {
	ewsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><Error>Unavailable</Error>`))
	}))
	defer ewsSrv.Close()
	reg := ewsRegistry(t, portOf(ewsSrv), true)
	pr := reg.Match(&model.Printer{Model: "HP OfficeJet Pro 9010"})
	result := &model.Printer{Model: "HP OfficeJet Pro 9010"}
	st := runEWS(context.Background(), "127.0.0.1", queueOpts(), pr, result)
	if st.Outcome != model.OutcomeOK || st.InventoryComplete || len(result.Supplies) != 0 {
		t.Fatalf("意外页面不应算完整：%+v", st)
	}
}

// 所有行都被有意过滤（只有打印头）：空清单不算完整。
func TestEWSAllFilteredNotComplete(t *testing.T) {
	ewsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><r><ConsumableInfo><ConsumableTypeEnum>printhead</ConsumableTypeEnum>
<ConsumableLabelCode>K</ConsumableLabelCode><ConsumablePercentageLevelRemaining>100</ConsumablePercentageLevelRemaining></ConsumableInfo></r>`))
	}))
	defer ewsSrv.Close()
	reg := ewsRegistry(t, portOf(ewsSrv), true)
	pr := reg.Match(&model.Printer{Model: "HP OfficeJet Pro 9010"})
	result := &model.Printer{Model: "HP OfficeJet Pro 9010"}
	if st := runEWS(context.Background(), "127.0.0.1", queueOpts(), pr, result); st.Outcome != model.OutcomeOK || st.InventoryComplete {
		t.Fatalf("全部被过滤时不应算完整：%+v", st)
	}
}
