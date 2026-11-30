package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestEndToEnd(t *testing.T) {
	dev := &fakeDevice{percent: 10}
	a, err := New(testConfig(t.TempDir()), Options{Device: dev, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, fn := range []func(context.Context){a.runJobs, a.runDispatcher} {
		wg.Add(1)
		go func() { defer wg.Done(); fn(ctx) }()
	}
	defer func() { cancel(); wg.Wait() }()

	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	jar, _ := cookiejar.New(nil)
	c := &client{t: t, base: srv.URL + "/api/v1", hc: &http.Client{Jar: jar}}

	// 未登录
	if code := c.do("GET", "/printers", nil, nil); code != 401 {
		t.Fatalf("未登录应 401，得到 %d", code)
	}
	// 首次设置：令牌错误被拒绝
	tok, _ := a.SetupInfo()
	if code := c.do("POST", "/setup", map[string]string{"setup_token": "bad", "username": "admin", "password": "0123456789ab"}, nil); code != 400 {
		t.Fatalf("错误的设置令牌应 400，得到 %d", code)
	}
	var auth struct{ CSRF string }
	if code := c.do("POST", "/setup", map[string]string{"setup_token": tok, "username": "admin", "password": "0123456789ab"}, &auth); code != 201 {
		t.Fatalf("设置失败：%d", code)
	}
	if code := c.do("POST", "/setup", map[string]string{"setup_token": tok, "username": "x", "password": "0123456789ab"}, nil); code != 400 {
		t.Fatalf("只能设置一次，得到 %d", code)
	}

	// 没有 CSRF 令牌的修改请求被拒绝
	if code := c.do("POST", "/printers", map[string]string{"address": "10.0.0.5"}, nil); code != 403 {
		t.Fatalf("缺少 CSRF 应 403，得到 %d", code)
	}
	c.csrf = auth.CSRF

	// 其他网站发起的请求被拒绝
	req, _ := http.NewRequest("POST", c.base+"/polls", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", c.csrf)
	req.Header.Set("Origin", "http://evil.example")
	if resp, err := c.hc.Do(req); err != nil || resp.StatusCode != 403 {
		t.Fatalf("跨站请求应 403：%v %v", resp, err)
	}

	// 通知渠道：本地接收端，校验签名
	var (
		gotMu sync.Mutex
		got   []WebhookPayload
		fail  atomic.Bool
	)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Header.Get("X-PrinterBridge-Signature") != Sign("s3cret", r.Header.Get("X-PrinterBridge-Timestamp"), body) {
			w.WriteHeader(401)
			return
		}
		if fail.Load() {
			w.WriteHeader(503)
			return
		}
		var p WebhookPayload
		_ = json.Unmarshal(body, &p)
		gotMu.Lock()
		got = append(got, p)
		gotMu.Unlock()
	}))
	defer hook.Close()
	var ch channelView
	if code := c.do("POST", "/channels", map[string]any{"name": "测试", "url": hook.URL + "/x?key=secret", "secret": "s3cret", "enabled": true}, &ch); code != 201 {
		t.Fatalf("创建渠道失败：%d", code)
	}
	var chList []map[string]any
	c.do("GET", "/channels", nil, &chList)
	if b, _ := json.Marshal(chList); strings.Contains(string(b), "s3cret") || strings.Contains(string(b), "key=secret") {
		t.Fatal("接口不应返回通知地址或签名密钥明文")
	}
	var test struct{ OK bool }
	c.do("POST", "/channels/"+ch.ID+"/test", map[string]any{}, &test)
	if !test.OK {
		t.Fatal("测试通知应发送成功")
	}

	// 把渠道加到“余量不足”规则
	var rules []Rule
	c.do("GET", "/rules", nil, &rules)
	var low Rule
	for _, r := range rules {
		if r.Kind == RuleSupplyLow {
			low = r
		}
	}
	low.ChannelIDs = []string{ch.ID}
	body := map[string]any{"name": low.Name, "enabled": true, "threshold": 15, "clear": 20, "for_samples": 2,
		"repeat_every": "", "recovery": true, "channel_ids": low.ChannelIDs, "revision": low.Revision}
	if code := c.do("PUT", "/rules/"+low.ID, body, nil); code != 200 {
		t.Fatalf("保存规则失败：%d", code)
	}
	if code := c.do("PUT", "/rules/"+low.ID, body, nil); code != 409 {
		t.Fatalf("旧版本号应 409，得到 %d", code)
	}

	// 添加打印机（自动采集一次）
	var added struct{ Printer printerView }
	if code := c.do("POST", "/printers", map[string]string{"address": "10.0.0.5"}, &added); code != 201 {
		t.Fatalf("添加打印机失败：%d", code)
	}
	if code := c.do("POST", "/printers", map[string]string{"address": "10.0.0.5"}, nil); code != 409 {
		t.Fatalf("重复添加应 409，得到 %d", code)
	}
	id := added.Printer.ID
	pollAndWait := func() {
		t.Helper()
		var j Job
		waitFor(t, "排队", func() bool { return c.do("POST", "/polls", map[string]any{}, &j) == 202 })
		waitFor(t, "轮询完成", func() bool {
			jj, err := a.GetJob(j.ID)
			return err == nil && jj.State != JobQueued && jj.State != JobRunning
		})
	}
	waitFor(t, "首次采集", func() bool {
		var d struct{ Printer printerView }
		c.do("GET", "/printers/"+id, nil, &d)
		return d.Printer.Reachability == ReachReachable
	})
	pollAndWait() // 第 2 次低于 15%：告警
	var alerts []alertView
	c.do("GET", "/alerts", nil, &alerts)
	if len(alerts) != 1 || alerts[0].Subject == "" {
		t.Fatalf("应有 1 个耗材告警：%+v", alerts)
	}
	waitFor(t, "告警通知", func() bool {
		gotMu.Lock()
		defer gotMu.Unlock()
		return len(got) == 2 && got[1].State == EventFiring && got[1].Subject != nil && got[1].Subject.Percent == 10
	})

	// 历史
	var hist []seriesView
	c.do("GET", "/printers/"+id+"/history?days=1", nil, &hist)
	if len(hist) != 2 || len(hist[0].Points) == 0 {
		t.Fatalf("应有 2 个耗材的历史：%+v", hist)
	}

	// 更换耗材后恢复；接收端暂时故障，通知进入重试
	fail.Store(true)
	dev.set(100, false)
	pollAndWait()
	pollAndWait()
	c.do("GET", "/alerts", nil, &alerts)
	if len(alerts) != 0 {
		t.Fatalf("应已恢复：%+v", alerts)
	}
	var ds []Delivery
	waitFor(t, "发送失败后等待重试", func() bool {
		c.do("GET", "/deliveries", nil, &ds)
		return len(ds) > 0 && ds[0].EventKind == EventRecovered && ds[0].State == DeliveryPending && ds[0].Attempts >= 1
	})
	// 把重试时间提前，接收端恢复后应送达
	fail.Store(false)
	_ = a.st.Update(func(tx *bolt.Tx) error {
		d := ds[0]
		d.NextAt = time.Now()
		return saveDelivery(tx, d)
	})
	a.kickDispatcher()
	waitFor(t, "重试送达", func() bool {
		gotMu.Lock()
		defer gotMu.Unlock()
		return len(got) == 3 && got[2].State == EventRecovered
	})

	// API 令牌：只读令牌不能触发任务、不能读设置
	var rt, ot struct{ Token string }
	c.do("POST", "/tokens", map[string]string{"name": "ro", "scope": "read"}, &rt)
	c.do("POST", "/tokens", map[string]string{"name": "op", "scope": "operate"}, &ot)
	bc := &client{t: t, base: c.base, hc: &http.Client{}, auth: rt.Token}
	if code := bc.do("GET", "/printers", nil, nil); code != 200 {
		t.Fatalf("只读令牌应能读取：%d", code)
	}
	if code := bc.do("POST", "/polls", map[string]any{}, nil); code != 403 {
		t.Fatalf("只读令牌不能触发轮询：%d", code)
	}
	bc.auth = ot.Token
	if code := bc.do("GET", "/settings", nil, nil); code != 403 {
		t.Fatalf("令牌不能读设置：%d", code)
	}
	if code := bc.do("POST", "/polls", map[string]any{}, nil); code != 202 && code != 429 {
		t.Fatalf("operate 令牌应能触发轮询：%d", code)
	}
	bc.auth = ot.Token + "x"
	if code := bc.do("GET", "/printers", nil, nil); code != 401 {
		t.Fatalf("错误令牌应 401：%d", code)
	}

	// CSV 导出：UTF-8 BOM
	resp, err := c.hc.Get(c.base + "/exports/printers.csv")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) || !strings.Contains(string(raw), "10.0.0.5") {
		t.Fatalf("CSV 导出不正确：%q", raw[:min(len(raw), 80)])
	}

	// 离线：连续 3 次失败后告警
	dev.set(0, true)
	for range 3 {
		pollAndWait()
	}
	c.do("GET", "/alerts", nil, &alerts)
	var offline bool
	for _, al := range alerts {
		offline = offline || al.RuleKind == RuleOffline
	}
	if !offline {
		t.Fatalf("应有离线告警：%+v", alerts)
	}

	// 登出后会话失效
	if code := c.do("POST", "/auth/logout", map[string]any{}, nil); code != 204 {
		t.Fatalf("登出失败：%d", code)
	}
	if code := c.do("GET", "/printers", nil, nil); code != 401 {
		t.Fatalf("登出后应 401：%d", code)
	}
}
