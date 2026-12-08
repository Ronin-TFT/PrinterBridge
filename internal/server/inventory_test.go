package server

import (
	"fmt"
	"testing"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

func stg(src model.Source, outcome string, complete bool, scope string) model.StageOutcome {
	return model.StageOutcome{Source: src, Outcome: outcome, InventoryComplete: complete, InventoryScope: scope}
}

func TestDataQualityStages(t *testing.T) {
	snmpSup := model.Supply{Name: "K", Type: "toner", Color: "black", Percent: 50, Source: model.SourceSNMP, Scope: model.ScopeSNMP}
	cases := []struct {
		name   string
		stages []model.StageOutcome
		sup    []model.Supply
		want   string
	}{
		{"SNMP 完整，IPP 未用", []model.StageOutcome{stg("snmp", "ok", true, model.ScopeSNMP), stg("ipp", "skipped", false, model.ScopeIPP)}, []model.Supply{snmpSup}, QualityComplete},
		{"SNMP 完整，IPP 失败", []model.StageOutcome{stg("snmp", "ok", true, model.ScopeSNMP), stg("ipp", "failed", false, model.ScopeIPP)}, []model.Supply{snmpSup}, QualityComplete},
		{"SNMP 无耗材，IPP 失败", []model.StageOutcome{stg("snmp", "ok", true, model.ScopeSNMP), stg("ipp", "failed", false, model.ScopeIPP)}, nil, QualityPartial},
		{"SNMP 部分", []model.StageOutcome{stg("snmp", "partial", false, model.ScopeSNMP), stg("ipp", "ok", true, model.ScopeIPP)}, []model.Supply{snmpSup}, QualityPartial},
		{"只有 IPP", []model.StageOutcome{stg("snmp", "failed", false, model.ScopeSNMP), stg("ipp", "ok", true, model.ScopeIPP)}, nil, QualityComplete},
		{"都失败", []model.StageOutcome{stg("snmp", "failed", false, model.ScopeSNMP), stg("ipp", "failed", false, model.ScopeIPP)}, nil, QualityDetectedOnly},
	}
	for _, c := range cases {
		p := &model.Printer{Stages: c.stages, Supplies: c.sup}
		if got := DataQuality(p); got != c.want {
			t.Errorf("%s：%s，期望 %s", c.name, got, c.want)
		}
	}
}

func TestMissingCountsOnlyForCompleteScope(t *testing.T) {
	rec := &PrinterRecord{}
	now := time.Now()
	k := model.Supply{Name: "K", RawName: "K", Type: "toner", Color: "black", Percent: 50, Source: model.SourceSNMP, Scope: model.ScopeSNMP}
	c := model.Supply{Name: "C", RawName: "C", Type: "toner", Color: "cyan", Percent: 40, Source: model.SourceIPP, Scope: model.ScopeIPP}
	first := &model.Printer{Supplies: []model.Supply{k, c}, Stages: []model.StageOutcome{
		stg("snmp", "ok", true, model.ScopeSNMP), stg("ipp", "ok", true, model.ScopeIPP)}}
	ApplySnapshot(rec, first, now)
	// 下一次 IPP 没有读（SNMP 已完整）：IPP 清单里的耗材不算“没出现”
	next := &model.Printer{Supplies: []model.Supply{k}, Stages: []model.StageOutcome{
		stg("snmp", "ok", true, model.ScopeSNMP), stg("ipp", "skipped", false, model.ScopeIPP)}}
	for i := 0; i < 5; i++ {
		ApplySnapshot(rec, next, now)
	}
	for _, sl := range rec.Slots {
		if sl.Scope == model.ScopeIPP && sl.Missing != 0 {
			t.Fatalf("IPP 没有读取时不应累计：%+v", sl)
		}
	}
	// IPP 完整读取但没有这个耗材：开始累计
	gone := &model.Printer{Supplies: []model.Supply{k}, Stages: []model.StageOutcome{
		stg("snmp", "ok", true, model.ScopeSNMP), stg("ipp", "ok", true, model.ScopeIPP)}}
	ApplySnapshot(rec, gone, now)
	for _, sl := range rec.Slots {
		if sl.Scope == model.ScopeIPP && sl.Missing != 1 {
			t.Fatalf("IPP 完整读取时应累计：%+v", sl)
		}
	}
}

func TestReplacementOnlySameSource(t *testing.T) {
	rec := &PrinterRecord{}
	now := time.Now()
	sup := func(pct int, src model.Source) *model.Printer {
		return &model.Printer{Supplies: []model.Supply{{Name: "K", RawName: "K", Type: "toner", Color: "black",
			Percent: pct, Source: src, Scope: model.ScopeSNMP}}, Stages: []model.StageOutcome{stg("snmp", "ok", true, model.ScopeSNMP)}}
	}
	ApplySnapshot(rec, sup(10, model.SourceIPP), now)
	ApplySnapshot(rec, sup(80, model.SourceSNMP), now) // 来源变了：不是更换
	if rec.Slots[0].Generation != 0 {
		t.Fatal("来源变化造成的跳变不应算作更换")
	}
	ApplySnapshot(rec, sup(10, model.SourceSNMP), now)
	ApplySnapshot(rec, sup(90, model.SourceSNMP), now) // 同一来源大幅上升：更换
	if rec.Slots[0].Generation != 1 {
		t.Fatalf("同一来源的跳变应算作更换：%+v", rec.Slots[0])
	}
}

func TestValueExpiry(t *testing.T) {
	a := newTestApp(t)
	id, low := addPrinter(t, a)
	t0 := time.Now()
	clock := t0
	a.now = func() time.Time { return clock }
	// 一次低于阈值（规则要求连续 2 次）：处于 pending
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0)
	key := alertKey(low.ID, id, "")
	var st []AlertState
	for _, s := range states(t, a) {
		if s.RuleID == low.ID {
			st = append(st, s)
		}
	}
	if len(st) != 1 || st[0].State != AlertPending {
		t.Fatalf("应处于 pending：%+v (%s)", st, key)
	}
	// 未到有效期：不变
	clock = t0.Add(30 * time.Minute)
	if err := a.expireValues(); err != nil {
		t.Fatal(err)
	}
	if s := states(t, a); len(s) != 1 || s[0].State != AlertPending {
		t.Fatalf("未过期时不应变化：%+v", s)
	}
	// 打印机一直连不上，读数过期：pending 取消，界面显示过期且不标红
	clock = t0.Add(46*time.Minute + 15*time.Minute*3)
	if err := a.expireValues(); err != nil {
		t.Fatal(err)
	}
	for _, s := range states(t, a) {
		if s.RuleID == low.ID && s.State != AlertNormal {
			t.Fatalf("过期后 pending 应取消：%+v", s)
		}
	}
	ps, err := a.listPrinters()
	if err != nil || len(ps) != 1 || len(ps[0].Supplies) != 1 {
		t.Fatalf("%+v %v", ps, err)
	}
	if sv := ps[0].Supplies[0]; !sv.Stale || sv.Low {
		t.Fatalf("应显示过期、不标红：%+v", sv)
	}
	// 再来一次新读数：恢复有效
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), clock)
	ps, _ = a.listPrinters()
	if sv := ps[0].Supplies[0]; sv.Stale || !sv.Low {
		t.Fatalf("新读数应有效：%+v", sv)
	}
}

func TestExpiryKeepsFiring(t *testing.T) {
	a := newTestApp(t)
	id, low := addPrinter(t, a)
	t0 := time.Now()
	clock := t0
	a.now = func() time.Time { return clock }
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0)
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0.Add(time.Minute))
	clock = t0.Add(3 * time.Hour)
	if err := a.expireValues(); err != nil {
		t.Fatal(err)
	}
	for _, s := range states(t, a) {
		if s.RuleID == low.ID && s.State != AlertFiring {
			t.Fatalf("已成立的告警在没有新数据时保持：%+v", s)
		}
	}
}

func TestSupplySample(t *testing.T) {
	r := Rule{Threshold: 15, Clear: 20}
	for pct, want := range map[int]Sample{-1: SampleUnknown, 0: SampleBad, 15: SampleBad, 17: SampleNeutral, 20: SampleGood} {
		if got := SupplySample(r, pct); got != want {
			t.Errorf("%d%%：得到 %v，期望 %v", pct, got, want)
		}
	}
}

func TestMatchSlots(t *testing.T) {
	slots := []SupplySlot{
		{ID: "k", RawName: "Black Toner", Type: "toner", Color: "black"},
		{ID: "c", RawName: "Cyan Toner", Type: "toner", Color: "cyan"},
		{ID: "d1", RawName: "Drum A", Type: "opc", Color: ""},
		{ID: "d2", RawName: "Drum B", Type: "opc", Color: ""},
	}
	sup := []model.Supply{
		{RawName: "Cyan Toner", Type: "toner", Color: "cyan"},                 // 精确
		{RawName: "Black Cartridge HP W2030A", Type: "toner", Color: "black"}, // 名称变了：按类型+颜色唯一匹配
		{RawName: "Drum C", Type: "opc"},                                      // 类型+颜色不唯一：新建
		{RawName: "Yellow Toner", Type: "toner", Color: "yellow"},             // 新耗材
	}
	got := MatchSlots(slots, sup)
	want := []int{1, 0, -1, -1}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("匹配结果 %v，期望 %v", got, want)
		}
	}
}

func TestDataQuality(t *testing.T) {
	p := &model.Printer{Sources: []model.Source{model.SourceSNMP}, Supplies: []model.Supply{{Percent: 50}},
		CollectError: "IPP: connection refused"}
	if q := DataQuality(p); q != QualityComplete {
		t.Fatalf("SNMP 读到耗材、仅 IPP 失败应视为完整：%s", q)
	}
	p.CollectError = "SNMP: timeout"
	if q := DataQuality(p); q != QualityPartial {
		t.Fatalf("SNMP 出错应为 partial：%s", q)
	}
	if q := DataQuality(&model.Printer{}); q != QualityDetectedOnly {
		t.Fatalf("没有数据来源应为 detected_only：%s", q)
	}
}

// 每次报告不同耗材名称时位置数有上限，这次出现的位置不会被删。
func TestPruneSlotsBounded(t *testing.T) {
	rec := &PrinterRecord{}
	now := time.Now()
	for i := 0; i < MaxSlots*3; i++ {
		snap := &model.Printer{Supplies: []model.Supply{{Name: fmt.Sprintf("toner-%d", i), Type: "toner", Color: fmt.Sprintf("c%d", i), Percent: 50}}}
		ApplySnapshot(rec, snap, now)
		PruneSlots(rec)
		if len(rec.Slots) > MaxSlots {
			t.Fatalf("slots = %d after %d reports", len(rec.Slots), i+1)
		}
		found := false
		for _, sl := range rec.Slots {
			found = found || (sl.Present && sl.Name == fmt.Sprintf("toner-%d", i))
		}
		if !found {
			t.Fatalf("current supply pruned at %d", i)
		}
	}
}

// 一次报告大量耗材时只保留 MaxSlots 个。
func TestApplySnapshotCapsSupplies(t *testing.T) {
	rec := &PrinterRecord{}
	var sup []model.Supply
	for i := 0; i < MaxSlots*4; i++ {
		sup = append(sup, model.Supply{Name: fmt.Sprintf("x%d", i), Type: "toner", Color: fmt.Sprintf("c%d", i), Percent: 10})
	}
	ApplySnapshot(rec, &model.Printer{Supplies: sup}, time.Now())
	if len(rec.Slots) > MaxSlots {
		t.Fatalf("slots = %d", len(rec.Slots))
	}
}
