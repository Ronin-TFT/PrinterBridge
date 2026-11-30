package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/netpolicy"
)

const queuePath = "/printers/Office"

// fakeQueue 是需要账号的 IPP 队列：匿名请求按 mode 拒绝（HTTP 401 或 IPP not-authenticated），
// 账号正确时返回打印机属性。记录收到的匿名请求和带账号的请求。
type fakeQueue struct {
	user, pass string
	anonOK     bool // 允许匿名读取
	ippStatus  bool // 用 IPP 状态 0x0402 而不是 HTTP 401 拒绝
	redirect   bool // 带账号的请求返回跳转
	mu         sync.Mutex
	anon, auth int
	authUsers  []string
}

func (f *fakeQueue) counts() (anon, auth int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.anon, f.auth
}

func (f *fakeQueue) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body bytes.Buffer
	_, _ = body.ReadFrom(r.Body)
	b := body.Bytes()
	if len(b) < 8 || r.URL.EscapedPath() != queuePath {
		http.NotFound(w, r)
		return
	}
	reqID := uint32(b[4])<<24 | uint32(b[5])<<16 | uint32(b[6])<<8 | uint32(b[7])
	u, p, has := r.BasicAuth()
	f.mu.Lock()
	if has {
		f.auth++
		f.authUsers = append(f.authUsers, u)
	} else {
		f.anon++
	}
	f.mu.Unlock()
	if has && f.redirect {
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		return
	}
	ok := f.anonOK && !has || has && u == f.user && p == f.pass
	var e ipp.Encoder
	if !ok {
		if !f.ippStatus {
			w.Header().Set("WWW-Authenticate", `Basic realm="CUPS"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		e.Header(ipp.StatusNotAuthenticated, reqID)
		e.Group(ipp.TagOperation)
		e.Str(ipp.TagCharset, "attributes-charset", "utf-8")
	} else {
		e.Header(ipp.StatusOK, reqID)
		e.Group(ipp.TagOperation)
		e.Str(ipp.TagCharset, "attributes-charset", "utf-8")
		e.Group(ipp.TagPrinter)
		e.Str(ipp.TagText, "printer-make-and-model", "Office Laser")
		e.Int(ipp.TagEnum, "printer-state", 3)
		e.Str(ipp.TagName, "marker-names", "Black Toner")
		e.Int(ipp.TagInteger, "marker-levels", 42)
		e.Str(ipp.TagName, "marker-colors", "#000000")
		e.Str(ipp.TagKeyword, "marker-types", "toner-cartridge")
	}
	w.Header().Set("Content-Type", "application/ipp")
	_, _ = w.Write(e.Bytes())
}

// p2Setup 启动队列服务器、添加共享队列和默认的 IPP 账号绑定。
func p2Setup(t *testing.T, f *fakeQueue, useTLS bool) (*App, func(method, path, body string) (int, []byte), string, Credential) {
	t.Helper()
	a := p1App(t)
	a.policyOverride = netpolicy.ForTesting()
	do := adminHandler(t, a)
	var srv *httptest.Server
	if useTLS {
		srv = httptest.NewTLSServer(f)
	} else {
		srv = httptest.NewServer(f)
	}
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	scheme := "ipp"
	if useTLS {
		scheme = "ipps"
	}
	code, body := do("POST", "/printers", `{"kind":"ipp_queue","uri":"`+scheme+"://"+u.Host+queuePath+`"}`)
	if code != 201 {
		t.Fatalf("添加队列：%d %s", code, body)
	}
	var resp struct {
		Data struct{ Printer printerView }
	}
	_ = json.Unmarshal(body, &resp)
	c := mkCred(t, a, Credential{Name: "cups", Kind: CredIPPBasic, Username: "alice"}, map[string]string{"password": "right-pass"})
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoIPP, Selector: SelDefault, CredentialID: c.ID}); err != nil {
		t.Fatal(err)
	}
	return a, do, resp.Data.Printer.ID, c
}

// pollQueue 与轮询任务相同：经 IPP 钩子采集队列，再入库（记录看到的证书、使用结果）。
func pollQueue(t *testing.T, a *App, id string) (*model.Printer, error) {
	t.Helper()
	var rec PrinterRecord
	if err := a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bPrinters, id, &rec) }); err != nil {
		t.Fatal(err)
	}
	s, _ := a.settings()
	co, _ := a.collectOptions(s)
	co.IPPTimeout = 2 * time.Second
	fps := &fpRecorder{}
	co.IPPAuth = a.ippHook(id, "", co, fps)
	p, err := collector.CollectQueue(context.Background(), endpointOf(&rec).Queue(), co)
	obs := Observation{PrinterID: id, Address: rec.Address, At: a.now(), Policy: fps.list()}
	if err != nil {
		obs.Err = err.Error()
		if se, ok := err.(*collector.StageError); ok {
			obs.Stages = se.Stages
		}
	} else {
		obs.Snapshot = p
	}
	if _, ierr := a.Ingest(obs); ierr != nil {
		t.Fatal(ierr)
	}
	return p, err
}

func stageCode(err error) string {
	if se, ok := err.(*collector.StageError); ok && len(se.Stages) > 0 {
		return se.Stages[0].Code
	}
	return ""
}

func TestQueueAnonymousNeverSendsAccount(t *testing.T) {
	f := &fakeQueue{user: "alice", pass: "right-pass", anonOK: true}
	a, _, id, _ := p2Setup(t, f, false)
	p, err := pollQueue(t, a, id)
	if err != nil || p.Model != "Office Laser" {
		t.Fatalf("匿名读取：%v %+v", err, p)
	}
	if _, auth := f.counts(); auth != 0 {
		t.Fatalf("匿名可读时不应发送账号：%d", auth)
	}
}

func TestQueueHTTPNeedsInsecureFlagAndIdentity(t *testing.T) {
	f := &fakeQueue{user: "alice", pass: "right-pass"}
	a, do, id, _ := p2Setup(t, f, false)

	_, err := pollQueue(t, a, id)
	if stageCode(err) != "insecure_auth_required" {
		t.Fatalf("明文队列未允许前应跳过：%v（%s）", err, stageCode(err))
	}
	if _, auth := f.counts(); auth != 0 {
		t.Fatal("未允许时不应发送账号")
	}

	// 允许明文发送：需要带上打印机版本；之后还要确认设备身份
	code, body := do("GET", "/printers/"+id, "")
	var pv struct {
		Data struct{ Printer printerView }
	}
	_ = json.Unmarshal(body, &pv)
	if code != 200 || pv.Data.Printer.QueueScheme != "http" || pv.Data.Printer.InsecureAuth != nil {
		t.Fatalf("打印机详情：%d %+v", code, pv.Data.Printer)
	}
	if code, _ := do("PUT", "/printers/"+id+"/insecure-auth", `{"allow":true,"revision":`+u64s(pv.Data.Printer.Revision+99)+`}`); code != 409 {
		t.Fatalf("版本不对应 409：%d", code)
	}
	if code, body := do("PUT", "/printers/"+id+"/insecure-auth", `{"allow":true,"revision":`+u64s(pv.Data.Printer.Revision)+`}`); code != 200 {
		t.Fatalf("允许明文：%d %s", code, body)
	}
	_, err = pollQueue(t, a, id)
	if stageCode(err) != "identity_unverified" {
		t.Fatalf("明文连接不能证明身份，应要求确认：%s", stageCode(err))
	}
	if _, auth := f.counts(); auth != 0 {
		t.Fatal("身份确认前不应发送账号")
	}
	ackIdentity(t, a, id)
	p, err := pollQueue(t, a, id)
	if err != nil || len(p.Supplies) != 1 || p.Stages[0].Auth != true {
		t.Fatalf("确认后应能用账号读取：%v %+v", err, p)
	}
	if _, auth := f.counts(); auth != 1 {
		t.Fatalf("应只发送一次账号：%d", auth)
	}
	if !hasAudit(t, a, "printer.insecure_auth") {
		t.Fatal("允许明文发送应记录审计")
	}
}

func TestQueueHTTPSNeedsApprovedCertificate(t *testing.T) {
	f := &fakeQueue{user: "alice", pass: "right-pass", ippStatus: true}
	a, do, id, _ := p2Setup(t, f, true)

	_, err := pollQueue(t, a, id)
	if stageCode(err) != "tls_untrusted" {
		t.Fatalf("证书未批准时应跳过：%s %v", stageCode(err), err)
	}
	if _, auth := f.counts(); auth != 0 {
		t.Fatal("证书未批准时不应发送账号")
	}
	// 批准匿名读取时看到的证书：之后连接本身证明身份，不需要另外确认
	var tr TrustRecord
	_ = a.st.View(func(tx *bolt.Tx) error {
		trs, err := trustRecords(tx, id)
		if len(trs) == 1 {
			tr = trs[0]
		}
		return err
	})
	if tr.PendingSPKI == "" {
		t.Fatalf("应记录待批准的证书：%+v", tr)
	}
	body := `{"origin":"` + tr.Origin + `","spki":"` + tr.PendingSPKI + `","pending_rev":` + u64s(tr.PendingRev) + `}`
	if code, b := do("POST", "/printers/"+id+"/tls-trust/approve", body); code != 200 {
		t.Fatalf("批准证书：%d %s", code, b)
	}
	p, err := pollQueue(t, a, id)
	if err != nil || len(p.Supplies) != 1 {
		t.Fatalf("批准后应能用账号读取：%v", err)
	}
	if _, auth := f.counts(); auth != 1 {
		t.Fatalf("应只发送一次账号：%d", auth)
	}
	// HTTPS 队列不能设置明文发送
	pv := getPrinterView(t, do, id)
	if code, _ := do("PUT", "/printers/"+id+"/insecure-auth", `{"allow":true,"revision":`+u64s(pv.Revision)+`}`); code != 400 {
		t.Fatalf("HTTPS 队列不应接受明文设置：%d", code)
	}
}

func TestQueueWrongPasswordLocksOut(t *testing.T) {
	for _, ippStatus := range []bool{false, true} {
		f := &fakeQueue{user: "alice", pass: "other-pass", ippStatus: ippStatus}
		a, do, id, _ := p2Setup(t, f, false)
		pv := getPrinterView(t, do, id)
		do("PUT", "/printers/"+id+"/insecure-auth", `{"allow":true,"revision":`+u64s(pv.Revision)+`}`)
		ackIdentity(t, a, id)
		for i := 0; i < 2; i++ {
			if _, err := pollQueue(t, a, id); err == nil {
				t.Fatal("密码错误应失败")
			}
		}
		_, err := pollQueue(t, a, id)
		if stageCode(err) != "cooldown" {
			t.Fatalf("连续两次认证失败后应冷却（ipp 状态=%v）：%s", ippStatus, stageCode(err))
		}
		if _, auth := f.counts(); auth != 2 {
			t.Fatalf("冷却期间不应再发送账号：%d", auth)
		}
	}
}

func TestQueueAuthDoesNotFollowRedirect(t *testing.T) {
	f := &fakeQueue{user: "alice", pass: "right-pass", redirect: true}
	a, do, id, _ := p2Setup(t, f, false)
	pv := getPrinterView(t, do, id)
	do("PUT", "/printers/"+id+"/insecure-auth", `{"allow":true,"revision":`+u64s(pv.Revision)+`}`)
	ackIdentity(t, a, id)
	if _, err := pollQueue(t, a, id); err == nil {
		t.Fatal("跳转应按失败处理")
	}
	if _, auth := f.counts(); auth != 1 {
		t.Fatalf("账号只能发给原地址一次：%d", auth)
	}
}

// 撤销明文发送、修改证书信任，都会取消已登记的提交（策略版本失效）。
func TestQueuePolicyChangesCancelSubmissions(t *testing.T) {
	f := &fakeQueue{user: "alice", pass: "right-pass"}
	a, do, id, _ := p2Setup(t, f, false)
	pv := getPrinterView(t, do, id)
	do("PUT", "/printers/"+id+"/insecure-auth", `{"allow":true,"revision":`+u64s(pv.Revision)+`}`)
	ackIdentity(t, a, id)
	gr, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoIPP, PrinterID: id})
	if err != nil {
		t.Fatal(err)
	}
	if !gr.FP.InsecureAuth {
		t.Fatal("明文提交应记录 InsecureAuth")
	}
	finished := finishOnCancel(a, gr)
	pv = getPrinterView(t, do, id)
	if code, _ := do("PUT", "/printers/"+id+"/insecure-auth", `{"allow":false,"revision":`+u64s(pv.Revision)+`}`); code != 200 {
		t.Fatal("撤销失败")
	}
	waitClosed(t, finished, "撤销明文发送后，已登记的提交应被取消")
	if _, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoIPP, PrinterID: id}); err == nil || !strings.Contains(err.Error(), "明文") {
		t.Fatalf("撤销后应拒绝：%v", err)
	}
}

func TestQueueTrustChangeCancelsSubmission(t *testing.T) {
	f := &fakeQueue{user: "alice", pass: "right-pass"}
	a, do, id, _ := p2Setup(t, f, true)
	_, _ = pollQueue(t, a, id) // 记录证书
	var tr TrustRecord
	_ = a.st.View(func(tx *bolt.Tx) error {
		trs, _ := trustRecords(tx, id)
		tr = trs[0]
		return nil
	})
	do("POST", "/printers/"+id+"/tls-trust/approve", `{"origin":"`+tr.Origin+`","spki":"`+tr.PendingSPKI+`","pending_rev":`+u64s(tr.PendingRev)+`}`)
	gr, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoIPP, PrinterID: id})
	if err != nil {
		t.Fatal(err)
	}
	if gr.FP.TrustOrigin != tr.Origin {
		t.Fatalf("应记录信任设置：%+v", gr.FP)
	}
	finished := finishOnCancel(a, gr)
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bTrust, trustKey(id, tr.Origin), &tr) })
	if code, b := do("PUT", "/printers/"+id+"/tls-trust", `{"origin":"`+tr.Origin+`","mode":"none","revision":`+u64s(tr.Revision)+`}`); code != 200 {
		t.Fatalf("修改信任：%d %s", code, b)
	}
	waitClosed(t, finished, "信任设置变化后，已登记的提交应被取消")
	_, err = pollQueue(t, a, id)
	if stageCode(err) != "tls_untrusted" {
		t.Fatalf("信任方式为 none 时不发送账号：%s", stageCode(err))
	}
}

func TestQueueCredentialTestButton(t *testing.T) {
	f := &fakeQueue{user: "alice", pass: "right-pass", anonOK: true}
	a, do, id, c := p2Setup(t, f, false)
	// 未允许明文：被闸门拦下，不发送
	code, body := do("POST", "/credentials/"+c.ID+"/test", `{"printer_id":"`+id+`"}`)
	if code != 200 || !strings.Contains(string(body), "insecure_auth_required") {
		t.Fatalf("测试按钮：%d %s", code, body)
	}
	pv := getPrinterView(t, do, id)
	do("PUT", "/printers/"+id+"/insecure-auth", `{"allow":true,"revision":`+u64s(pv.Revision)+`}`)
	ackIdentity(t, a, id)
	// 即使匿名可读，测试按钮也直接用账号读取
	code, body = do("POST", "/credentials/"+c.ID+"/test", `{"printer_id":"`+id+`"}`)
	if code != 200 || !strings.Contains(string(body), `"outcome":"ok"`) {
		t.Fatalf("测试按钮：%d %s", code, body)
	}
	if _, auth := f.counts(); auth != 1 {
		t.Fatalf("测试按钮应发送一次账号：%d", auth)
	}
}

func getPrinterView(t *testing.T, do func(method, path, body string) (int, []byte), id string) printerView {
	t.Helper()
	code, body := do("GET", "/printers/"+id, "")
	var pv struct {
		Data struct{ Printer printerView }
	}
	if code != 200 || json.Unmarshal(body, &pv) != nil {
		t.Fatalf("读取打印机：%d %s", code, body)
	}
	return pv.Data.Printer
}

func hasAudit(t *testing.T, a *App, action string) bool {
	t.Helper()
	found := false
	_ = a.st.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bAudit).ForEach(func(_, v []byte) error {
			if strings.Contains(string(v), `"`+action+`"`) {
				found = true
			}
			return nil
		})
	})
	return found
}

// finishOnCancel 模拟正在进行的请求：被取消后立即结束并记账（与真实请求的行为一致）。
func finishOnCancel(a *App, gr *grant) chan struct{} {
	done := make(chan struct{})
	go func() {
		<-gr.Ctx.Done()
		a.finishSubmission(gr, UseError)
		close(done)
	}()
	return done
}

func waitClosed(t *testing.T, ch chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal(msg)
	}
}

// allowPlainHTTP 允许明文发送账号并确认设备身份，使明文队列可以发送账号。
func allowPlainHTTP(t *testing.T, a *App, do func(method, path, body string) (int, []byte), id string) {
	t.Helper()
	pv := getPrinterView(t, do, id)
	if code, body := do("PUT", "/printers/"+id+"/insecure-auth", `{"allow":true,"revision":`+u64s(pv.Revision)+`}`); code != 200 {
		t.Fatalf("允许明文：%d %s", code, body)
	}
	ackIdentity(t, a, id)
}

// 网段绑定按队列地址匹配：拒绝绑定优先于默认凭据，接口显示的结果与实际一致。
func TestQueueCIDRDenyOverridesDefault(t *testing.T) {
	f := &fakeQueue{user: "alice", pass: "right-pass"}
	a, do, id, _ := p2Setup(t, f, false)
	allowPlainHTTP(t, a, do, id)
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoIPP, Selector: SelCIDR, CIDR: "127.0.0.0/8", Deny: true}); err != nil {
		t.Fatal(err)
	}
	_, err := pollQueue(t, a, id)
	if stageCode(err) != "no_credential" {
		t.Fatalf("网段拒绝绑定应阻止发送：%s %v", stageCode(err), err)
	}
	if _, auth := f.counts(); auth != 0 {
		t.Fatal("网段拒绝绑定时不应发送账号")
	}
	code, body := do("GET", "/printers/"+id+"/auth", "")
	var v struct {
		Data struct {
			IPP map[string]any `json:"ipp"`
		}
	}
	_ = json.Unmarshal(body, &v)
	if code != 200 || v.Data.IPP["credential"] != nil || v.Data.IPP["reason"] == nil || v.Data.IPP["host_name"] != false {
		t.Fatalf("凭据视图应显示网段拒绝：%d %s", code, body)
	}
}

// 网段绑定的凭据优先于默认凭据。
func TestQueueCIDRBindingSelectsCredential(t *testing.T) {
	f := &fakeQueue{user: "carol", pass: "carol-pass"}
	a, do, id, _ := p2Setup(t, f, false)
	allowPlainHTTP(t, a, do, id)
	c := mkCred(t, a, Credential{Name: "lan", Kind: CredIPPBasic, Username: "carol"}, map[string]string{"password": "carol-pass"})
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoIPP, Selector: SelCIDR, CIDR: "127.0.0.0/8", CredentialID: c.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := pollQueue(t, a, id); err != nil {
		t.Fatalf("网段绑定的凭据应可用：%v", err)
	}
	f.mu.Lock()
	users := strings.Join(f.authUsers, ",")
	f.mu.Unlock()
	if users != "carol" {
		t.Fatalf("应只用网段绑定的账号：%s", users)
	}
}

// 钩子只把账号发往采集时已解析的地址：给出的地址与队列的 IP 字面量不一致时拒绝，不发送账号。
func TestQueueHookPinsResolvedAddress(t *testing.T) {
	f := &fakeQueue{user: "alice", pass: "right-pass"}
	a, do, id, _ := p2Setup(t, f, false)
	allowPlainHTTP(t, a, do, id)
	s, _ := a.settings()
	co, _ := a.collectOptions(s)
	hook := a.ippHook(id, "", co, nil)
	if _, err := hook(context.Background(), netip.Addr{}); err == nil {
		t.Fatal("没有地址时应拒绝")
	}
	if _, err := hook(context.Background(), netip.MustParseAddr("127.0.0.2")); err == nil {
		t.Fatal("地址与队列不一致时应拒绝")
	}
	if _, auth := f.counts(); auth != 0 {
		t.Fatal("不应发送账号")
	}
}
