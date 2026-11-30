package collector

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/netpolicy"
)

// queueServer 只在 path 上提供 IPP 响应，记录所有被请求的路径。
func queueServer(t *testing.T, path string, tlsSrv bool) (*httptest.Server, *[]string) {
	var mu sync.Mutex
	var seen []string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.EscapedPath())
		mu.Unlock()
		if r.URL.EscapedPath() != path {
			http.NotFound(w, r)
			return
		}
		var req bytes.Buffer
		_, _ = req.ReadFrom(r.Body)
		b := req.Bytes()
		reqID := uint32(b[4])<<24 | uint32(b[5])<<16 | uint32(b[6])<<8 | uint32(b[7])
		var e ipp.Encoder
		e.Header(ipp.StatusOK, reqID)
		e.Group(ipp.TagOperation)
		e.Str(ipp.TagCharset, "attributes-charset", "utf-8")
		e.Group(ipp.TagPrinter)
		e.Str(ipp.TagText, "printer-make-and-model", "Pantum P3300DN")
		e.Int(ipp.TagEnum, "printer-state", 3)
		e.Str(ipp.TagName, "marker-names", "Black Toner")
		e.Int(ipp.TagInteger, "marker-levels", 42)
		e.Str(ipp.TagName, "marker-colors", "#000000")
		e.Str(ipp.TagKeyword, "marker-types", "toner-cartridge")
		w.Header().Set("Content-Type", "application/ipp")
		_, _ = w.Write(e.Bytes())
	})
	var srv *httptest.Server
	if tlsSrv {
		srv = httptest.NewTLSServer(h)
	} else {
		srv = httptest.NewServer(h)
	}
	return srv, &seen
}

func queueOf(t *testing.T, srv *httptest.Server, path string) Queue {
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	return Queue{Scheme: u.Scheme, Host: u.Hostname(), Port: port, Path: path}
}

func queueOpts() Options {
	o := DefaultOptions()
	o.IPPTimeout = 2 * time.Second
	o.Policy = netpolicy.ForTesting()
	return o
}

func TestCollectQueueExactPath(t *testing.T) {
	const path = "/printers/Office%20A"
	srv, seen := queueServer(t, path, false)
	defer srv.Close()
	p, err := CollectQueue(context.Background(), queueOf(t, srv, path), queueOpts())
	if err != nil {
		t.Fatal(err)
	}
	if len(*seen) != 1 || (*seen)[0] != path {
		t.Fatalf("只应请求给定的精确路径：%v", *seen)
	}
	st := p.Stage(model.SourceIPP)
	if st == nil || st.Outcome != model.OutcomeOK || !st.InventoryComplete || st.InventoryScope != model.ScopeIPP {
		t.Fatalf("阶段结果不正确：%+v", p.Stages)
	}
	if len(p.Supplies) != 1 || p.Supplies[0].Source != model.SourceIPP || p.Supplies[0].Scope != model.ScopeIPP || p.Supplies[0].Percent != 42 {
		t.Fatalf("耗材不正确：%+v", p.Supplies)
	}
	if p.HasSource(model.SourceSNMP) {
		t.Fatal("共享队列不应使用 SNMP")
	}
}

func TestCollectQueueWrongPathNoFallback(t *testing.T) {
	srv, seen := queueServer(t, "/ipp/print", false)
	defer srv.Close()
	if _, err := CollectQueue(context.Background(), queueOf(t, srv, "/printers/x"), queueOpts()); err == nil {
		t.Fatal("路径不对时应失败")
	}
	if len(*seen) != 1 {
		t.Fatalf("不应尝试默认路径：%v", *seen)
	}
}

func TestCollectQueuePolicyDenied(t *testing.T) {
	srv, seen := queueServer(t, "/p", false)
	defer srv.Close()
	o := queueOpts()
	o.Policy = &netpolicy.Policy{} // 默认策略拒绝回环
	if _, err := CollectQueue(context.Background(), queueOf(t, srv, "/p"), o); err == nil {
		t.Fatal("应被目标地址策略拒绝")
	}
	if len(*seen) != 0 {
		t.Fatal("被拒绝时不应发出请求")
	}
}

func TestCollectQueueRecordsTLSKey(t *testing.T) {
	srv, _ := queueServer(t, "/p", true)
	defer srv.Close()
	p, err := CollectQueue(context.Background(), queueOf(t, srv, "/p"), queueOpts())
	if err != nil {
		t.Fatal(err)
	}
	st := p.Stage(model.SourceIPP)
	want := ipp.SPKIHash(srv.Certificate().RawSubjectPublicKeyInfo)
	if len(st.TLS) != 1 || st.TLS[0].SPKI != want || st.TLS[0].Origin != "https://"+srv.Listener.Addr().String() {
		t.Fatalf("应记录证书公钥：%+v want %s", st, want)
	}
}

func TestCollectStagesIPPOnly(t *testing.T) {
	srv, _ := queueServer(t, "/ipp/print", false)
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	o := queueOpts()
	o.DisableSNMP, o.IPPPort = true, port
	p, err := Collect(context.Background(), u.Hostname(), o)
	if err != nil {
		t.Fatal(err)
	}
	sn, ip := p.Stage(model.SourceSNMP), p.Stage(model.SourceIPP)
	if sn == nil || sn.Outcome != model.OutcomeSkipped || ip == nil || ip.Outcome != model.OutcomeOK || !ip.InventoryComplete {
		t.Fatalf("阶段结果不正确：%+v", p.Stages)
	}
	// 策略拒绝时 IPP 阶段失败
	o.Policy = &netpolicy.Policy{}
	if _, err := Collect(context.Background(), u.Hostname(), o); err == nil {
		t.Fatal("IPP 被拒绝且没有 SNMP 时应失败")
	}
}

func TestMergeMarksValueSource(t *testing.T) {
	sn := []model.Supply{{Name: "Black", Type: "toner", Color: "black", Percent: -1, Source: model.SourceSNMP, Scope: model.ScopeSNMP}}
	ip := []model.Supply{{Name: "Black", Type: "toner", Color: "black", Percent: 50, Source: model.SourceIPP, Scope: model.ScopeIPP}}
	out := mergeSupplies(sn, ip, false)
	if len(out) != 1 || out[0].Source != model.SourceIPP || out[0].Scope != model.ScopeSNMP || out[0].Percent != 50 {
		t.Fatalf("数值来自 IPP、存在性仍属 SNMP 清单：%+v", out)
	}
}

func TestCollectQueue401KeepsTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	_, err := CollectQueue(context.Background(), queueOf(t, srv, "/p"), queueOpts())
	var se *StageError
	if !errors.As(err, &se) || len(se.Stages) != 1 {
		t.Fatalf("应返回带阶段结果的错误：%v", err)
	}
	want := ipp.SPKIHash(srv.Certificate().RawSubjectPublicKeyInfo)
	if st := se.Stages[0]; st.Outcome != model.OutcomeFailed || len(st.TLS) != 1 || st.TLS[0].SPKI != want || st.Error == "" {
		t.Fatalf("失败时也应带上证书公钥：%+v", st)
	}
}

// 每个路径都返回接近单个上限的无效内容：合计预算用完后停止，不再尝试其余路径
func TestPollBudgetStopsPaths(t *testing.T) {
	var mu sync.Mutex
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		mu.Unlock()
		_, _ = w.Write(bytes.Repeat([]byte{0xff}, netpolicy.DefaultMaxBody-1024))
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	o := queueOpts()
	o.DisableSNMP, o.IPPPort = true, port
	_, err := Collect(context.Background(), u.Hostname(), o)
	if err == nil || !strings.Contains(err.Error(), "本次采集合计") {
		t.Fatalf("应因合计上限失败：%v", err)
	}
	if n != 3 {
		t.Fatalf("4 MB 预算应在第 3 个响应时用完并停止，实际请求 %d 次", n)
	}
}

// 握手成功后对方没有返回任何响应就断开：证书仍要记录
func TestCollectQueueHandshakeThenDrop(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	defer srv.Close()
	_, err := CollectQueue(context.Background(), queueOf(t, srv, "/p"), queueOpts())
	var se *StageError
	if !errors.As(err, &se) {
		t.Fatalf("应返回带阶段结果的错误：%v", err)
	}
	want := ipp.SPKIHash(srv.Certificate().RawSubjectPublicKeyInfo)
	if tl := se.Stages[0].TLS; len(tl) != 1 || tl[0].SPKI != want {
		t.Fatalf("握手看到的证书应记录：%+v", se.Stages[0])
	}
}

// 两个 HTTPS 地址：第一个返回 401，第二个成功——两个证书都要记录
func TestCollectRecordsAllTLSOrigins(t *testing.T) {
	deny := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer deny.Close()
	ok, _ := queueServer(t, "/ipp/print", true)
	defer ok.Close()
	port := func(s *httptest.Server) int {
		u, _ := url.Parse(s.URL)
		p, _ := strconv.Atoi(u.Port())
		return p
	}
	o := queueOpts()
	o.DisableSNMP, o.IPPPort = true, 1 // 默认端口不会被用到（前两个地址已成功）
	o.IPPEndpoints = []IPPEndpoint{{Port: port(deny), TLS: true, Path: "/ipp/print"}, {Port: port(ok), TLS: true, Path: "/ipp/print"}}
	p, err := Collect(context.Background(), "127.0.0.1", o)
	if err != nil {
		t.Fatal(err)
	}
	tl := p.Stage(model.SourceIPP).TLS
	if len(tl) != 2 || tl[0].SPKI != ipp.SPKIHash(deny.Certificate().RawSubjectPublicKeyInfo) ||
		tl[1].SPKI != ipp.SPKIHash(ok.Certificate().RawSubjectPublicKeyInfo) {
		t.Fatalf("每个地址的证书都应记录：%+v", tl)
	}
}

// 响应成功但没有耗材属性：IPP 阶段成功，但耗材清单不算完整（不能据此认定耗材已被移除）
func TestQueueWithoutMarkersNotComplete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req bytes.Buffer
		_, _ = req.ReadFrom(r.Body)
		b := req.Bytes()
		var e ipp.Encoder
		e.Header(ipp.StatusOK, uint32(b[4])<<24|uint32(b[5])<<16|uint32(b[6])<<8|uint32(b[7]))
		e.Group(ipp.TagOperation)
		e.Str(ipp.TagCharset, "attributes-charset", "utf-8")
		e.Group(ipp.TagPrinter)
		e.Str(ipp.TagText, "printer-make-and-model", "Generic")
		e.Int(ipp.TagEnum, "printer-state", 3)
		w.Header().Set("Content-Type", "application/ipp")
		_, _ = w.Write(e.Bytes())
	}))
	defer srv.Close()
	p, err := CollectQueue(context.Background(), queueOf(t, srv, "/p"), queueOpts())
	if err != nil {
		t.Fatal(err)
	}
	if st := p.Stage(model.SourceIPP); st.Outcome != model.OutcomeOK || st.InventoryComplete {
		t.Fatalf("没有耗材属性时清单不应算完整：%+v", st)
	}
}

// 匿名可读时不调用 IPPAuth；匿名被要求登录时调用一次，Done 收到带账号请求的结果；
// 闸门拒绝（SkipError）时阶段记录原因、不发送账号。
func TestCollectQueueAuthHook(t *testing.T) {
	const path = "/printers/q"
	var mu sync.Mutex
	authSeen := 0
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "bob" || p != "pw" {
			if ok {
				mu.Lock()
				authSeen++
				mu.Unlock()
			}
			http.Error(w, "auth", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		authSeen++
		mu.Unlock()
		srv, _ := queueServer(t, path, false)
		defer srv.Close()
		srv.Config.Handler.ServeHTTP(w, r)
	})
	srv := httptest.NewServer(h)
	defer srv.Close()
	q := queueOf(t, srv, path)

	calls := 0
	var doneErr error
	o := queueOpts()
	var gotIP netip.Addr
	o.IPPAuth = func(ctx context.Context, ip netip.Addr) (IPPGrant, error) {
		calls++
		gotIP = ip
		return IPPGrant{Ctx: ctx, Client: &http.Client{Timeout: 2 * time.Second}, Auth: ipp.BasicAuth{User: "bob", Pass: "pw"},
			Done: func(err error) { doneErr = err }}, nil
	}
	p, err := CollectQueue(context.Background(), q, o)
	if err != nil || calls != 1 || doneErr != nil || len(p.Supplies) != 1 || !p.Stages[0].Auth {
		t.Fatalf("带账号读取：err=%v calls=%d done=%v", err, calls, doneErr)
	}
	if gotIP != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("钩子应收到本次已解析的地址：%v", gotIP)
	}

	// 密码错误：Done 收到认证错误
	o.IPPAuth = func(ctx context.Context, _ netip.Addr) (IPPGrant, error) {
		return IPPGrant{Ctx: ctx, Client: &http.Client{Timeout: 2 * time.Second}, Auth: ipp.BasicAuth{User: "bob", Pass: "bad"},
			Done: func(err error) { doneErr = err }}, nil
	}
	if _, err := CollectQueue(context.Background(), q, o); err == nil || !ipp.IsAuthError(doneErr) {
		t.Fatalf("密码错误：err=%v done=%v", err, doneErr)
	}

	// 闸门拒绝：不发送账号，阶段记录原因
	before := authSeen
	o.IPPAuth = func(context.Context, netip.Addr) (IPPGrant, error) {
		return IPPGrant{}, &SkipError{Code: "cooldown", Msg: "冷却中"}
	}
	_, err = CollectQueue(context.Background(), q, o)
	var se *StageError
	if !errors.As(err, &se) || se.Stages[0].Code != "cooldown" || authSeen != before {
		t.Fatalf("闸门拒绝：%v", err)
	}
}
