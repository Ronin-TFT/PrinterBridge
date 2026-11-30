package server

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestSetupCheckCoverage(t *testing.T) {
	a := newTestApp(t)
	c := adminClient(t, a)
	err := a.st.Update(func(tx *bolt.Tx) error {
		// 默认规则：都不选渠道；另加一条只适用于 A 组、选了停用渠道的规则
		rules, _ := listJSON[Rule](tx, bRules)
		for _, r := range rules {
			r.ChannelIDs = nil
			_ = putJSON(tx, bRules, r.ID, r)
		}
		_ = putJSON(tx, bChannels, "ch-off", Channel{ID: "ch-off", Name: "停用的", Kind: "webhook"})
		_ = putJSON(tx, bChannels, "ch-on", Channel{ID: "ch-on", Name: "没人用", Kind: "webhook", Enabled: true})
		_ = putJSON(tx, bRules, "rA", Rule{ID: "rA", Name: "A 组", Kind: RuleOffline, Enabled: true, Groups: []string{"A"}, ChannelIDs: []string{"ch-off"}})
		_ = putJSON(tx, bPrinters, "p1", PrinterRecord{ID: "p1", Address: "10.0.0.1", Enabled: true, Group: "A", LastSuccessAt: time.Now()})
		return putJSON(tx, bPrinters, "p2", PrinterRecord{ID: "p2", Address: "10.0.0.2", Enabled: true})
	})
	if err != nil {
		t.Fatal(err)
	}
	var sc setupCheck
	if code := c.do("GET", "/notify/check", nil, &sc); code != 200 {
		t.Fatalf("检查：%d", code)
	}
	if sc.Printers != 2 || sc.PrintersCollected != 1 || sc.Channels != 2 || sc.ChannelsUsable != 1 {
		t.Fatalf("计数不对：%+v", sc)
	}
	if sc.RulesNotifying != 0 || len(sc.RulesDeadChannel) != 1 || len(sc.RulesNoChannel) == 0 {
		t.Fatalf("规则检查不对：%+v", sc)
	}
	if len(sc.ChannelsUnused) != 1 || sc.ChannelsUnused[0].ID != "ch-on" || len(sc.ChannelsUntested) != 1 {
		t.Fatalf("渠道检查不对：%+v", sc)
	}
	if sc.Uncovered != 2 {
		t.Fatalf("两台都没有会发通知的规则：%+v", sc)
	}

	// 选中可用渠道后：A 组规则覆盖 p1
	_ = a.st.Update(func(tx *bolt.Tx) error {
		return putJSON(tx, bRules, "rA", Rule{ID: "rA", Name: "A 组", Kind: RuleOffline, Enabled: true, Groups: []string{"A"}, ChannelIDs: []string{"ch-on"}})
	})
	sc, _ = a.setupCheck()
	// p1 离线有通知、耗材没有；p2 都没有
	if sc.RulesNotifying != 1 || sc.Uncovered != 2 || sc.UncoveredKinds[RuleOffline] != 1 || sc.UncoveredKinds[RuleSupplyLow] != 2 || len(sc.ChannelsUnused) != 0 {
		t.Fatalf("选中渠道后不对：%+v", sc)
	}

	// 待批准的客户端队列：计入 printers_pending，不算未覆盖
	_ = a.st.Update(func(tx *bolt.Tx) error {
		return putJSON(tx, bPrinters, "q1", PrinterRecord{ID: "q1", Address: "q", Enabled: true, Pending: true, Endpoint: Endpoint{Kind: EndpointAgentQueue}})
	})
	sc, _ = a.setupCheck()
	if sc.Printers != 3 || sc.PrintersPending != 1 || sc.Uncovered != 2 {
		t.Fatalf("待批准队列计数不对：%+v", sc)
	}
}

func TestExplainAlert(t *testing.T) {
	now := time.Now()
	uses := map[string]channelUse{
		"ok":  {ch: Channel{ID: "ok", Name: "群", Enabled: true}},
		"off": {ch: Channel{ID: "off", Name: "旧群"}, reason: "渠道“旧群”已停用"},
	}
	st := AlertState{EpisodeID: "e"}
	n := explainAlert(st, &Rule{Name: "R"}, false, uses, nil, false, now)
	if n.Level != "bad" || !strings.Contains(strings.Join(n.Reasons, ""), "没有选择通知渠道") {
		t.Fatalf("没有渠道：%+v", n)
	}
	n = explainAlert(st, &Rule{Name: "R", ChannelIDs: []string{"off", "gone"}}, false, uses, nil, false, now)
	if n.Level != "bad" || len(n.Reasons) != 2 {
		t.Fatalf("渠道都不可用：%+v", n)
	}
	n = explainAlert(st, &Rule{Name: "R", ChannelIDs: []string{"ok"}}, false, uses, &deliveryStats{Failed: 1, LastError: "HTTP 500"}, false, now)
	if n.Level != "bad" || !strings.Contains(strings.Join(n.Reasons, ""), "HTTP 500") {
		t.Fatalf("发送失败：%+v", n)
	}
	st.AckedAt = now
	n = explainAlert(st, &Rule{Name: "R", Kind: RuleOffline, ChannelIDs: []string{"ok"}}, true, uses, &deliveryStats{Sent: 2}, false, now)
	if n.Level != "ok" || len(n.Reasons) != 2 {
		t.Fatalf("已发出、已确认、维护中：%+v", n)
	}
}

func TestAlertsExplainOnlyForSessions(t *testing.T) {
	a := newTestApp(t)
	c := adminClient(t, a)
	id, _ := addPrinter(t, a)
	for i := 0; i < 3; i++ {
		ingest(t, a, id, snap(toner("Black", "black", 3)), time.Now().Add(time.Duration(i)*time.Minute))
	}
	var al []alertView
	if code := c.do("GET", "/alerts", nil, &al); code != 200 || len(al) == 0 {
		t.Fatalf("告警：%d %d", code, len(al))
	}
	if al[0].Notify == nil || al[0].Notify.Stats.Pending+al[0].Notify.Stats.Sent+al[0].Notify.Stats.Failed == 0 {
		t.Fatalf("应有通知说明：%+v", al[0].Notify)
	}
	_, full, err := a.CreateToken("r", ScopeRead, 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	tc := &client{t: t, base: c.base, hc: &http.Client{}, auth: full}
	al = nil
	if code := tc.do("GET", "/alerts", nil, &al); code != 200 || len(al) == 0 || al[0].Notify != nil {
		t.Fatalf("令牌不应拿到通知说明：%d %+v", code, al)
	}
}

func TestExplainPartialDelivery(t *testing.T) {
	uses := map[string]channelUse{"ok": {ch: Channel{ID: "ok", Name: "群", Enabled: true}}}
	n := explainAlert(AlertState{}, &Rule{Name: "R", ChannelIDs: []string{"ok"}}, false, uses, &deliveryStats{Sent: 1, Pending: 1}, false, time.Now())
	if n.Level != "warn" || !strings.Contains(n.Summary, "正在发送") {
		t.Fatalf("部分发出不应显示为成功：%+v", n)
	}
}

func TestRecordTestIgnoresChangedConfig(t *testing.T) {
	a := newTestApp(t)
	_ = a.st.Update(func(tx *bolt.Tx) error {
		return putJSON(tx, bChannels, "c", Channel{ID: "c", Name: "x", Kind: "webhook", Enabled: true, Revision: 2})
	})
	a.recordTest("c", 1, time.Now(), nil) // 测试期间渠道被修改（revision 1 → 2）
	var ch Channel
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bChannels, "c", &ch) })
	if ch.LastTestOK || !ch.LastTestAt.IsZero() {
		t.Fatalf("旧配置的测试结果不应记录：%+v", ch)
	}
	a.recordTest("c", 2, time.Now(), nil)
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bChannels, "c", &ch) })
	if !ch.LastTestOK {
		t.Fatal("应记录测试成功")
	}
}

func TestChannelOutcomeTracking(t *testing.T) {
	a := newTestApp(t)
	c := adminClient(t, a)
	var ch channelView
	if code := c.do("POST", "/channels", map[string]any{"kind": "webhook", "name": "x", "url": "https://a.example.com/h", "enabled": true}, &ch); code != 201 {
		t.Fatalf("创建渠道：%d", code)
	}
	note := func(rev uint64, at time.Time, err error, test bool) {
		_ = a.st.Update(func(tx *bolt.Tx) error { return noteOutcome(tx, ch.ID, rev, at, err, test) })
	}
	check := func() setupCheck {
		sc, err := a.setupCheck()
		if err != nil {
			t.Fatal(err)
		}
		return sc
	}
	t0 := time.Now()
	note(ch.Revision, t0, nil, false) // 真实通知发送成功
	if sc := check(); sc.ChannelsVerified != 1 || len(sc.ChannelsFailing) != 0 {
		t.Fatalf("发送成功后应算确认：%+v", sc)
	}
	note(ch.Revision, t0.Add(time.Minute), errors.New("HTTP 500"), true) // 之后测试失败
	if sc := check(); len(sc.ChannelsFailing) != 1 {
		t.Fatalf("最近一次测试失败应标为失败：%+v", sc)
	}
	note(ch.Revision, t0.Add(2*time.Minute), nil, false)
	if sc := check(); len(sc.ChannelsFailing) != 0 {
		t.Fatalf("之后发送成功应不再标为失败：%+v", sc)
	}
	note(ch.Revision, t0.Add(30*time.Second), errors.New("晚提交的旧失败"), true) // 较早完成、较晚提交的结果不覆盖较新的
	if sc := check(); len(sc.ChannelsFailing) != 0 {
		t.Fatalf("较早完成的失败不应盖过较晚的成功：%+v", sc)
	}
	var cur Channel
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bChannels, ch.ID, &cur) })
	if !cur.LastTestAt.Equal(t0.Add(time.Minute)) || cur.LastTestOK {
		t.Fatalf("较早完成的测试不应覆盖较晚的测试结果：%+v", cur)
	}
	note(ch.Revision-1, t0.Add(3*time.Minute), errors.New("旧配置"), false) // 旧配置的结果不记录
	if sc := check(); len(sc.ChannelsFailing) != 0 {
		t.Fatalf("旧配置的结果不应记录：%+v", sc)
	}

	// 改了地址：之前的结果都不算数，需要重新确认
	var upd channelView
	if code := c.do("PUT", "/channels/"+ch.ID, map[string]any{"name": "x", "url": "https://b.example.com/h", "enabled": true, "revision": ch.Revision}, &upd); code != 200 {
		t.Fatalf("修改渠道：%d", code)
	}
	if sc := check(); sc.ChannelsVerified != 0 || len(sc.ChannelsUntested) != 1 {
		t.Fatalf("改地址后应重新确认：%+v", sc)
	}
	// 只改名称：结果保留
	note(upd.Revision, t0.Add(4*time.Minute), nil, true)
	if code := c.do("PUT", "/channels/"+ch.ID, map[string]any{"name": "y", "enabled": true, "revision": upd.Revision}, nil); code != 200 {
		t.Fatalf("改名称：%d", code)
	}
	if sc := check(); sc.ChannelsVerified != 1 {
		t.Fatalf("只改名称不应清除确认：%+v", sc)
	}
}

// 提交和原来一样的地址或密钥（界面重新填写）不算修改，不清除发送结果
func TestResubmitSameURLKeepsOutcome(t *testing.T) {
	a := newTestApp(t)
	c := adminClient(t, a)
	var ch channelView
	c.do("POST", "/channels", map[string]any{"kind": "webhook", "name": "x", "url": "https://a.example.com/h", "secret": "k", "enabled": true}, &ch)
	_ = a.st.Update(func(tx *bolt.Tx) error { return noteOutcome(tx, ch.ID, ch.Revision, time.Now(), nil, true) })
	if code := c.do("PUT", "/channels/"+ch.ID, map[string]any{"name": "x", "url": "https://a.example.com/h", "secret": "k", "enabled": true, "revision": ch.Revision}, nil); code != 200 {
		t.Fatalf("修改：%d", code)
	}
	if sc, _ := a.setupCheck(); sc.ChannelsVerified != 1 {
		t.Fatalf("地址和密钥没变，应保留确认：%+v", sc)
	}
}

// 通知记录太多、没有检查到告警开始时：显示“无法确定”，而不是“没有发出”
func TestEpisodeStatsTruncated(t *testing.T) {
	a := newTestApp(t)
	t0 := time.Now().Add(-time.Hour)
	_ = a.st.Update(func(tx *bolt.Tx) error {
		_ = saveDelivery(tx, Delivery{ID: "old", EpisodeID: "e1", ChannelID: "c", State: DeliverySent, CreatedAt: t0, SentAt: t0})
		for i := 0; i < 5; i++ {
			at := t0.Add(time.Duration(i+1) * time.Minute)
			_ = saveDelivery(tx, Delivery{ID: "n" + string(rune('a'+i)), EpisodeID: "other", ChannelID: "c", State: DeliverySent, CreatedAt: at, SentAt: at})
		}
		return nil
	})
	_ = a.st.View(func(tx *bolt.Tx) error {
		st, complete, _ := episodeStats(tx, map[string]bool{"e1": true}, t0.Add(-time.Minute), 100)
		if !complete || st["e1"] == nil || st["e1"].Sent != 1 {
			t.Fatalf("检查到告警开始时应找到记录：%v %+v", complete, st)
		}
		st, complete, cutoff := episodeStats(tx, map[string]bool{"e1": true}, t0.Add(-time.Minute), 3)
		if complete || st["e1"] != nil || !cutoff.After(t0) {
			t.Fatalf("超过上限应标为不完整：%v %+v %v", complete, st, cutoff)
		}
		return nil
	})
	uses := map[string]channelUse{"ok": {ch: Channel{ID: "ok", Name: "群", Enabled: true}}}
	n := explainAlert(AlertState{}, &Rule{Name: "R", ChannelIDs: []string{"ok"}}, false, uses, nil, true, time.Now())
	if n.Level != "warn" || !strings.Contains(n.Summary, "无法确定") {
		t.Fatalf("记录不完整时不应说没有发出：%+v", n)
	}
	// 渠道现在已停用：仍然不下“没有发出”的结论，停用作为原因列出
	off := map[string]channelUse{"off": {ch: Channel{ID: "off", Name: "旧群"}, reason: "渠道“旧群”已停用"}}
	n = explainAlert(AlertState{}, &Rule{Name: "R", ChannelIDs: []string{"off"}}, false, off, nil, true, time.Now())
	if n.Level != "warn" || !strings.Contains(n.Summary, "无法确定") || !strings.Contains(strings.Join(n.Reasons, ""), "已停用") {
		t.Fatalf("记录不完整、渠道停用：%+v", n)
	}
	// 只找到最近失败、取消的记录：更早可能发出过，也不下结论
	n = explainAlert(AlertState{}, &Rule{Name: "R", ChannelIDs: []string{"ok"}}, false, uses, &deliveryStats{Failed: 1, Cancelled: 1, LastError: "HTTP 500"}, true, time.Now())
	if n.Level != "warn" || !strings.Contains(n.Summary, "无法确定") {
		t.Fatalf("记录不完整、只有失败记录：%+v", n)
	}
	// 记录完整时照常判断
	n = explainAlert(AlertState{}, &Rule{Name: "R", ChannelIDs: []string{"off"}}, false, off, nil, false, time.Now())
	if n.Level != "bad" {
		t.Fatalf("记录完整、渠道停用应为没有发出：%+v", n)
	}
}
