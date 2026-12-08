package server

import (
	"slices"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

func faultSnap(faults ...string) *model.Printer {
	p := snap(toner("Black", "black", 80))
	p.AddFaultReport(model.SourceSNMP, faults)
	return p
}

func faultStates(t *testing.T, a *App) map[string]AlertState {
	t.Helper()
	out := map[string]AlertState{}
	for _, s := range states(t, a) {
		if model.ValidFault(s.Subject) {
			out[s.Subject] = s
		}
	}
	return out
}

// 卡纸连续 2 次才告警；离线期间保持；处理好后读到一次正常即恢复，并发恢复通知。
func TestFaultRuleJamLifecycle(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	t0 := time.Now()
	ingest(t, a, id, faultSnap(), t0)
	if len(faultStates(t, a)) != 0 {
		t.Fatal("没有故障时不应建告警记录")
	}
	ingest(t, a, id, faultSnap(model.FaultJam), t0.Add(15*time.Minute))
	if s := faultStates(t, a)[model.FaultJam]; s.State != AlertPending {
		t.Fatalf("第一次读到卡纸应为待定，得到 %q", s.State)
	}
	ingest(t, a, id, faultSnap(model.FaultJam), t0.Add(30*time.Minute))
	s := faultStates(t, a)[model.FaultJam]
	if s.State != AlertFiring || s.SubjectName != "卡纸" {
		t.Fatalf("连续 2 次卡纸应告警：%+v", s)
	}
	var fired AlertEvent
	evs, _ := a.recentEvents(100)
	for _, e := range evs {
		if e.Kind == EventFiring && e.RuleKind == RuleFault {
			fired = e
		}
	}
	if !strings.Contains(fired.Message, "卡纸") {
		t.Fatalf("告警消息应包含故障名称：%q", fired.Message)
	}
	markFiringSent(t, a)
	ingest(t, a, id, nil, t0.Add(45*time.Minute)) // 连不上：状态未知，保持告警
	if faultStates(t, a)[model.FaultJam].State != AlertFiring {
		t.Fatal("读不到状态时不应解除故障告警")
	}
	ingest(t, a, id, faultSnap(), t0.Add(60*time.Minute))
	if s := faultStates(t, a)[model.FaultJam]; s.State == AlertFiring {
		t.Fatal("卡纸处理好后应恢复")
	}
	recovered := 0
	for _, d := range deliveries(a) {
		if d.EventKind == EventRecovered && d.State == DeliveryPending {
			recovered++
		}
	}
	if recovered != 1 {
		t.Fatalf("应有 1 条故障恢复通知，得到 %d", recovered)
	}
}

// 一次轮询内就处理好的卡纸不告警；规则不关注的故障不告警。
func TestFaultRuleDebounceAndFilter(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	t0 := time.Now()
	ingest(t, a, id, faultSnap(model.FaultJam, model.FaultWasteFull), t0)
	ingest(t, a, id, faultSnap(model.FaultWasteFull), t0.Add(15*time.Minute))
	ingest(t, a, id, faultSnap(model.FaultWasteFull), t0.Add(30*time.Minute))
	if eventsOf(a, EventFiring) != 0 {
		t.Fatal("短暂卡纸和默认规则不关注的废粉已满都不应告警")
	}
	if len(faultStates(t, a)) != 0 {
		t.Fatalf("恢复正常后不应留下记录：%+v", faultStates(t, a))
	}
}

// 维护时段内读到的故障不计入。
func TestFaultRuleMaintenance(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	t0 := time.Now()
	_ = a.st.Update(func(tx *bolt.Tx) error {
		return putJSON(tx, bMaint, "mw", MaintWindow{ID: "mw", Name: "换纸", Enabled: true, Kind: MaintOnce,
			From: t0.Add(-time.Minute), To: t0.Add(time.Hour)})
	})
	for i := range 4 {
		ingest(t, a, id, faultSnap(model.FaultPaperEmpty), t0.Add(time.Duration(i)*10*time.Minute))
	}
	if eventsOf(a, EventFiring) != 0 {
		t.Fatal("维护时段内的缺纸不应告警")
	}
}

// 规则接口：故障类型校验并按固定顺序保存。
func TestFaultRuleAPI(t *testing.T) {
	a := newTestApp(t)
	c := adminClient(t, a)
	body := map[string]any{"kind": "fault", "name": "卡纸", "enabled": true, "for_samples": 1,
		"faults": []string{"door_open", "jam", "jam"}}
	var ru Rule
	if code := c.do("POST", "/rules", body, &ru); code != 201 {
		t.Fatalf("创建故障规则失败：%d", code)
	}
	if len(ru.Faults) != 2 || ru.Faults[0] != model.FaultJam || ru.Faults[1] != model.FaultDoorOpen {
		t.Fatalf("faults = %v", ru.Faults)
	}
	body["faults"] = []string{"fire"}
	if code := c.do("POST", "/rules", body, nil); code != 400 {
		t.Fatalf("未知故障类型应 400，得到 %d", code)
	}
}

// 旧版本升级：补上故障规则（沿用离线规则的渠道），只补一次，删掉后不再加。
func TestMigrateFaultRule(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	countFault := func() (n int, chans []string) {
		_ = a.st.View(func(tx *bolt.Tx) error {
			rules, _ := listJSON[Rule](tx, bRules)
			for _, r := range rules {
				if r.Kind == RuleFault {
					n++
					chans = r.ChannelIDs
				}
			}
			return nil
		})
		return
	}
	err := a.st.Update(func(tx *bolt.Tx) error {
		rules, _ := listJSON[Rule](tx, bRules)
		for _, r := range rules {
			switch r.Kind {
			case RuleFault:
				_ = del(tx, bRules, r.ID)
			case RuleOffline:
				r.ChannelIDs = []string{"ch_x"}
				_ = putJSON(tx, bRules, r.ID, r)
			}
		}
		return tx.Bucket(bMeta).Delete(keyFaultRuleAdded) // 模拟旧版本数据库
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := a.st.Update(func(tx *bolt.Tx) error { return migrateFaultRule(tx, now) }); err != nil {
			t.Fatal(err)
		}
	}
	n, chans := countFault()
	if n != 1 || len(chans) != 1 || chans[0] != "ch_x" {
		t.Fatalf("应补 1 条沿用离线渠道的故障规则：n=%d chans=%v", n, chans)
	}
	_ = a.st.Update(func(tx *bolt.Tx) error {
		rules, _ := listJSON[Rule](tx, bRules)
		for _, r := range rules {
			if r.Kind == RuleFault {
				_ = del(tx, bRules, r.ID)
			}
		}
		return migrateFaultRule(tx, now)
	})
	if n, _ := countFault(); n != 0 {
		t.Fatal("管理员删除后不应再加回")
	}
}

// 读到故障的来源这次没读到状态（如 IPP 补充请求失败、SNMP 少了错误状态）：不能认定已解除。
func TestFaultRecoveryNeedsSameCoverage(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	t0 := time.Now()
	both := func(faults ...string) *model.Printer {
		p := faultSnap(faults...)
		p.AddFaultReport(model.SourceIPP, faults)
		return p
	}
	ingest(t, a, id, both(model.FaultJam), t0)
	ingest(t, a, id, both(model.FaultJam), t0.Add(15*time.Minute))
	if faultStates(t, a)[model.FaultJam].State != AlertFiring {
		t.Fatal("应告警")
	}
	ingest(t, a, id, faultSnap(), t0.Add(30*time.Minute)) // 只有 SNMP 读到状态
	noSrc := faultSnap()
	noSrc.FaultReports = nil
	ingest(t, a, id, noSrc, t0.Add(45*time.Minute)) // 两边都没读到状态
	if faultStates(t, a)[model.FaultJam].State != AlertFiring {
		t.Fatal("状态读得不完整时不应解除")
	}
	ingest(t, a, id, both(), t0.Add(60*time.Minute))
	if faultStates(t, a)[model.FaultJam].State == AlertFiring {
		t.Fatal("两个来源都确认没有卡纸后应解除")
	}
}

// 主要阶段（SNMP）失败、补充的 IPP 读到卡纸：照样告警。
func TestFaultFromSupplementarySource(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	t0 := time.Now()
	for i := range 2 {
		p := snap(toner("Black", "black", 80))
		p.AddFaultReport(model.SourceIPP, []string{model.FaultJam})
		p.Stages = []model.StageOutcome{{Source: model.SourceSNMP, Outcome: model.OutcomeFailed}, {Source: model.SourceIPP, Outcome: model.OutcomeOK}}
		ingest(t, a, id, p, t0.Add(time.Duration(i)*15*time.Minute))
	}
	if faultStates(t, a)[model.FaultJam].State != AlertFiring {
		t.Fatal("IPP 读到的卡纸应告警")
	}
}

// 两次轮询之间的扫描不打断“连续 2 次”。
func TestFaultScanDoesNotResetCount(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	t0 := time.Now()
	ingest(t, a, id, faultSnap(model.FaultJam), t0)
	if _, err := a.Ingest(Observation{PrinterID: id, Address: "10.0.0.9", Snapshot: faultSnap(model.FaultJam), At: t0.Add(5 * time.Minute), FromScan: true}); err != nil {
		t.Fatal(err)
	}
	ingest(t, a, id, faultSnap(model.FaultJam), t0.Add(15*time.Minute))
	if faultStates(t, a)[model.FaultJam].State != AlertFiring {
		t.Fatal("扫描不应清零连续计数")
	}
}

// 规则不再关注某种故障：它的告警关闭，待发通知取消。
func TestFaultRuleUnwatchClosesAlert(t *testing.T) {
	a := newTestApp(t)
	c := adminClient(t, a)
	id, _ := addPrinter(t, a)
	t0 := time.Now()
	ingest(t, a, id, faultSnap(model.FaultJam), t0)
	ingest(t, a, id, faultSnap(model.FaultJam), t0.Add(15*time.Minute))
	var rules []Rule
	c.do("GET", "/rules", nil, &rules)
	i := slices.IndexFunc(rules, func(r Rule) bool { return r.Kind == RuleFault })
	r := rules[i]
	body := map[string]any{"name": r.Name, "enabled": true, "for_samples": r.ForSamples, "repeat_every": "4h",
		"recovery": true, "channel_ids": r.ChannelIDs, "faults": []string{"paper_empty"}, "revision": r.Revision}
	if code := c.do("PUT", "/rules/"+r.ID, body, nil); code != 200 {
		t.Fatalf("保存规则失败：%d", code)
	}
	if _, ok := faultStates(t, a)[model.FaultJam]; ok {
		t.Fatal("不再关注卡纸后，卡纸告警应关闭")
	}
	for _, d := range deliveries(a) {
		if d.State == DeliveryPending && d.RuleID == r.ID {
			t.Fatalf("待发通知应取消：%+v", d)
		}
	}
}

// 维护时段内，已排队的故障通知不发送。
func TestFaultDeliverySuppressedInMaintenance(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	now := time.Now()
	ev := AlertEvent{ID: "e", Kind: EventReminder, RuleKind: RuleFault, PrinterID: id, At: now}
	_ = a.st.Update(func(tx *bolt.Tx) error {
		return putJSON(tx, bMaint, "mw", MaintWindow{ID: "mw", Name: "检修", Enabled: true, Kind: MaintOnce,
			From: now.Add(-time.Minute), To: now.Add(time.Hour)})
	})
	var why string
	_ = a.st.View(func(tx *bolt.Tx) error {
		m, _ := loadMaint(tx)
		why = suppressReasonIn(tx, ev, now, m)
		return nil
	})
	if !strings.Contains(why, "维护") {
		t.Fatalf("应因维护时段不发送，得到 %q", why)
	}
}

// 升级：按楼栋分别通知的离线规则，各自对应一条同分组、同渠道的故障规则。
func TestMigrateFaultRuleKeepsGroups(t *testing.T) {
	a := newTestApp(t)
	err := a.st.Update(func(tx *bolt.Tx) error {
		rules, _ := listJSON[Rule](tx, bRules)
		for _, r := range rules {
			_ = del(tx, bRules, r.ID)
		}
		for _, r := range []Rule{
			{ID: "ra", Name: "A 离线", Kind: RuleOffline, Enabled: true, ForSamples: 3, Groups: []string{"A 楼"}, ChannelIDs: []string{"cha"}},
			{ID: "rb", Name: "B 离线", Kind: RuleOffline, Enabled: true, ForSamples: 3, Groups: []string{"B 楼"}, ChannelIDs: []string{"chb"}},
			{ID: "rc", Name: "停用", Kind: RuleOffline, Enabled: false, ForSamples: 3, ChannelIDs: []string{"chc"}},
		} {
			_ = putJSON(tx, bRules, r.ID, r)
		}
		_ = tx.Bucket(bMeta).Delete(keyFaultRuleAdded)
		return migrateFaultRule(tx, time.Now())
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	_ = a.st.View(func(tx *bolt.Tx) error {
		rules, _ := listJSON[Rule](tx, bRules)
		for _, r := range rules {
			if r.Kind == RuleFault {
				got[strings.Join(r.Groups, ",")] = strings.Join(r.ChannelIDs, ",")
			}
		}
		return nil
	})
	if len(got) != 2 || got["A 楼"] != "cha" || got["B 楼"] != "chb" {
		t.Fatalf("故障规则应沿用各自的分组和渠道：%v", got)
	}
}

// 两个来源都报告卡纸；之后 IPP 读不到、SNMP 仍报告卡纸；再之后 SNMP 不再报告：IPP 的卡纸还没确认解除，不能恢复。
func TestFaultEvidenceKeptPerSource(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	t0 := time.Now()
	both := func(snmp, ipp bool) *model.Printer {
		p := snap(toner("Black", "black", 80))
		p.AddFaultReport(model.SourceSNMP, map[bool][]string{true: {model.FaultJam}}[snmp])
		if ipp {
			p.AddFaultReport(model.SourceIPP, []string{model.FaultJam})
		}
		return p
	}
	ingest(t, a, id, both(true, true), t0)
	ingest(t, a, id, both(true, true), t0.Add(15*time.Minute))
	ingest(t, a, id, both(true, false), t0.Add(30*time.Minute))  // IPP 读不到
	ingest(t, a, id, both(false, false), t0.Add(45*time.Minute)) // SNMP 已解除，IPP 仍读不到
	if faultStates(t, a)[model.FaultJam].State != AlertFiring {
		t.Fatal("IPP 报告的卡纸还没确认解除，不应恢复")
	}
	p := snap(toner("Black", "black", 80))
	p.AddFaultReport(model.SourceSNMP, nil)
	p.AddFaultReport(model.SourceIPP, nil)
	ingest(t, a, id, p, t0.Add(60*time.Minute))
	if faultStates(t, a)[model.FaultJam].State == AlertFiring {
		t.Fatal("两个来源都确认解除后应恢复")
	}
}

// 客户端标记状态原因不完整：读到的卡纸照常算，但这个来源不能用来认定故障已解除，标记也不显示。
func TestAgentIncompleteReasons(t *testing.T) {
	a := newTestApp(t)
	q := agentproto.Queue{Key: "q1", Status: agentproto.StatusStopped, Reasons: []string{"media-jam-error", agentproto.ReasonsIncomplete}}
	p := a.queueSnapshot(&q, time.Now())
	if !slices.Contains(p.Faults, model.FaultJam) || len(p.FaultReports) != 0 {
		t.Fatalf("faults=%v reports=%v", p.Faults, p.FaultReports)
	}
	for _, s := range p.Alerts {
		if strings.Contains(s, "printerbridge") {
			t.Fatalf("不完整标记不应显示：%v", p.Alerts)
		}
	}
	q.Reasons = nil
	if p := a.queueSnapshot(&q, time.Now()); len(p.FaultReports) != 1 {
		t.Fatalf("完整上报（没有原因）应算作确认没有故障：%v", p.FaultReports)
	}
}

// IPP 报告的卡纸还没被 IPP 确认解除：下次轮询要求读取 IPP。
func TestPrintersWithIPPFaults(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	t0 := time.Now()
	p := snap(toner("Black", "black", 80))
	p.AddFaultReport(model.SourceSNMP, nil)
	p.AddFaultReport(model.SourceIPP, []string{model.FaultJam})
	ingest(t, a, id, p, t0)
	m, err := a.printersWithIPPFaults()
	if err != nil || !m[id] {
		t.Fatalf("应要求刷新 IPP：%v %v", m, err)
	}
}

// 客户端报告打印机脱机：不能据此认定卡纸已解除。
func TestAgentOfflineNotAuthoritative(t *testing.T) {
	a := newTestApp(t)
	q := agentproto.Queue{Key: "q1", Status: agentproto.StatusOffline, Reasons: []string{"offline-report"}}
	if p := a.queueSnapshot(&q, time.Now()); len(p.FaultReports) != 0 {
		t.Fatalf("脱机时的状态不应作为故障已解除的依据：%v", p.FaultReports)
	}
}

// 待定的故障因一次读不到状态而重置：IPP 的证据保留，下次轮询仍要求读取 IPP。
func TestPendingFaultKeepsEvidence(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	t0 := time.Now()
	p := snap(toner("Black", "black", 80))
	p.AddFaultReport(model.SourceSNMP, nil)
	p.AddFaultReport(model.SourceIPP, []string{model.FaultJam})
	ingest(t, a, id, p, t0)                       // 待定
	ingest(t, a, id, nil, t0.Add(15*time.Minute)) // 读不到：重置计数
	if m, _ := a.printersWithIPPFaults(); !m[id] {
		t.Fatal("IPP 的卡纸证据应保留，下次仍读取 IPP")
	}
	q := snap(toner("Black", "black", 80))
	q.AddFaultReport(model.SourceSNMP, nil)
	q.AddFaultReport(model.SourceIPP, nil)
	ingest(t, a, id, q, t0.Add(30*time.Minute))
	if m, _ := a.printersWithIPPFaults(); m[id] {
		t.Fatal("IPP 确认解除后不再需要刷新")
	}
}
