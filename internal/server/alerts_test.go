package server

import (
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

func TestGapResetsConsecutiveCount(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	t0 := time.Now()
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0)
	ingest(t, a, id, nil, t0.Add(time.Minute)) // 采集失败：不算连续
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0.Add(2*time.Minute))
	if n := firing(t, a, RuleSupplyLow); n != 0 {
		t.Fatalf("低→失败→低 不应触发需要连续 2 次的告警，firing=%d", n)
	}
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0.Add(3*time.Minute))
	if n := firing(t, a, RuleSupplyLow); n != 1 {
		t.Fatalf("真正连续 2 次后应告警，firing=%d", n)
	}
	// 告警中采集失败：告警保持
	ingest(t, a, id, nil, t0.Add(4*time.Minute))
	if n := firing(t, a, RuleSupplyLow); n != 1 {
		t.Fatalf("采集失败不应解除耗材告警，firing=%d", n)
	}
}

func TestSupersededSlotRetiresAlert(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	t0 := time.Now()
	// 两个青色耗材：换了命名后无法唯一匹配，会建新位置
	old := []model.Supply{toner("Cyan A", "cyan", 5), toner("Cyan B", "cyan", 50)}
	ingest(t, a, id, snap(old...), t0)
	ingest(t, a, id, snap(old...), t0.Add(time.Minute))
	if firing(t, a, RuleSupplyLow) != 1 {
		t.Fatal("应先有 1 个告警")
	}
	repl := snap(toner("Cyan X", "cyan", 100), toner("Cyan Y", "cyan", 50))
	for i := range SlotRetireAfter - 1 {
		ingest(t, a, id, repl, t0.Add(time.Duration(2+i)*time.Minute))
	}
	if firing(t, a, RuleSupplyLow) != 1 {
		t.Fatal("耗材偶尔没出现时告警应保持")
	}
	ingest(t, a, id, repl, t0.Add(10*time.Minute))
	if n := firing(t, a, RuleSupplyLow); n != 0 {
		t.Fatalf("旧耗材位置连续 %d 次没出现，告警应关闭，firing=%d", SlotRetireAfter, n)
	}
	for _, d := range deliveries(a) {
		if d.State == DeliveryPending {
			t.Fatalf("旧告警的待发通知应已取消：%+v", d)
		}
	}
}

func TestRecoveryWithoutNotificationCancelsPending(t *testing.T) {
	a := newTestApp(t)
	id, low := addPrinter(t, a)
	low.Recovery, low.ForSamples = false, 1
	_ = a.st.Update(func(tx *bolt.Tx) error { return putJSON(tx, bRules, low.ID, low) })
	t0 := time.Now()
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0)
	ingest(t, a, id, snap(toner("Cyan", "cyan", 100)), t0.Add(time.Minute))
	ds := deliveries(a)
	if len(ds) != 1 || ds[0].State != DeliveryCancelled {
		t.Fatalf("恢复后（即使不发恢复通知）未发出的告警应取消：%+v", ds)
	}
}

func TestIncompleteReadDoesNotRetireAlert(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	t0 := time.Now()
	full := []model.Supply{toner("Cyan", "cyan", 5), toner("Black", "black", 50)}
	ingest(t, a, id, snap(full...), t0)
	ingest(t, a, id, snap(full...), t0.Add(time.Minute))
	partial := snap(toner("Black", "black", 50))
	partial.CollectError = "SNMP: request timeout"
	for i := range SlotRetireAfter + 2 {
		ingest(t, a, id, partial, t0.Add(time.Duration(2+i)*time.Minute))
	}
	if n := firing(t, a, RuleSupplyLow); n != 1 {
		t.Fatalf("读取不完整时不应关闭告警，firing=%d", n)
	}
	for i := range SlotRetireAfter {
		ingest(t, a, id, snap(toner("Black", "black", 50)), t0.Add(time.Duration(20+i)*time.Minute))
	}
	if n := firing(t, a, RuleSupplyLow); n != 0 {
		t.Fatalf("完整读取确认耗材已不在后应关闭告警，firing=%d", n)
	}
}

func TestEvaluateRule(t *testing.T) {
	low := Rule{Kind: RuleSupplyLow, Threshold: 15, Clear: 20, ForSamples: 2, RepeatEvery: Duration(time.Hour), Recovery: true}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var st AlertState
	var ev []string
	step := func(s Sample, min int) {
		st, ev = EvaluateRule(low, st, s, 0, t0.Add(time.Duration(min)*time.Minute))
	}
	step(SampleBad, 0)
	if st.State != AlertPending || len(ev) != 0 {
		t.Fatalf("1 次不良应为 pending：%v %v", st.State, ev)
	}
	step(SampleNeutral, 1) // 防抖区清零计数
	if st.State != AlertNormal {
		t.Fatalf("防抖区应回到 normal：%v", st.State)
	}
	step(SampleBad, 2)
	step(SampleBad, 3)
	if st.State != AlertFiring || len(ev) != 1 || ev[0] != EventFiring || st.EpisodeID == "" {
		t.Fatalf("连续 2 次不良应告警：%v %v", st.State, ev)
	}
	step(SampleBad, 30)
	if len(ev) != 0 {
		t.Fatalf("提醒间隔未到不应提醒：%v", ev)
	}
	step(SampleBad, 64)
	if len(ev) != 1 || ev[0] != EventReminder {
		t.Fatalf("应产生提醒：%v", ev)
	}
	step(SampleGood, 65)
	if st.State != AlertFiring || len(ev) != 0 {
		t.Fatalf("1 次正常不应恢复：%v %v", st.State, ev)
	}
	step(SampleGood, 66)
	if st.State != AlertNormal || len(ev) != 1 || ev[0] != EventRecovered {
		t.Fatalf("2 次正常应恢复：%v %v", st.State, ev)
	}

	off := Rule{Kind: RuleOffline, ForSamples: 3, Recovery: false}
	st = AlertState{}
	for i := range 3 {
		st, ev = EvaluateRule(off, st, SampleBad, i+1, t0)
	}
	if st.State != AlertFiring {
		t.Fatalf("离线 3 次应告警：%v", st.State)
	}
	st, ev = EvaluateRule(off, st, SampleGood, 0, t0)
	if st.State != AlertNormal || len(ev) != 0 {
		t.Fatalf("离线规则成功 1 次即恢复，且未开启恢复通知：%v %v", st.State, ev)
	}
}
