package server

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

// clockApp 创建一个时间可控的测试实例。
func clockApp(t *testing.T, start time.Time) (*App, *fakeClock) {
	t.Helper()
	clk := newClock(start)
	return newTestApp(t, withClock(clk)), clk
}

// adminClient 完成首次设置并返回已登录（带 CSRF）的客户端。
func adminClient(t *testing.T, a *App) *client {
	t.Helper()
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	c := &client{t: t, base: srv.URL + "/api/v1", hc: &http.Client{Jar: jar}}
	tok, _ := a.SetupInfo()
	var auth struct{ CSRF string }
	if code := c.do("POST", "/setup", map[string]string{"setup_token": tok, "username": "admin", "password": "0123456789ab"}, &auth); code != 201 {
		t.Fatalf("设置失败：%d", code)
	}
	c.csrf = auth.CSRF
	return c
}

func setRule(t *testing.T, a *App, kind string, f func(*Rule)) Rule {
	t.Helper()
	var out Rule
	err := a.st.Update(func(tx *bolt.Tx) error {
		rules, _ := listJSON[Rule](tx, bRules)
		for _, r := range rules {
			if r.Kind == kind {
				f(&r)
				out = r
				return putJSON(tx, bRules, r.ID, r)
			}
		}
		return ErrNotFound
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func eventsOf(a *App, kind string) int {
	n := 0
	evs, _ := a.recentEvents(1000)
	for _, e := range evs {
		if e.Kind == kind {
			n++
		}
	}
	return n
}

func firingState(t *testing.T, a *App) AlertState {
	t.Helper()
	for _, s := range states(t, a) {
		if s.State == AlertFiring {
			return s
		}
	}
	t.Fatal("没有正在告警的状态")
	return AlertState{}
}

func TestAckStopsReminders(t *testing.T) {
	t0 := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	a, clk := clockApp(t, t0)
	c := adminClient(t, a)
	id, _ := addPrinter(t, a)
	setRule(t, a, RuleSupplyLow, func(r *Rule) { r.ForSamples, r.RepeatEvery = 1, Duration(time.Hour) })

	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0)
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0.Add(61*time.Minute))
	if eventsOf(a, EventReminder) != 1 {
		t.Fatal("确认前应照常提醒")
	}
	st := firingState(t, a)

	// 编号不对、缺少编号：409 / 400
	if code := c.do("POST", "/alerts/ack", map[string]any{"key": st.Key, "episode_id": "ep_old"}, nil); code != 409 {
		t.Fatalf("旧的告警编号应 409，得到 %d", code)
	}
	if code := c.do("POST", "/alerts/ack", map[string]any{"key": st.Key}, nil); code != 400 {
		t.Fatalf("缺少告警编号应 400，得到 %d", code)
	}
	var got AlertState
	if code := c.do("POST", "/alerts/ack", map[string]any{"key": st.Key, "episode_id": st.EpisodeID, "note": "已订墨盒"}, &got); code != 200 {
		t.Fatalf("确认失败：%d", code)
	}
	if got.AckedBy != "admin" || got.AckNote != "已订墨盒" || got.AckedAt.IsZero() {
		t.Fatalf("确认信息不对：%+v", got)
	}
	// 确认前排队的提醒被取消
	for _, d := range deliveries(a) {
		if d.EventKind == EventReminder && d.State == DeliveryPending {
			t.Fatalf("确认后排队的提醒应取消：%+v", d)
		}
	}
	// 之后不再提醒
	clk.Set(t0.Add(5 * time.Hour))
	for i := 2; i <= 5; i++ {
		ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0.Add(time.Duration(i)*61*time.Minute))
	}
	if n := eventsOf(a, EventReminder); n != 1 {
		t.Fatalf("确认后不应再提醒，提醒共 %d 次", n)
	}
	// 恢复照常通知，确认随告警结束而清除；再次告警需要重新确认
	ingest(t, a, id, snap(toner("Cyan", "cyan", 100)), t0.Add(6*time.Hour))
	if eventsOf(a, EventRecovered) != 1 {
		t.Fatal("已确认的告警恢复时仍应发恢复通知")
	}
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0.Add(7*time.Hour))
	if s := firingState(t, a); !s.AckedAt.IsZero() || s.EpisodeID == st.EpisodeID {
		t.Fatalf("新的告警不应带着旧的确认：%+v", s)
	}
	if code := c.do("POST", "/alerts/unack", map[string]any{"key": st.Key, "episode_id": st.EpisodeID}, nil); code != 409 {
		t.Fatalf("对已结束的告警操作应 409，得到 %d", code)
	}
}

func TestSnoozeDelaysReminders(t *testing.T) {
	t0 := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	a, _ := clockApp(t, t0)
	c := adminClient(t, a)
	id, _ := addPrinter(t, a)
	setRule(t, a, RuleSupplyLow, func(r *Rule) { r.ForSamples, r.RepeatEvery = 1, Duration(time.Hour) })
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0)
	st := firingState(t, a)

	for _, bad := range []map[string]any{
		{"key": st.Key, "episode_id": st.EpisodeID, "duration": "10m"},
		{"key": st.Key, "episode_id": st.EpisodeID, "duration": "800h"},
		{"key": st.Key, "episode_id": st.EpisodeID},
		{"key": st.Key, "episode_id": st.EpisodeID, "duration": "2h", "until": t0.Add(3 * time.Hour).Format(time.RFC3339)},
	} {
		if code := c.do("POST", "/alerts/snooze", bad, nil); code != 400 {
			t.Fatalf("无效的暂停请求应 400：%v 得到 %d", bad, code)
		}
	}
	var got AlertState
	if code := c.do("POST", "/alerts/snooze", map[string]any{"key": st.Key, "episode_id": st.EpisodeID, "duration": "3h"}, &got); code != 200 {
		t.Fatalf("暂停失败：%d", code)
	}
	if !got.SnoozeUntil.Equal(t0.Add(3 * time.Hour)) {
		t.Fatalf("暂停截止时间不对：%v", got.SnoozeUntil)
	}
	// 暂停期间不提醒
	for i := 1; i <= 2; i++ {
		ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0.Add(time.Duration(i)*61*time.Minute))
	}
	if n := eventsOf(a, EventReminder); n != 0 {
		t.Fatalf("暂停期间不应提醒，得到 %d 次", n)
	}
	// 到期后按原间隔继续，只提醒一次，不补发错过的两次
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0.Add(183*time.Minute))
	if n := eventsOf(a, EventReminder); n != 1 {
		t.Fatalf("暂停到期后应恢复提醒且不补发，得到 %d 次", n)
	}
	// 取消暂停：立刻生效
	var un AlertState
	if code := c.do("POST", "/alerts/unsnooze", map[string]any{"key": st.Key, "episode_id": st.EpisodeID}, &un); code != 200 || !un.SnoozeUntil.IsZero() {
		t.Fatalf("取消暂停失败：%d %+v", code, un)
	}
}

func TestQueuedReminderSuppressedAtSend(t *testing.T) {
	a := newTestApp(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	id, _ := addPrinter(t, a)
	pointChannelAt(t, a, srv.URL)
	setRule(t, a, RuleSupplyLow, func(r *Rule) { r.ForSamples, r.RepeatEvery = 1, Duration(time.Hour) })
	t0 := time.Now().Add(-2 * time.Hour)
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0)
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0.Add(61*time.Minute))
	// 模拟“确认”和发件箱读取之间的竞争：直接修改状态，不经过接口（不取消已排队的提醒）
	_ = a.st.Update(func(tx *bolt.Tx) error {
		ss, _ := listJSON[AlertState](tx, bAlerts)
		ss[0].AckedAt, ss[0].AckedBy = time.Now(), "x"
		return putJSON(tx, bAlerts, ss[0].Key, ss[0])
	})
	a.dispatchDue(context.Background())
	if hits.Load() != 1 {
		t.Fatalf("告警通知应发送、提醒不应发送，实际发送 %d 次", hits.Load())
	}
	for _, d := range deliveries(a) {
		if d.EventKind == EventReminder && d.State != DeliveryCancelled {
			t.Fatalf("已确认告警的提醒应在发送前取消：%+v", d)
		}
	}
}

func pointChannelAt(t *testing.T, a *App, url string) {
	t.Helper()
	_ = a.st.Update(func(tx *bolt.Tx) error {
		chs, _ := listJSON[Channel](tx, bChannels)
		ch := chs[0]
		ch.URLEnc, _ = a.sec.Seal(url, "channel/"+ch.ID+"/url")
		ch.SecretEn, _ = a.sec.Seal("", "channel/"+ch.ID+"/secret")
		return putJSON(tx, bChannels, ch.ID, ch)
	})
}

func TestMaintWindowActiveAt(t *testing.T) {
	sh, _ := time.LoadLocation("Asia/Shanghai")
	at := func(d, h, m int) time.Time { return time.Date(2026, 3, d, h, m, 0, 0, sh) } // 2026-03-02 是周一
	night := MaintWindow{Kind: MaintWeekly, TimeZone: "Asia/Shanghai", Days: []int{1, 2, 3, 4, 5}, Start: "22:00", End: "07:00"}
	cases := []struct {
		t    time.Time
		want bool
	}{
		{at(2, 21, 59), false},
		{at(2, 22, 0), true},  // 周一 22:00 开始（含）
		{at(3, 6, 59), true},  // 跨到周二早上
		{at(3, 7, 0), false},  // 结束时刻不含
		{at(1, 23, 0), false}, // 周日晚上不在范围内
		{at(2, 3, 0), false},  // 周一凌晨属于周日开始的时段（周日没选）
		{at(7, 3, 0), true},   // 周六凌晨属于周五开始的时段
		{at(7, 23, 0), false},
	}
	for _, c := range cases {
		if got := night.ActiveAt(c.t.UTC()); got != c.want {
			t.Errorf("%v：得到 %v，应为 %v", c.t, got, c.want)
		}
	}
	day := MaintWindow{Kind: MaintWeekly, TimeZone: "Asia/Shanghai", Days: []int{0, 6}, Start: "00:00", End: "23:59"}
	if !day.ActiveAt(at(7, 12, 0)) || day.ActiveAt(at(6, 12, 0)) {
		t.Error("周末全天时段判断错误")
	}
	once := MaintWindow{Kind: MaintOnce, From: at(2, 8, 0), To: at(2, 9, 0)}
	if !once.ActiveAt(at(2, 8, 0)) || once.ActiveAt(at(2, 9, 0)) {
		t.Error("一次性时段应为左闭右开")
	}
	bad := []MaintWindow{
		{Name: "x", Kind: MaintWeekly, Days: []int{1}, Start: "08:00", End: "08:00"},
		{Name: "x", Kind: MaintWeekly, Days: []int{7}, Start: "08:00", End: "09:00"},
		{Name: "x", Kind: MaintWeekly, Days: []int{1}, Start: "8:00", End: "09:00"},
		{Name: "x", Kind: MaintWeekly, Days: []int{1}, Start: "24:00", End: "09:00"},
		{Name: "x", Kind: MaintWeekly, Start: "08:00", End: "09:00"},
		{Name: "x", Kind: MaintWeekly, TimeZone: "Mars/Base", Days: []int{1}, Start: "08:00", End: "09:00"},
		{Name: "x", Kind: MaintWeekly, TimeZone: "Local", Days: []int{1}, Start: "08:00", End: "09:00"},
		{Name: "x", Kind: MaintOnce, From: at(2, 9, 0), To: at(2, 8, 0)},
		{Name: "", Kind: MaintOnce, From: at(2, 8, 0), To: at(2, 9, 0)},
	}
	for i, w := range bad {
		if w.Validate() == nil {
			t.Errorf("第 %d 个无效时段应被拒绝：%+v", i, w)
		}
	}
	ok := MaintWindow{Name: "x", Kind: MaintWeekly, Days: []int{5, 1, 1}, Start: "22:00", End: "07:00"}
	if err := ok.Validate(); err != nil || ok.TimeZone != DefaultTimeZone || len(ok.Days) != 2 || ok.Days[0] != 1 {
		t.Errorf("规范化结果不对：%v %+v", err, ok)
	}
}

func TestMaintenanceSuppressesOffline(t *testing.T) {
	t0 := time.Date(2026, 3, 2, 14, 0, 0, 0, time.UTC) // 北京时间周一 22:00
	a, _ := clockApp(t, t0)
	c := adminClient(t, a)
	id, _ := addPrinter(t, a)
	_ = a.st.Update(func(tx *bolt.Tx) error {
		var p PrinterRecord
		_ = getJSON(tx, bPrinters, id, &p)
		p.Group = "教学楼"
		return putJSON(tx, bPrinters, id, p)
	})
	var mw maintView
	if code := c.do("POST", "/maintenance", map[string]any{"name": "晚上断电", "enabled": true, "kind": "weekly",
		"days": []int{1}, "start": "22:00", "end": "07:00", "groups": []string{"教学楼"}}, &mw); code != 201 {
		t.Fatalf("创建维护时段失败：%d", code)
	}
	if !mw.Active || mw.TimeZone != DefaultTimeZone {
		t.Fatalf("维护时段此刻应生效：%+v", mw)
	}
	// 时段内连续失败：记录为无法连接，但不告警
	for i := range OfflineAfter + 2 {
		ingest(t, a, id, nil, t0.Add(time.Duration(i)*10*time.Minute))
	}
	if n := firing(t, a, RuleOffline); n != 0 {
		t.Fatalf("维护时段内不应产生离线告警，firing=%d", n)
	}
	if rec := recOf(t, a, id); rec.Reachability != ReachUnreachable || rec.FailureCount < OfflineAfter {
		t.Fatalf("连通状态应照常记录：%+v", rec)
	}
	var ps []printerView
	c.do("GET", "/printers", nil, &ps)
	if len(ps) != 1 || !ps[0].InMaintenance {
		t.Fatalf("打印机列表应标出维护中：%+v", ps)
	}
	// 时段结束（北京时间周二 07:00）后需要重新连续失败才告警
	after := time.Date(2026, 3, 2, 23, 0, 0, 0, time.UTC)
	ingest(t, a, id, nil, after)
	if n := firing(t, a, RuleOffline); n != 0 {
		t.Fatal("时段结束后的第一次失败不应立即告警")
	}
	for i := 1; i < OfflineAfter; i++ {
		ingest(t, a, id, nil, after.Add(time.Duration(i)*10*time.Minute))
	}
	if n := firing(t, a, RuleOffline); n != 1 {
		t.Fatalf("时段结束后连续失败应告警，firing=%d", n)
	}
	// 其他分组不受影响
	if code := c.do("PUT", "/maintenance/"+mw.ID, map[string]any{"name": "晚上断电", "enabled": true, "kind": "weekly",
		"days": []int{1}, "start": "22:00", "end": "07:00", "groups": []string{"行政楼"}, "revision": mw.Revision}, &mw); code != 200 {
		t.Fatalf("修改维护时段失败：%d", code)
	}
	if code := c.do("DELETE", "/maintenance/"+mw.ID, nil, nil); code != 204 {
		t.Fatalf("删除维护时段失败：%d", code)
	}
}

func TestMaintenanceCancelsQueuedOffline(t *testing.T) {
	t0 := time.Date(2026, 3, 2, 4, 0, 0, 0, time.UTC) // 北京时间周一 12:00
	a, clk := clockApp(t, t0)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	id, _ := addPrinter(t, a)
	pointChannelAt(t, a, srv.URL)
	for i := range OfflineAfter {
		ingest(t, a, id, nil, t0.Add(time.Duration(i)*time.Minute))
	}
	if firing(t, a, RuleOffline) != 1 {
		t.Fatal("应产生离线告警")
	}
	// 通知还没发出时进入维护时段：不再发送
	_ = a.st.Update(func(tx *bolt.Tx) error {
		return putJSON(tx, bMaint, "mw1", MaintWindow{ID: "mw1", Name: "x", Enabled: true, Kind: MaintOnce,
			From: t0.Add(10 * time.Minute), To: t0.Add(time.Hour)})
	})
	clk.Set(t0.Add(20 * time.Minute))
	a.dispatchDue(context.Background())
	if hits.Load() != 0 {
		t.Fatal("维护时段内不应发送离线通知")
	}
	for _, d := range deliveries(a) {
		if d.State != DeliveryCancelled {
			t.Fatalf("维护时段内待发的离线通知应取消：%+v", d)
		}
	}
	// 时段内恢复连接：告警恢复（恢复通知照常）
	ingest(t, a, id, snap(toner("Cyan", "cyan", 50)), t0.Add(25*time.Minute))
	if firing(t, a, RuleOffline) != 0 || eventsOf(a, EventRecovered) != 1 {
		t.Fatal("维护时段内连接成功应照常恢复")
	}
}

func TestGroupScopedRules(t *testing.T) {
	a := newTestApp(t)
	c := adminClient(t, a)
	id, _ := addPrinter(t, a)
	// 默认规则停用，只留一条“行政楼”的规则
	setRule(t, a, RuleSupplyLow, func(r *Rule) { r.Enabled = false })
	var ru Rule
	if code := c.do("POST", "/rules", map[string]any{"kind": "supply_low", "name": "行政楼耗材", "enabled": true,
		"threshold": 15, "clear": 20, "for_samples": 1, "recovery": true, "groups": []string{" 行政楼 ", "行政楼"}}, &ru); code != 201 {
		t.Fatalf("创建规则失败：%d", code)
	}
	if len(ru.Groups) != 1 || ru.Groups[0] != "行政楼" {
		t.Fatalf("分组应去重去空白：%v", ru.Groups)
	}
	t0 := time.Now()
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0)
	if firing(t, a, "") != 0 {
		t.Fatal("不在规则分组里的打印机不应告警")
	}
	rec := recOf(t, a, id)
	var pv printerView
	if code := c.do("PATCH", "/printers/"+id, map[string]any{"group": "行政楼", "revision": rec.Revision}, &pv); code != 200 {
		t.Fatalf("修改分组失败：%d", code)
	}
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0.Add(time.Minute))
	if firing(t, a, RuleSupplyLow) != 1 {
		t.Fatal("加入分组后应告警")
	}
	// 移出分组：告警关闭（不算恢复），排队的通知取消
	rec = recOf(t, a, id)
	c.do("PATCH", "/printers/"+id, map[string]any{"group": "教学楼", "revision": rec.Revision}, nil)
	if firing(t, a, "") != 0 || eventsOf(a, EventRecovered) != 0 {
		t.Fatal("移出分组后告警应关闭且不发恢复通知")
	}
	for _, d := range deliveries(a) {
		if d.State == DeliveryPending {
			t.Fatalf("移出分组后待发通知应取消：%+v", d)
		}
	}
	// 修改规则的分组同样生效
	rec = recOf(t, a, id)
	c.do("PATCH", "/printers/"+id, map[string]any{"group": "行政楼", "revision": rec.Revision}, nil)
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0.Add(2*time.Minute))
	if firing(t, a, RuleSupplyLow) != 1 {
		t.Fatal("应重新告警")
	}
	req := map[string]any{"name": ru.Name, "enabled": true, "threshold": 15, "clear": 20, "for_samples": 1,
		"recovery": true, "groups": []string{"图书馆"}, "revision": ru.Revision}
	if code := c.do("PUT", "/rules/"+ru.ID, req, &ru); code != 200 {
		t.Fatalf("修改规则失败：%d", code)
	}
	if firing(t, a, "") != 0 {
		t.Fatal("规则分组改变后，不再适用的告警应关闭")
	}
}

func TestDeleteRuleCancelsAllPending(t *testing.T) {
	a := newTestApp(t)
	c := adminClient(t, a)
	id, low := addPrinter(t, a)
	setRule(t, a, RuleSupplyLow, func(r *Rule) { r.ForSamples = 1 })
	t0 := time.Now()
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0)
	markFiringSent(t, a)
	ingest(t, a, id, snap(toner("Cyan", "cyan", 100)), t0.Add(time.Minute))
	pending := 0
	for _, d := range deliveries(a) {
		if d.State == DeliveryPending && d.EventKind == EventRecovered {
			pending++
		}
	}
	if pending != 1 {
		t.Fatalf("应有 1 条待发的恢复通知，得到 %d", pending)
	}
	if code := c.do("DELETE", "/rules/"+low.ID, nil, nil); code != 204 {
		t.Fatalf("删除规则失败：%d", code)
	}
	for _, d := range deliveries(a) {
		if d.State == DeliveryPending {
			t.Fatalf("删除规则后所有待发通知（包括恢复）都应取消：%+v", d)
		}
	}
	var rules []Rule
	c.do("GET", "/rules", nil, &rules)
	if len(rules) != len(DefaultRules())-1 || slices.ContainsFunc(rules, func(r Rule) bool { return r.ID == low.ID }) {
		t.Fatalf("应只删除这 1 条规则：%+v", rules)
	}
	if code := c.do("POST", "/rules", map[string]any{"kind": "bogus", "name": "x", "for_samples": 1}, nil); code != 400 {
		t.Fatalf("未知规则类型应 400，得到 %d", code)
	}
}

func TestAckRaceWithRecovery(t *testing.T) {
	// 确认与恢复并发：要么确认成功后恢复，要么恢复后确认得到 409；不会出现其他错误
	for range 20 {
		t0 := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
		a, _ := clockApp(t, t0)
		c := adminClient(t, a)
		id, _ := addPrinter(t, a)
		setRule(t, a, RuleSupplyLow, func(r *Rule) { r.ForSamples = 1 })
		ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0)
		st := firingState(t, a)
		var wg sync.WaitGroup
		var code int
		wg.Add(2)
		go func() {
			defer wg.Done()
			code = c.do("POST", "/alerts/ack", map[string]any{"key": st.Key, "episode_id": st.EpisodeID}, nil)
		}()
		go func() {
			defer wg.Done()
			obs := Observation{PrinterID: id, Address: "10.0.0.9", Snapshot: snap(toner("Cyan", "cyan", 100)), At: t0.Add(time.Minute)}
			if _, err := a.Ingest(obs); err != nil {
				t.Error(err)
			}
		}()
		wg.Wait()
		if code != 200 && code != 409 {
			t.Fatalf("并发确认应返回 200 或 409，得到 %d", code)
		}
		for _, st := range states(t, a) {
			// 抖动统计期内会保留一条正常状态（只有计数），其余不应残留
			if st.State != AlertNormal || st.Bad != 0 || st.Good != 0 || st.EpisodeID != "" {
				t.Fatalf("恢复后不应残留告警状态：%+v", st)
			}
		}
	}
}

// 发件箱和“发送测试”共用同一个群机器人的发送间隔。
func TestIMPacingShared(t *testing.T) {
	t0 := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	a, clk := clockApp(t, t0)
	if !a.imReserve("ch1") || a.imReserve("ch1") {
		t.Fatal("同一个机器人 3 秒内只能发送一次")
	}
	if !a.imReserve("ch2") {
		t.Fatal("不同机器人互不影响")
	}
	t1 := t0.Add(imMinGap)
	clk.Set(t1)
	if !a.imReserve("ch1") {
		t.Fatal("间隔满 3 秒后应允许发送")
	}
}

// 夏令时跳过的钟面时间顺延到跳变之后，时段不会提前结束或提前开始。
func TestMaintWindowDSTGap(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip(err)
	}
	// 2027-03-14（周日）02:00 跳到 03:00
	endInGap := MaintWindow{Kind: MaintWeekly, TimeZone: "America/New_York", Days: []int{0}, Start: "00:00", End: "02:30"}
	startInGap := MaintWindow{Kind: MaintWeekly, TimeZone: "America/New_York", Days: []int{0}, Start: "02:30", End: "05:00"}
	at := func(h, m int) time.Time { return time.Date(2027, 3, 14, h, m, 0, 0, ny) }
	cases := []struct {
		w    *MaintWindow
		t    time.Time
		want bool
	}{
		{&endInGap, at(1, 45), true},
		{&endInGap, at(3, 15), true},
		{&endInGap, at(3, 30), false},
		{&startInGap, at(1, 45), false},
		{&startInGap, at(3, 15), false},
		{&startInGap, at(3, 30), true},
		{&startInGap, at(4, 59), true},
	}
	for i, c := range cases {
		if got := c.w.ActiveAt(c.t); got != c.want {
			t.Errorf("情形 %d（%s）：得到 %v，应为 %v", i, c.t.Format(time.RFC3339), got, c.want)
		}
	}
	// 秋季回拨：重复的 01:30 取较早的一次
	if got := wallClock(2027, 11, 7, 1, 30, ny); got.UTC().Hour() != 5 {
		t.Errorf("回拨时应取较早的 01:30（05:30Z），得到 %s", got.UTC())
	}
}

// 秋季回拨的重复时间取较早的一次；本地午夜被跳过时星期仍按当天计算。
func TestMaintWindowDSTAmbiguousAndMidnight(t *testing.T) {
	berlin, err1 := time.LoadLocation("Europe/Berlin")
	santiago, err2 := time.LoadLocation("America/Santiago")
	if err1 != nil || err2 != nil {
		t.Skip(err1, err2)
	}
	// 柏林 2027-10-31（周日）03:00 回拨到 02:00：02:30 出现两次，较早的是 00:30Z
	if got := wallClock(2027, 10, 31, 2, 30, berlin).UTC(); !got.Equal(time.Date(2027, 10, 31, 0, 30, 0, 0, time.UTC)) {
		t.Errorf("柏林回拨应取较早的 02:30（00:30Z），得到 %s", got)
	}
	day := MaintWindow{Kind: MaintWeekly, TimeZone: "Europe/Berlin", Days: []int{0}, Start: "02:30", End: "04:00"}
	if !day.ActiveAt(time.Date(2027, 10, 31, 0, 45, 0, 0, time.UTC)) {
		t.Error("第一次 02:45 时段应已开始")
	}
	night := MaintWindow{Kind: MaintWeekly, TimeZone: "Europe/Berlin", Days: []int{6}, Start: "22:00", End: "02:30"}
	if night.ActiveAt(time.Date(2027, 10, 31, 0, 45, 0, 0, time.UTC)) {
		t.Error("跨夜时段应在第一次 02:30 结束")
	}
	// 圣地亚哥 2027-09-05（周日）00:00 跳到 01:00
	noon := MaintWindow{Kind: MaintWeekly, TimeZone: "America/Santiago", Days: []int{0}, Start: "10:00", End: "14:00"}
	if !noon.ActiveAt(time.Date(2027, 9, 5, 12, 0, 0, 0, santiago)) {
		t.Error("午夜被跳过的周日中午应在时段内")
	}
	sat := MaintWindow{Kind: MaintWeekly, TimeZone: "America/Santiago", Days: []int{6}, Start: "22:00", End: "06:00"}
	if !sat.ActiveAt(time.Date(2027, 9, 5, 3, 0, 0, 0, santiago)) || sat.ActiveAt(time.Date(2027, 9, 5, 6, 30, 0, 0, santiago)) {
		t.Error("周六跨夜时段应覆盖到周日 06:00")
	}
}

// 等待重试、要到维护时段结束后才到期的离线通知，也在时段内取消（不受重试时间影响）。
func TestMaintenanceCancelsPendingRetry(t *testing.T) {
	t0 := time.Date(2026, 3, 2, 4, 0, 0, 0, time.UTC)
	a, clk := clockApp(t, t0)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	id, _ := addPrinter(t, a)
	pointChannelAt(t, a, srv.URL)
	for i := range OfflineAfter {
		ingest(t, a, id, nil, t0.Add(time.Duration(i)*time.Minute))
	}
	_ = a.st.Update(func(tx *bolt.Tx) error {
		ds, _ := listJSON[Delivery](tx, bOutbox)
		for _, d := range ds {
			d.NextAt = t0.Add(40 * time.Minute) // 模拟上次失败，40 分钟后重试
			if err := saveDelivery(tx, d); err != nil {
				return err
			}
		}
		return putJSON(tx, bMaint, "mw1", MaintWindow{ID: "mw1", Name: "x", Enabled: true, Kind: MaintOnce,
			From: t0.Add(10 * time.Minute), To: t0.Add(30 * time.Minute)})
	})
	clk.Set(t0.Add(20 * time.Minute))
	a.dispatchDue(context.Background())
	clk.Set(t0.Add(45 * time.Minute))
	a.dispatchDue(context.Background())
	if hits.Load() != 0 {
		t.Fatal("维护时段内应已取消，时段结束后不应再发送")
	}
	for _, d := range deliveries(a) {
		if d.State != DeliveryCancelled {
			t.Fatalf("应已取消：%+v", d)
		}
	}
}

// markFiringSent 把待发的告警通知标记为已发出（模拟发送成功）。
func markFiringSent(t *testing.T, a *App) {
	t.Helper()
	err := a.st.Update(func(tx *bolt.Tx) error {
		return updatePending(tx, func(d *Delivery) bool {
			if d.EventKind != EventFiring {
				return false
			}
			d.State, d.SentAt = DeliverySent, time.Now()
			return true
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

// 告警通知还没发出就恢复了：不发恢复通知（否则收到的是一条没头没尾的“已恢复”）。
func TestNoRecoveredWithoutFiringSent(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	setRule(t, a, RuleSupplyLow, func(r *Rule) { r.ForSamples = 1 })
	t0 := time.Now()
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0)
	ingest(t, a, id, snap(toner("Cyan", "cyan", 100)), t0.Add(time.Minute))
	for _, d := range deliveries(a) {
		if d.EventKind == EventRecovered {
			t.Fatalf("firing never sent, but recovered queued: %+v", d)
		}
	}
}

// 一小时内反复离线又恢复：第 4 次起不再发告警和恢复通知，安静一小时后恢复正常通知。
func TestFlapDamping(t *testing.T) {
	r := Rule{ID: "r", Kind: RuleOffline, Recovery: true}
	var prev AlertState
	now := time.Unix(1_700_000_000, 0)
	sent := 0
	for i := 0; i < 6; i++ {
		for _, ev := range []struct {
			k     string
			state string
		}{{EventFiring, AlertFiring}, {EventRecovered, AlertNormal}} {
			next := prev
			next.State = ev.state
			kinds := damp(&prev, &next, []string{ev.k}, now)
			sent += len(kinds)
			prev = next
			now = now.Add(5 * time.Minute)
		}
	}
	if sent != 2*maxFlaps {
		t.Fatalf("sent %d notifications, want %d", sent, 2*maxFlaps)
	}
	now = now.Add(2 * flapWindow)
	next := prev
	next.State = AlertFiring
	if k := damp(&prev, &next, []string{EventFiring}, now); len(k) != 1 {
		t.Fatal("damping should end after a quiet window")
	}
	_ = r
}

// 抖动中一直告警：抖动期过后补发一次告警；若期间已确认则不补发。
func TestFlapDampingOutageAfterWindow(t *testing.T) {
	for _, acked := range []bool{false, true} {
		now := time.Unix(1_700_000_000, 0)
		var prev AlertState
		for i := 0; i <= maxFlaps; i++ { // 第 maxFlaps+1 次告警进入抖动
			next := prev
			next.State, next.FiredAt = AlertFiring, now
			damp(&prev, &next, []string{EventFiring}, now)
			prev = next
			if i < maxFlaps {
				next = prev
				next.State = AlertNormal
				damp(&prev, &next, []string{EventRecovered}, now)
				prev = next
			}
			now = now.Add(time.Minute)
		}
		if !prev.Flapping {
			t.Fatal("expected flapping")
		}
		if acked {
			prev.AckedAt = now
		}
		early := prev
		if k := damp(&prev, &early, []string{EventReminder}, prev.FlapStart.Add(flapWindow+time.Second)); len(k) != 0 {
			t.Fatalf("catch-up must wait a full window after this firing, got %v", k)
		}
		next := prev
		got := damp(&prev, &next, []string{EventReminder}, now.Add(2*flapWindow))
		want := 1
		if acked {
			want = 0
		}
		if len(got) != want || next.Flapping != acked {
			t.Fatalf("acked=%v: got %v flapping=%v", acked, got, next.Flapping)
		}
		if acked {
			// 恢复时也不发通知（这次告警从未发出过）
			rec := next
			rec.State = AlertNormal
			if k := damp(&next, &rec, []string{EventRecovered}, now.Add(3*flapWindow)); len(k) != 0 {
				t.Fatalf("recovery after muted catch-up should be suppressed, got %v", k)
			}
		}
	}
}

// 告警通知正在发送时告警恢复：通知被取消、恢复通知跳过了这个渠道，但消息其实已经发出，
// 发送完成后应为该渠道补上恢复通知。
func TestRecoveryRestoredWhenCancelledMidSend(t *testing.T) {
	a := newTestApp(t)
	got, release := make(chan struct{}, 4), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- struct{}{}
		<-release
	}))
	defer srv.Close()
	id, _ := addPrinter(t, a)
	pointChannelAt(t, a, srv.URL)
	setRule(t, a, RuleSupplyLow, func(r *Rule) { r.ForSamples = 1 })
	t0 := time.Now()
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0)
	done := make(chan struct{})
	go func() { a.dispatchDue(context.Background()); close(done) }()
	select {
	case <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("firing not sent")
	}
	ingest(t, a, id, snap(toner("Cyan", "cyan", 100)), t0.Add(time.Minute))
	for _, d := range deliveries(a) {
		if d.EventKind == EventRecovered {
			t.Fatalf("recovered should be skipped while firing is in flight: %+v", d)
		}
	}
	close(release)
	<-done
	var firing, recovered int
	for _, d := range deliveries(a) {
		switch {
		case d.EventKind == EventFiring && d.State == DeliverySent:
			firing++
		case d.EventKind == EventRecovered && d.State == DeliveryPending:
			recovered++
		}
	}
	if firing != 1 || recovered != 1 {
		t.Fatalf("firing sent=%d recovered pending=%d, want 1/1", firing, recovered)
	}
}
