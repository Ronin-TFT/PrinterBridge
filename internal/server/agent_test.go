package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/agent"
	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// newAgentApp 启动一个“服务器自己提供 HTTPS”的测试实例（证书由 httptest 提供）。
func newAgentApp(t *testing.T) (*App, *httptest.Server, string, *fakeClock) {
	t.Helper()
	clk := newClock(time.Now())
	a := newTestApp(t, withClock(clk), withConfig(func(c *Config) {
		c.Server.TLSCert, c.Server.TLSKey = "unused-cert.pem", "unused-key.pem"
	}))
	srv := httptest.NewTLSServer(a.Handler())
	t.Cleanup(srv.Close)
	h := sha256.Sum256(srv.Certificate().RawSubjectPublicKeyInfo)
	return a, srv, "sha256:" + hex.EncodeToString(h[:]), clk
}

func enrollClient(t *testing.T, a *App, srv *httptest.Server, fp string) *agent.Client {
	t.Helper()
	_, code, err := a.CreateEnrollCode("前台电脑", "admin")
	if err != nil {
		t.Fatal(err)
	}
	hc, err := agent.NewHTTPClient(fp, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	cl := &agent.Client{Server: srv.URL, HTTP: hc}
	resp, err := cl.Enroll(context.Background(), agentproto.EnrollRequest{Code: code, Hostname: "pc1"})
	if err != nil {
		t.Fatal(err)
	}
	cl.AgentID, cl.Key = resp.AgentID, resp.AgentKey
	return cl
}

type fakeCollector struct {
	mu       sync.Mutex
	queues   []agentproto.Queue
	complete bool
}

func (f *fakeCollector) set(complete bool, qs ...agentproto.Queue) {
	f.mu.Lock()
	f.queues, f.complete = qs, complete
	f.mu.Unlock()
}

func (f *fakeCollector) Collect(context.Context) ([]agentproto.Queue, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]agentproto.Queue(nil), f.queues...), f.complete, nil
}

func usbQueue(pct int, status string) agentproto.Queue {
	return agentproto.Queue{Key: "HP_USB", DisplayName: "前台 HP", Driver: "HP LaserJet M110w",
		IEEE1284ID: "MFG:HP;MDL:LaserJet M110w;SN:ABC123;", Status: status,
		Supplies:         []agentproto.Supply{{Name: "Black Toner", Color: "black", Type: "tonerCartridge", Level: pct, Capacity: 100, Unit: "percent"}},
		SuppliesComplete: true}
}

func newRunner(t *testing.T, cl *agent.Client, coll agent.Collector) *agent.Runner {
	t.Helper()
	st := &agent.Store{Dir: t.TempDir()}
	if err := st.SaveEnrollment(agent.Config{Server: cl.Server, AgentID: cl.AgentID}, cl.Key); err != nil {
		t.Fatal(err)
	}
	r := &agent.Runner{Store: st, Client: cl, Collector: coll, Log: quietLog(), Interval: time.Minute}
	if err := r.Init(); err != nil {
		t.Fatal(err)
	}
	return r
}

func agentRecord(t *testing.T, a *App, agentID, key string) (PrinterRecord, bool) {
	t.Helper()
	var rec PrinterRecord
	_, addr := agentAddress(agentID, key)
	err := a.st.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(bAddr).Get([]byte(addr))
		if v == nil {
			return ErrNotFound
		}
		return getJSON(tx, bPrinters, string(v), &rec)
	})
	return rec, err == nil
}

func getAgent(t *testing.T, a *App, id string) Agent {
	t.Helper()
	var ag Agent
	if err := a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bAgents, id, &ag) }); err != nil {
		t.Fatal(err)
	}
	return ag
}

func alertCount(t *testing.T, a *App, printerID string) int {
	t.Helper()
	n := 0
	_ = a.st.View(func(tx *bolt.Tx) error {
		sts, _ := listJSON[AlertState](tx, bAlerts)
		for _, s := range sts {
			if s.PrinterID == printerID && s.State == AlertFiring {
				n++
			}
		}
		return nil
	})
	return n
}

func adminCall(t *testing.T, a *App, method, path, body string) (int, string) {
	t.Helper()
	tok, _ := a.SetupInfo()
	var u User
	var err error
	if tok != "" {
		if u, err = a.Setup(tok, "admin", "admin-password-1"); err != nil {
			t.Fatal(err)
		}
	} else {
		_ = a.st.View(func(tx *bolt.Tx) error {
			us, _ := listJSON[User](tx, bUsers)
			u = us[0]
			return nil
		})
	}
	sess, csrf, err := a.newSession(u.ID, u.Hash)
	if err != nil {
		t.Fatal(err)
	}
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
	} else {
		rd = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rd)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-CSRF-Token", csrf)
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sess})
	rr := httptest.NewRecorder()
	a.Handler().ServeHTTP(rr, req)
	return rr.Code, rr.Body.String()
}

// 完整流程：注册 → 上报（自动加入、待批准、不告警）→ 批准后告警 → 补传 → 吊销后停止。
func TestAgentEndToEnd(t *testing.T) {
	a, srv, fp, clk := newAgentApp(t)
	ctx := context.Background()
	cl := enrollClient(t, a, srv, fp)
	coll := &fakeCollector{}
	coll.set(true, usbQueue(5, agentproto.StatusIdle))
	r := newRunner(t, cl, coll)

	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	rec, ok := agentRecord(t, a, cl.AgentID, "HP_USB")
	if !ok {
		t.Fatal("上报后应自动加入队列")
	}
	if !rec.Pending || rec.Reachability != ReachReachable || rec.Latest == nil || rec.Latest.Model != "HP LaserJet M110w" ||
		rec.Serial != "ABC123" || rec.DisplayName != "前台 HP" {
		t.Fatalf("记录：%+v", rec)
	}
	if len(rec.Latest.Supplies) != 1 || rec.Latest.Supplies[0].Percent != 5 || rec.DataQuality != QualityComplete {
		t.Fatalf("耗材：%+v %s", rec.Latest.Supplies, rec.DataQuality)
	}
	if ag := getAgent(t, a, cl.AgentID); ag.LastSeq != 1 || ag.Name != "前台电脑" {
		t.Fatalf("客户端：%+v", ag)
	}
	clk.Add(31 * time.Second)
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if n := alertCount(t, a, rec.ID); n != 0 {
		t.Fatalf("待批准的队列不应告警：%d", n)
	}
	// 服务器不能主动读取客户端队列
	if code, _ := adminCall(t, a, "POST", "/api/v1/printers/"+rec.ID+"/poll", ""); code != 409 {
		t.Fatalf("手动读取应返回 409，得到 %d", code)
	}
	rec, _ = agentRecord(t, a, cl.AgentID, "HP_USB")
	if code, body := adminCall(t, a, "POST", "/api/v1/printers/"+rec.ID+"/approve", `{"revision":`+jsonNum(rec.Revision)+`}`); code != 200 {
		t.Fatalf("批准：%d %s", code, body)
	}
	for range 2 {
		clk.Add(31 * time.Second)
		if err := r.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if n := alertCount(t, a, rec.ID); n != 1 {
		t.Fatalf("批准后余量 5%% 应告警，得到 %d 个", n)
	}

	// 管理接口
	code, body := adminCall(t, a, "GET", "/api/v1/agents", "")
	if code != 200 || !strings.Contains(body, cl.AgentID) || !strings.Contains(body, `"queues":1`) || strings.Contains(body, "key_hash") {
		t.Fatalf("客户端列表：%d %s", code, body)
	}

	// 吊销：之后的请求 401，客户端停止并标记需要重新注册
	if code, _ := adminCall(t, a, "POST", "/api/v1/agents/"+cl.AgentID+"/revoke", ""); code != 204 {
		t.Fatalf("吊销：%d", code)
	}
	clk.Add(31 * time.Second)
	if err := r.Tick(ctx); !errors.Is(err, agent.ErrReenroll) {
		t.Fatalf("吊销后应要求重新注册：%v", err)
	}
	if err := r.Init(); !errors.Is(err, agent.ErrReenroll) {
		t.Fatalf("重新启动也应拒绝运行：%v", err)
	}
}

func jsonNum(n uint64) string { b, _ := json.Marshal(n); return string(b) }

// 序号规则：重复、冲突、跳号、空缺。
func TestAgentSequencing(t *testing.T) {
	a, srv, fp, _ := newAgentApp(t)
	cl := enrollClient(t, a, srv, fp)
	id := cl.AgentID
	now := time.Now().UTC()
	content := func(seq uint64, pct int) agentproto.Report {
		q := usbQueue(pct, agentproto.StatusIdle)
		q.ObservedAt = now
		return agentproto.Report{Content: agentproto.Content{Seq: seq, BootID: "b1", InventoryComplete: true, Queues: []agentproto.Queue{q}}}
	}
	seqErr := func(_ agentproto.AckResponse, err error) *seqError {
		var se *seqError
		if !errors.As(err, &se) {
			t.Fatalf("应返回序号错误：%v", err)
		}
		return se
	}
	r1 := content(1, 50)
	if ack, err := a.AgentReport(id, &r1); err != nil || ack.Status != "ok" || ack.HistoryOnly != 1 {
		t.Fatalf("第 1 次（没有 nonce，只记入历史）：%+v %v", ack, err)
	}
	if _, ok := agentRecord(t, a, id, "HP_USB"); ok {
		t.Fatal("只记入历史的上报不应新建队列")
	}
	// 同一序号、同样内容（信封不同）：重复
	r1b := r1
	r1b.Nonce, r1b.AgeMS = "different", map[string]int64{"HP_USB": 5}
	if ack, err := a.AgentReport(id, &r1b); err != nil || ack.Status != "duplicate" {
		t.Fatalf("重复上报：%+v %v", ack, err)
	}
	// 同一序号、内容不同：冲突
	r1c := content(1, 49)
	if se := seqErr(a.AgentReport(id, &r1c)); se.Code != agentproto.CodeConflict || se.Expected != 2 {
		t.Fatalf("冲突：%+v", se)
	}
	// 跳号
	r5 := content(5, 50)
	if se := seqErr(a.AgentReport(id, &r5)); se.Code != agentproto.CodeOutOfOrder || se.Expected != 2 {
		t.Fatalf("跳号：%+v", se)
	}
	// 空缺：必须从 last+1 开始，跨度有限
	if se := seqErr(a.AgentGap(id, agentproto.Gap{From: 3, To: 4})); se.Expected != 2 {
		t.Fatal("空缺不从 last+1 开始应拒绝")
	}
	var ae *apiError
	if _, err := a.AgentGap(id, agentproto.Gap{From: 2, To: 2 + agentproto.MaxGapSpan}); !errors.As(err, &ae) || ae.Status != 400 {
		t.Fatalf("空缺过长应拒绝：%v", err)
	}
	if _, err := a.AgentGap(id, agentproto.Gap{From: 2, To: ^uint64(0)}); !errors.As(err, &ae) {
		t.Fatalf("空缺到最大序号应拒绝：%v", err)
	}
	if ack, err := a.AgentGap(id, agentproto.Gap{From: 2, To: 4}); err != nil || ack.LastSeq != 4 {
		t.Fatalf("空缺：%+v %v", ack, err)
	}
	if ack, err := a.AgentGap(id, agentproto.Gap{From: 2, To: 4}); err != nil || ack.Status != "duplicate" {
		t.Fatalf("重发相同空缺应为重复：%+v %v", ack, err)
	}
	if se := seqErr(a.AgentGap(id, agentproto.Gap{From: 2, To: 3})); se.Expected != 5 {
		t.Fatal("与已记录空缺不同应返回 409")
	}
	// 被空缺覆盖的序号再上报：冲突
	r3 := content(3, 50)
	if se := seqErr(a.AgentReport(id, &r3)); se.Code != agentproto.CodeConflict {
		t.Fatalf("被空缺覆盖：%+v", se)
	}
	// 有效 nonce + 已知年龄：新鲜，新建待批准的队列
	n, err := a.IssueNonce(id)
	if err != nil {
		t.Fatal(err)
	}
	r5.Nonce, r5.AgeMS = n, map[string]int64{"HP_USB": 1000}
	if ack, err := a.AgentReport(id, &r5); err != nil || ack.Fresh != 1 {
		t.Fatalf("新鲜上报：%+v %v", ack, err)
	}
	if rec, ok := agentRecord(t, a, id, "HP_USB"); !ok || !rec.Pending {
		t.Fatal("新鲜上报应新建待批准的队列")
	}
	// nonce 只能用一次
	r6 := content(6, 40)
	r6.Nonce, r6.AgeMS = n, map[string]int64{"HP_USB": 1000}
	if ack, err := a.AgentReport(id, &r6); err != nil || ack.Fresh != 0 || ack.HistoryOnly != 1 {
		t.Fatalf("重复使用 nonce 应只记入历史：%+v %v", ack, err)
	}
	// 年龄超过 2 × 上报间隔：只记入历史
	n2, _ := a.IssueNonce(id)
	r7 := content(7, 40)
	r7.Nonce, r7.AgeMS = n2, map[string]int64{"HP_USB": int64(3 * time.Minute / time.Millisecond)}
	if ack, err := a.AgentReport(id, &r7); err != nil || ack.Fresh != 0 {
		t.Fatalf("过期的观测应只记入历史：%+v %v", ack, err)
	}
	// 另一个客户端的 nonce 无效
	other := enrollClient(t, a, srv, fp)
	n3, _ := a.IssueNonce(other.AgentID)
	r8 := content(8, 40)
	r8.Nonce, r8.AgeMS = n3, map[string]int64{"HP_USB": 10}
	if ack, err := a.AgentReport(id, &r8); err != nil || ack.Fresh != 0 {
		t.Fatalf("其他客户端的 nonce 不应生效：%+v %v", ack, err)
	}
	// 最大序号拒绝
	bad := content(^uint64(0), 1)
	if err := bad.Validate(); err == nil {
		t.Fatal("seq == MaxUint64 应拒绝")
	}
}

// 补传按原序号幂等，只写入历史；超过 1 小时的丢弃。
func TestAgentHistoryUpload(t *testing.T) {
	a, srv, fp, clk := newAgentApp(t)
	cl := enrollClient(t, a, srv, fp)
	id := cl.AgentID
	n, _ := a.IssueNonce(id)
	q := usbQueue(60, agentproto.StatusIdle)
	q.ObservedAt = clk.Now()
	rep := agentproto.Report{Content: agentproto.Content{Seq: 1, BootID: "b1", Queues: []agentproto.Queue{q}}, Nonce: n,
		AgeMS: map[string]int64{"HP_USB": 0}}
	if _, err := a.AgentReport(id, &rep); err != nil {
		t.Fatal(err)
	}
	rec, _ := agentRecord(t, a, id, "HP_USB")
	slot := rec.Slots[0].ID
	old := usbQueue(70, agentproto.StatusIdle)
	old.ObservedAt = clk.Now().Add(-10 * time.Minute)
	h := &agentproto.History{Seq: 9, BootID: "b0", Queues: []agentproto.Queue{old}}
	if ack, err := a.AgentHistory(id, h); err != nil || ack.Status != "ok" || ack.HistoryOnly != 1 {
		t.Fatalf("补传：%+v %v", ack, err)
	}
	if ack, err := a.AgentHistory(id, h); err != nil || ack.Status != "duplicate" {
		t.Fatalf("重复补传：%+v %v", ack, err)
	}
	expired := usbQueue(80, agentproto.StatusIdle)
	expired.ObservedAt = clk.Now().Add(-2 * time.Hour)
	if ack, err := a.AgentHistory(id, &agentproto.History{Seq: 10, BootID: "b0", Queues: []agentproto.Queue{expired}}); err != nil || ack.HistoryOnly != 0 {
		t.Fatalf("超过 1 小时应丢弃：%+v %v", ack, err)
	}
	pts, err := a.st.History(rec.ID, slot, clk.Now().Add(-3*time.Hour), clk.Now().Add(time.Minute), 0)
	if err != nil || len(pts) != 2 || pts[0].Percent != 70 || pts[1].Percent != 60 {
		t.Fatalf("历史：%+v %v", pts, err)
	}
	after, _ := agentRecord(t, a, id, "HP_USB")
	if after.Latest.Supplies[0].Percent != 60 || after.Revision != rec.Revision {
		t.Fatal("补传不应改变当前状态")
	}
}

// 超过 3 × 上报间隔没有新鲜数据：无法连接；客户端报告脱机、队列消失：计入失败。
func TestAgentStalenessAndGone(t *testing.T) {
	a, srv, fp, clk := newAgentApp(t)
	cl := enrollClient(t, a, srv, fp)
	id := cl.AgentID
	seq := uint64(0)
	send := func(complete bool, qs ...agentproto.Queue) agentproto.AckResponse {
		t.Helper()
		seq++
		n, _ := a.IssueNonce(id)
		ages := map[string]int64{}
		for i := range qs {
			qs[i].ObservedAt = clk.Now()
			ages[qs[i].Key] = 0
		}
		zero := int64(0)
		rep := agentproto.Report{Content: agentproto.Content{Seq: seq, BootID: "b1", InventoryComplete: complete, Queues: qs},
			Nonce: n, AgeMS: ages, InventoryAgeMS: &zero}
		ack, err := a.AgentReport(id, &rep)
		if err != nil {
			t.Fatal(err)
		}
		return ack
	}
	send(true, usbQueue(50, agentproto.StatusIdle))
	rec, _ := agentRecord(t, a, id, "HP_USB")
	if rec.Reachability != ReachReachable {
		t.Fatalf("应为可连接：%s", rec.Reachability)
	}
	// 心跳不改变队列状态；超时后标记无法连接
	clk.Add(2 * time.Minute)
	_ = a.agentStaleness()
	if rec, _ = agentRecord(t, a, id, "HP_USB"); rec.Reachability != ReachReachable {
		t.Fatal("未超过 3 × 间隔不应标记")
	}
	clk.Add(2 * time.Minute)
	_ = a.agentStaleness()
	if rec, _ = agentRecord(t, a, id, "HP_USB"); rec.Reachability != ReachUnreachable || rec.FailureCount != 1 {
		t.Fatalf("超时后应为无法连接：%s %d", rec.Reachability, rec.FailureCount)
	}
	_ = a.agentStaleness()
	if rec, _ = agentRecord(t, a, id, "HP_USB"); rec.FailureCount != 1 {
		t.Fatal("同一个间隔内不应重复计数")
	}
	// 新鲜数据恢复
	send(true, usbQueue(50, agentproto.StatusIdle))
	if rec, _ = agentRecord(t, a, id, "HP_USB"); rec.Reachability != ReachReachable || rec.FailureCount != 0 {
		t.Fatal("新鲜数据应恢复")
	}
	// 本机报告脱机：计入失败
	send(true, usbQueue(50, agentproto.StatusOffline))
	if rec, _ = agentRecord(t, a, id, "HP_USB"); rec.FailureCount != 1 || !strings.Contains(rec.LastError, "脱机") ||
		rec.Latest.Status != model.StatusOffline {
		t.Fatalf("脱机：%d %q", rec.FailureCount, rec.LastError)
	}
	// 不完整的清单里没有出现：不算消失
	send(false)
	if rec, _ = agentRecord(t, a, id, "HP_USB"); rec.FailureCount != 1 {
		t.Fatal("不完整的清单不应作为消失的依据")
	}
	send(true)
	if rec, _ = agentRecord(t, a, id, "HP_USB"); rec.FailureCount != 2 || !strings.Contains(rec.LastError, "没有这个打印队列") {
		t.Fatalf("完整清单中消失：%d %q", rec.FailureCount, rec.LastError)
	}
}

// 客户端接口的启用条件和请求检查。
func TestAgentRouteGuards(t *testing.T) {
	plain := newTestApp(t)
	srv := httptest.NewServer(plain.Handler())
	defer srv.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/agent/v1/enroll", strings.NewReader(`{"code":"x"}`))
	req.Header.Set(agentproto.HeaderProtocol, agentproto.ProtocolVersion)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("没有 HTTPS 时客户端接口应关闭：%d", resp.StatusCode)
	}
	if code, _ := adminCall(t, plain, "POST", "/api/v1/agents/enroll-codes", `{}`); code != 409 {
		t.Fatalf("没有 HTTPS 时不应生成注册码：%d", code)
	}

	a, tsrv, fp, _ := newAgentApp(t)
	cl := enrollClient(t, a, tsrv, fp)
	call := func(path string, hdr map[string]string, body string) int {
		req, _ := http.NewRequest("POST", tsrv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := tsrv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	auth := agentproto.AuthScheme + " " + cl.AgentID + ":" + cl.Key
	ok := map[string]string{agentproto.HeaderProtocol: "1", "Authorization": auth}
	if c := call("/agent/v1/nonce", ok, "{}"); c != 200 {
		t.Fatalf("正常请求：%d", c)
	}
	if c := call("/agent/v1/nonce", map[string]string{agentproto.HeaderProtocol: "2", "Authorization": auth}, "{}"); c != 400 {
		t.Fatalf("协议版本不一致应拒绝：%d", c)
	}
	if c := call("/agent/v1/nonce", map[string]string{agentproto.HeaderProtocol: "1", "Authorization": auth, "Origin": tsrv.URL}, "{}"); c != 403 {
		t.Fatalf("浏览器请求应拒绝：%d", c)
	}
	if c := call("/agent/v1/nonce", map[string]string{agentproto.HeaderProtocol: "1", "Authorization": "Bearer pb_x_y"}, "{}"); c != 401 {
		t.Fatalf("API 令牌不能用于客户端接口：%d", c)
	}
	if c := call("/agent/v1/nonce", map[string]string{agentproto.HeaderProtocol: "1", "Authorization": agentproto.AuthScheme + " " + cl.AgentID + ":wrong"}, "{}"); c != 401 {
		t.Fatalf("错误的密钥：%d", c)
	}
	big := `{"seq":1,"boot_id":"b","inventory_complete":false,"captured_mono_ms":0,"queues":[],"pad":"` + strings.Repeat("x", agentproto.MaxReportBytes) + `"}`
	if c := call("/agent/v1/report", ok, big); c != 413 {
		t.Fatalf("超过 256 KB 应拒绝：%d", c)
	}
	// 注册码只能用一次；错误的注册码按来源限制尝试次数
	_, code, _ := a.CreateEnrollCode("", "admin")
	if _, err := a.Enroll(agentproto.EnrollRequest{Code: code}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Enroll(agentproto.EnrollRequest{Code: code}); !errors.Is(err, errBadEnroll) {
		t.Fatalf("注册码应只能用一次：%v", err)
	}
	for i := 0; i < 6; i++ {
		call("/agent/v1/enroll", map[string]string{agentproto.HeaderProtocol: "1"}, `{"code":"0000-0000-0000-0000-0000-0000-0000-0000"}`)
	}
	if c := call("/agent/v1/enroll", map[string]string{agentproto.HeaderProtocol: "1"}, `{"code":"x"}`); c != 429 {
		t.Fatalf("多次失败后应限制：%d", c)
	}
}

// 注册码过期后不能使用。
func TestEnrollCodeExpiry(t *testing.T) {
	a, _, _, clk := newAgentApp(t)
	_, code, _ := a.CreateEnrollCode("", "admin")
	clk.Add(EnrollCodeTTL + time.Second)
	if _, err := a.Enroll(agentproto.EnrollRequest{Code: code}); !errors.Is(err, errBadEnroll) {
		t.Fatalf("过期的注册码应拒绝：%v", err)
	}
	if cs, _ := a.EnrollCodes(); len(cs) != 0 {
		t.Fatal("过期的注册码应被清理")
	}
}

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// 断网期间的积压：重新连上后先发空缺 + 最新的实时上报，积压内容经补传写入历史；
// 重启后旧进程的未确认上报改为空缺；本地状态丢失后按服务器记录对齐。
func TestAgentBacklogRestartStateLoss(t *testing.T) {
	a, srv, fp, clk := newAgentApp(t)
	ctx := context.Background()
	cl := enrollClient(t, a, srv, fp)
	coll := &fakeCollector{}
	r := newRunner(t, cl, coll)
	good := cl.HTTP
	down := &http.Client{Transport: rtFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("网络断开") })}

	cl.HTTP = down
	for i, pct := range []int{90, 80, 70} {
		coll.set(true, usbQueue(pct, agentproto.StatusIdle))
		if err := r.Tick(ctx); err != nil {
			t.Fatalf("第 %d 次：%v", i, err)
		}
	}
	cl.HTTP = good
	coll.set(true, usbQueue(60, agentproto.StatusIdle))
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	ag := getAgent(t, a, cl.AgentID)
	if ag.LastSeq != 4 {
		t.Fatalf("应为空缺 1-3 + 上报 4：last_seq=%d", ag.LastSeq)
	}
	rec, _ := agentRecord(t, a, cl.AgentID, "HP_USB")
	if rec.Latest.Supplies[0].Percent != 60 {
		t.Fatalf("当前余量应为最新的 60：%d", rec.Latest.Supplies[0].Percent)
	}
	pts, _ := a.st.History(rec.ID, rec.Slots[0].ID, clk.Now().Add(-time.Hour), clk.Now().Add(time.Minute), 0)
	if len(pts) != 4 {
		t.Fatalf("积压的 3 次应补传进历史（共 4 个点）：%+v", pts)
	}

	// 重启：上一个进程未确认的上报改为空缺
	cl.HTTP = down
	clk.Add(31 * time.Second)
	coll.set(true, usbQueue(55, agentproto.StatusIdle))
	_ = r.Tick(ctx) // 序号 5 未发送
	cl.HTTP = good
	r2 := &agent.Runner{Store: r.Store, Client: cl, Collector: coll, Log: quietLog(), Interval: time.Minute}
	if err := r2.Init(); err != nil {
		t.Fatal(err)
	}
	coll.set(true, usbQueue(50, agentproto.StatusIdle))
	if err := r2.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if ag = getAgent(t, a, cl.AgentID); ag.LastSeq != 6 {
		t.Fatalf("重启后应为空缺 5 + 上报 6：%d", ag.LastSeq)
	}
	if rec, _ = agentRecord(t, a, cl.AgentID, "HP_USB"); rec.Latest.Supplies[0].Percent != 50 {
		t.Fatal("重启后的上报应为实时数据")
	}

	// 本地状态丢失：从服务器的 last_seq 之后继续
	st3 := &agent.Store{Dir: t.TempDir()}
	if err := st3.SaveEnrollment(agent.Config{Server: cl.Server, AgentID: cl.AgentID}, cl.Key); err != nil {
		t.Fatal(err)
	}
	r3 := &agent.Runner{Store: st3, Client: cl, Collector: coll, Log: quietLog(), Interval: time.Minute}
	if err := r3.Init(); err != nil {
		t.Fatal(err)
	}
	clk.Add(31 * time.Second)
	coll.set(true, usbQueue(45, agentproto.StatusIdle))
	if err := r3.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if ag = getAgent(t, a, cl.AgentID); ag.LastSeq != 7 {
		t.Fatalf("状态丢失后应从 7 继续：%d", ag.LastSeq)
	}
	if rec, _ = agentRecord(t, a, cl.AgentID, "HP_USB"); rec.Latest.Supplies[0].Percent != 45 {
		t.Fatal("状态丢失后的上报应为实时数据")
	}
}

// 一个客户端的队列记录数有上限；从未批准、长期没有新鲜数据的待批准队列会被删除。
func TestAgentQueueQuotaAndPendingExpiry(t *testing.T) {
	a, srv, fp, clk := newAgentApp(t)
	cl := enrollClient(t, a, srv, fp)
	id := cl.AgentID
	seq := uint64(0)
	send := func(prefix string, n int) agentproto.AckResponse {
		t.Helper()
		seq++
		nonce, _ := a.IssueNonce(id)
		var qs []agentproto.Queue
		ages := map[string]int64{}
		for i := range n {
			k := prefix + jsonNum(uint64(i))
			qs = append(qs, agentproto.Queue{Key: k, Status: agentproto.StatusIdle, ObservedAt: clk.Now()})
			ages[k] = 0
		}
		rep := agentproto.Report{Content: agentproto.Content{Seq: seq, BootID: "b1", Queues: qs}, Nonce: nonce, AgeMS: ages}
		ack, err := a.AgentReport(id, &rep)
		if err != nil {
			t.Fatal(err)
		}
		return ack
	}
	if ack := send("a", agentproto.MaxQueues); ack.Fresh != agentproto.MaxQueues || ack.Ignored != 0 {
		t.Fatalf("%+v", ack)
	}
	if ack := send("b", agentproto.MaxQueues); ack.Fresh != agentproto.MaxQueues {
		t.Fatalf("%+v", ack)
	}
	ack := send("c", 10)
	if ack.Fresh != 0 || ack.Ignored != 10 {
		t.Fatalf("超过上限的新队列应忽略：%+v", ack)
	}
	if _, ok := agentRecord(t, a, id, "c0"); ok {
		t.Fatal("不应新建记录")
	}
	// 已有的队列仍可更新
	if ack := send("a", 1); ack.Fresh != 1 {
		t.Fatalf("%+v", ack)
	}
	// 批准一个，其余待批准的过期后删除
	rec, _ := agentRecord(t, a, id, "a0")
	if code, body := adminCall(t, a, "POST", "/api/v1/printers/"+rec.ID+"/approve", `{"revision":`+jsonNum(rec.Revision)+`}`); code != 200 && code != 204 {
		t.Fatalf("批准：%d %s", code, body)
	}
	clk.Add(pendingExpiry + time.Hour)
	if err := a.agentStaleness(); err != nil {
		t.Fatal(err)
	}
	if _, ok := agentRecord(t, a, id, "a1"); ok {
		t.Fatal("过期的待批准队列应删除")
	}
	if _, ok := agentRecord(t, a, id, "a0"); !ok {
		t.Fatal("已批准的队列不应删除")
	}
	if ack := send("c", 1); ack.Fresh != 1 {
		t.Fatalf("删除后应能加入新队列：%+v", ack)
	}
}

// 待批准过期只看新鲜观测（报告脱机也算）；已移除的待批准队列不删除，避免被重新自动加入。
func TestAgentPendingExpiryEdgeCases(t *testing.T) {
	a, srv, fp, clk := newAgentApp(t)
	cl := enrollClient(t, a, srv, fp)
	id := cl.AgentID
	seq := uint64(0)
	send := func(qs ...agentproto.Queue) agentproto.AckResponse {
		t.Helper()
		seq++
		nonce, _ := a.IssueNonce(id)
		ages := map[string]int64{}
		for i := range qs {
			qs[i].ObservedAt = clk.Now()
			ages[qs[i].Key] = 0
		}
		rep := agentproto.Report{Content: agentproto.Content{Seq: seq, BootID: "b1", Queues: qs}, Nonce: nonce, AgeMS: ages}
		ack, err := a.AgentReport(id, &rep)
		if err != nil {
			t.Fatal(err)
		}
		return ack
	}
	off := agentproto.Queue{Key: "OFF", Status: agentproto.StatusOffline}
	gone := agentproto.Queue{Key: "GONE", Status: agentproto.StatusIdle}
	send(off, gone)
	rec, _ := agentRecord(t, a, id, "GONE")
	if code, body := adminCall(t, a, "DELETE", "/api/v1/printers/"+rec.ID, ""); code != 204 {
		t.Fatalf("移除：%d %s", code, body)
	}
	for range 8 {
		clk.Add(24 * time.Hour)
		send(off)
		if err := a.agentStaleness(); err != nil {
			t.Fatal(err)
		}
	}
	if r, ok := agentRecord(t, a, id, "OFF"); !ok || !r.Pending {
		t.Fatal("一直有新鲜数据（报告脱机）的待批准队列不应过期")
	}
	if r, ok := agentRecord(t, a, id, "GONE"); !ok || !r.Archived {
		t.Fatal("已移除的待批准队列应保留")
	}
	send(gone)
	if r, _ := agentRecord(t, a, id, "GONE"); !r.Archived {
		t.Fatal("已移除的队列不应被重新加入")
	}
}
