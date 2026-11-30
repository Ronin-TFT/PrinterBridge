package server

import (
	"net/http"
	"strings"
	"testing"

	bolt "go.etcd.io/bbolt"
)

func bulkFixture(t *testing.T, a *App) (net1, net2, agent string) {
	t.Helper()
	net1, net2, agent = newID("p"), newID("p"), newID("p")
	err := a.st.Update(func(tx *bolt.Tx) error {
		for _, p := range []PrinterRecord{
			{ID: net1, Address: "10.0.0.1", Enabled: true, Group: "A"},
			{ID: net2, Address: "10.0.0.2", Enabled: true},
			{ID: agent, Address: "q", Enabled: true, Pending: true, Endpoint: Endpoint{Kind: EndpointAgentQueue}},
		} {
			if err := putJSON(tx, bPrinters, p.ID, p); err != nil {
				return err
			}
		}
		// 只适用于 A 组的规则，以及 net1 在这条规则下正在告警
		r := Rule{ID: "rA", Name: "A 组", Kind: RuleOffline, Enabled: true, Groups: []string{"A"}, ForSamples: 1}
		if err := putJSON(tx, bRules, r.ID, r); err != nil {
			return err
		}
		return putJSON(tx, bAlerts, "k1", AlertState{Key: "k1", RuleID: "rA", PrinterID: net1, State: AlertFiring, EpisodeID: "e1"})
	})
	if err != nil {
		t.Fatal(err)
	}
	return
}

func TestBulkPreviewThenApply(t *testing.T) {
	a := newTestApp(t)
	c := adminClient(t, a)
	n1, n2, ag := bulkFixture(t, a)

	var pre bulkResult
	if code := c.do("POST", "/printers/bulk", map[string]any{"ids": []string{n1, n2, ag, "missing", n1}, "action": "set_group", "group": " B ", "dry_run": true}, &pre); code != 200 {
		t.Fatalf("预览：%d", code)
	}
	if len(pre.Items) != 4 || pre.Summary[BulkChange] != 3 || pre.Summary[BulkNotFound] != 1 {
		t.Fatalf("预览结果不对：%+v", pre)
	}
	if pre.Items[0].AlertsClosed != 1 || pre.Items[0].From != "A" || pre.Items[0].To != "B" {
		t.Fatalf("应预览出关闭 1 个告警：%+v", pre.Items[0])
	}
	if len(states(t, a)) != 1 {
		t.Fatal("预览不应修改数据")
	}

	// 预览之后 n2 被别人改过：提交时它标为冲突、不修改
	var p2 PrinterRecord
	_ = a.st.Update(func(tx *bolt.Tx) error {
		_ = getJSON(tx, bPrinters, n2, &p2)
		p2.Revision++
		return putJSON(tx, bPrinters, n2, p2)
	})
	revs, effs := map[string]uint64{}, map[string]string{}
	for _, it := range pre.Items {
		revs[it.ID], effs[it.ID] = it.Revision, it.Effect
	}
	var res bulkResult
	if code := c.do("POST", "/printers/bulk", map[string]any{"ids": []string{n1, n2, ag}, "action": "set_group", "group": "B", "revisions": revs, "effects": effs}, &res); code != 200 {
		t.Fatalf("提交：%d", code)
	}
	if res.Summary[BulkChange] != 2 || res.Summary[BulkConflict] != 1 || res.Items[1].Result != BulkConflict {
		t.Fatalf("提交结果不对：%+v", res)
	}
	got, _ := a.getPrinter(n1)
	if got.Group != "B" {
		t.Fatalf("分组没改：%q", got.Group)
	}
	if got2, _ := a.getPrinter(n2); got2.Group != "" {
		t.Fatal("冲突的打印机不应修改")
	}
	if len(states(t, a)) != 0 {
		t.Fatal("不再适用的规则的告警应关闭")
	}

	// 没有预览的 revisions 时拒绝
	if code := c.do("POST", "/printers/bulk", map[string]any{"ids": []string{n1}, "action": "disable"}, nil); code != 400 {
		t.Fatalf("没有 revisions 应拒绝：%d", code)
	}
}

func TestBulkEnableApproveAndPoll(t *testing.T) {
	a := newTestApp(t)
	c := adminClient(t, a)
	n1, _, ag := bulkFixture(t, a)

	run := func(action string, ids ...string) bulkResult {
		var pre, res bulkResult
		c.do("POST", "/printers/bulk", map[string]any{"ids": ids, "action": action, "dry_run": true}, &pre)
		revs := map[string]uint64{}
		for _, it := range pre.Items {
			revs[it.ID] = it.Revision
		}
		if code := c.do("POST", "/printers/bulk", map[string]any{"ids": ids, "action": action, "revisions": revs}, &res); code != 200 {
			t.Fatalf("%s：%d", action, code)
		}
		return res
	}
	if r := run("disable", n1, ag); r.Items[0].Result != BulkChange || r.Items[1].Result != BulkSkipped {
		t.Fatalf("暂停：%+v", r)
	}
	if p, _ := a.getPrinter(n1); p.Enabled {
		t.Fatal("应已暂停")
	}
	if r := run("approve", n1, ag); r.Items[0].Result != BulkSkipped || r.Items[1].Result != BulkChange {
		t.Fatalf("批准：%+v", r)
	}
	if p, _ := a.getPrinter(ag); p.Pending {
		t.Fatal("应已批准")
	}
	if code := c.do("POST", "/printers/bulk", map[string]any{"ids": []string{n1}, "action": "delete", "dry_run": true}, nil); code != 400 {
		t.Fatalf("未知操作应拒绝：%d", code)
	}

	// 轮询选中的打印机：客户端队列跳过；只选了客户端队列时报错
	var pr struct {
		Job     Job `json:"job"`
		Skipped int `json:"skipped"`
	}
	if code := c.do("POST", "/polls", map[string]any{"printer_ids": []string{n1, ag}}, &pr); code != 202 {
		t.Fatalf("轮询选中：%d", code)
	}
	if pr.Skipped != 1 || len(pr.Job.PrinterIDs) != 1 || pr.Job.PrinterIDs[0] != n1 {
		t.Fatalf("轮询选中结果不对：%+v", pr)
	}
	if code := c.do("POST", "/polls", map[string]any{"printer_ids": []string{ag}}, nil); code != 400 {
		t.Fatalf("只有客户端队列应拒绝：%d", code)
	}
	// 有请求体但缺少 Content-Type：拒绝，而不是当作轮询全部
	req, _ := http.NewRequest("POST", c.base+"/polls", strings.NewReader(`{"printer_ids":["`+n1+`"]}`))
	req.Header.Set("X-CSRF-Token", c.csrf)
	if resp, err := c.hc.Do(req); err != nil || resp.StatusCode != 415 {
		t.Fatalf("缺少 Content-Type 应拒绝：%v %v", err, resp)
	} else {
		resp.Body.Close()
	}
	// 不带请求体仍是轮询全部
	var all Job
	if code := c.do("POST", "/polls", nil, &all); code != 202 || len(all.PrinterIDs) != 0 {
		t.Fatalf("轮询全部：%d %+v", code, all)
	}
}

// 预览之后别人改了规则的分组：设置分组会关闭的告警变了，不修改
func TestBulkGroupConflictsWhenEffectChanges(t *testing.T) {
	a := newTestApp(t)
	c := adminClient(t, a)
	n1, _, _ := bulkFixture(t, a)
	// 规则 rA 先改成适用于所有打印机：从 A 移到 B 不会关闭告警
	_ = a.st.Update(func(tx *bolt.Tx) error {
		return putJSON(tx, bRules, "rA", Rule{ID: "rA", Name: "全部", Kind: RuleOffline, Enabled: true, ForSamples: 1})
	})
	var pre bulkResult
	c.do("POST", "/printers/bulk", map[string]any{"ids": []string{n1}, "action": "set_group", "group": "B", "dry_run": true}, &pre)
	if pre.Items[0].AlertsClosed != 0 {
		t.Fatalf("预览不应关闭告警：%+v", pre.Items[0])
	}
	// 别人把规则限定为 A 组
	_ = a.st.Update(func(tx *bolt.Tx) error {
		return putJSON(tx, bRules, "rA", Rule{ID: "rA", Name: "A 组", Kind: RuleOffline, Enabled: true, Groups: []string{"A"}, ForSamples: 1})
	})
	var res bulkResult
	c.do("POST", "/printers/bulk", map[string]any{"ids": []string{n1}, "action": "set_group", "group": "B",
		"revisions": map[string]uint64{n1: pre.Items[0].Revision}, "effects": map[string]string{n1: pre.Items[0].Effect}}, &res)
	if res.Items[0].Result != BulkConflict {
		t.Fatalf("影响变了应标为冲突：%+v", res.Items[0])
	}
	if p, _ := a.getPrinter(n1); p.Group != "A" || len(states(t, a)) != 1 {
		t.Fatal("冲突时不应修改，也不应关闭告警")
	}
}
