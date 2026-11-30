package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/netpolicy"
)

func adminHandler(t *testing.T, a *App) func(method, path, body string) (int, []byte) {
	t.Helper()
	tok, _ := a.SetupInfo()
	u, err := a.Setup(tok, "admin", "admin-password-1")
	if err != nil {
		t.Fatal(err)
	}
	sess, csrf, err := a.newSession(u.ID, u.Hash)
	if err != nil {
		t.Fatal(err)
	}
	h := a.Handler()
	return func(method, path, body string) (int, []byte) {
		req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sess})
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr.Code, rr.Body.Bytes()
	}
}

func tlsSnap(origin, spki string) *model.Printer {
	p := snap(toner("Cyan", "cyan", 50))
	p.Stages = []model.StageOutcome{stg(model.SourceSNMP, model.OutcomeOK, true, model.ScopeSNMP),
		{Source: model.SourceIPP, Outcome: model.OutcomeOK, InventoryComplete: true,
			InventoryScope: model.ScopeIPP, TLS: []model.TLSSeen{{Origin: origin, SPKI: spki}}}}
	return p
}

// 采集失败（如需要登录返回 401）时，匿名握手看到的证书仍记录为待批准
func TestFailedPollRecordsTLS(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	const origin = "https://10.0.0.9:631"
	st := model.StageOutcome{Source: model.SourceIPP, Outcome: model.OutcomeFailed, InventoryScope: model.ScopeIPP,
		Error: "HTTP 401", TLS: []model.TLSSeen{{Origin: origin, SPKI: "bbbb"}}}
	if _, err := a.Ingest(Observation{PrinterID: id, Address: "10.0.0.9", Err: "IPP 401", Stages: []model.StageOutcome{st}, At: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if tr := trustOf(t, a, id, origin); tr.PendingSPKI != "bbbb" {
		t.Fatalf("失败时也应记录证书：%+v", tr)
	}
	if rec := recOf(t, a, id); rec.FailureCount != 1 {
		t.Fatalf("仍应计为失败：%+v", rec)
	}
}

func trustOf(t *testing.T, a *App, id, origin string) TrustRecord {
	var tr TrustRecord
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bTrust, trustKey(id, origin), &tr) })
	return tr
}

func TestTrustApprovalFlow(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	do := adminHandler(t, a)
	const origin = "https://10.0.0.9:631"
	t0 := time.Now()
	ingest(t, a, id, tlsSnap(origin, "aaaa"), t0)
	tr := trustOf(t, a, id, origin)
	if tr.Mode != TrustNone || tr.PendingSPKI != "aaaa" {
		t.Fatalf("首次看到证书应待批准：%+v", tr)
	}
	approve := func(spki string, rev uint64) int {
		code, _ := do("POST", "/printers/"+id+"/tls-trust/approve",
			`{"origin":"`+origin+`","spki":"`+spki+`","pending_rev":`+itoa(rev)+`}`)
		return code
	}
	shown := tr.PendingRev
	// 页面打开期间证书变了：旧页面的批准无效
	ingest(t, a, id, tlsSnap(origin, "bbbb"), t0.Add(time.Minute))
	if code := approve("aaaa", shown); code != 409 {
		t.Fatalf("批准没看到的证书应 409：%d", code)
	}
	tr = trustOf(t, a, id, origin)
	if code := approve("bbbb", tr.PendingRev); code != 200 {
		t.Fatalf("批准失败：%d", code)
	}
	tr = trustOf(t, a, id, origin)
	if tr.Mode != TrustPinned || tr.PinSPKI != "bbbb" || tr.PendingSPKI != "" {
		t.Fatalf("应固定为 bbbb：%+v", tr)
	}
	if code := approve("bbbb", tr.PendingRev); code != 409 {
		t.Fatalf("重复批准应 409：%d", code)
	}
	// 证书再次变化：成为待批准的替换，固定的公钥不变
	ingest(t, a, id, tlsSnap(origin, "cccc"), t0.Add(2*time.Minute))
	tr = trustOf(t, a, id, origin)
	if tr.PinSPKI != "bbbb" || tr.PendingSPKI != "cccc" {
		t.Fatalf("变化的证书应待批准、不自动替换：%+v", tr)
	}
	// 原证书回来：清除待批准
	ingest(t, a, id, tlsSnap(origin, "bbbb"), t0.Add(3*time.Minute))
	if tr = trustOf(t, a, id, origin); tr.PendingSPKI != "" {
		t.Fatalf("已批准的证书回来时应清除待批准：%+v", tr)
	}
	// 修改信任方式
	if code, _ := do("PUT", "/printers/"+id+"/tls-trust", `{"origin":"`+origin+`","mode":"system","revision":`+itoa(tr.Revision)+`}`); code != 400 {
		t.Fatalf("IP 地址不能用系统证书：%d", code)
	}
	if code, _ := do("PUT", "/printers/"+id+"/tls-trust", `{"origin":"`+origin+`","mode":"ca","ca_pem":"x","revision":`+itoa(tr.Revision)+`}`); code != 400 {
		t.Fatalf("无效 CA 应 400：%d", code)
	}
	if code, _ := do("PUT", "/printers/"+id+"/tls-trust", `{"origin":"`+origin+`","mode":"none","revision":`+itoa(tr.Revision-1)+`}`); code != 409 {
		t.Fatalf("旧版本号应 409：%d", code)
	}
	if code, _ := do("PUT", "/printers/"+id+"/tls-trust", `{"origin":"`+origin+`","mode":"none","revision":`+itoa(tr.Revision)+`}`); code != 200 {
		t.Fatalf("修改失败：%d", code)
	}
	if tr = trustOf(t, a, id, origin); tr.Mode != TrustNone || tr.PinSPKI != "" {
		t.Fatalf("应清除固定：%+v", tr)
	}
	// 移除打印机时删除信任记录
	if code, _ := do("DELETE", "/printers/"+id, ""); code != 204 {
		t.Fatalf("删除失败：%d", code)
	}
	if tr = trustOf(t, a, id, origin); tr.Origin != "" {
		t.Fatalf("应删除信任记录：%+v", tr)
	}
}

func TestIdentityHoldSkipsTrust(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	const origin = "https://10.0.0.9:631"
	ingest(t, a, id, tlsSnap(origin, "aaaa"), time.Now())
	other := tlsSnap(origin, "zzzz")
	other.Serial = "OTHER"
	ingest(t, a, id, other, time.Now())
	if tr := trustOf(t, a, id, origin); tr.PendingSPKI != "aaaa" {
		t.Fatalf("等待身份确认时不应记录另一台设备的证书：%+v", tr)
	}
}

func tlsServer(t *testing.T) (*httptest.Server, TrustRecord) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") }))
	t.Cleanup(srv.Close)
	tr := TrustRecord{PrinterID: "p_x", Origin: "https://" + srv.Listener.Addr().String(), Revision: 1}
	return srv, tr
}

func authGet(t *testing.T, a *App, tr TrustRecord) error {
	c, release, err := a.authTr.client(tr, netpolicy.ForTesting(), loopback, 2*time.Second)
	if err != nil {
		return err
	}
	defer release()
	resp, err := c.Get(tr.Origin + "/")
	if err == nil {
		resp.Body.Close()
	}
	return err
}

func TestAuthTLSModes(t *testing.T) {
	a := newTestApp(t)
	srv, tr := tlsServer(t)
	good := ipp.SPKIHash(srv.Certificate().RawSubjectPublicKeyInfo)

	tr.Mode = TrustNone
	if err := authGet(t, a, tr); err == nil {
		t.Fatal("未设置信任时不能发送凭据")
	}
	tr.Mode, tr.PinSPKI = TrustPinned, good
	if err := authGet(t, a, tr); err != nil {
		t.Fatalf("固定的公钥一致时应成功：%v", err)
	}
	tr.PinSPKI = strings.Repeat("0", 64)
	if err := authGet(t, a, tr); err == nil {
		t.Fatal("公钥不一致时应失败")
	}
	// CA：httptest 的证书自签名，并包含 127.0.0.1 的 IP SAN
	tr.Mode, tr.PinSPKI = TrustCA, ""
	tr.CAPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	if err := authGet(t, a, tr); err != nil {
		t.Fatalf("由指定 CA 签发且 IP 匹配时应成功：%v", err)
	}
	tr.CAPEM = otherCA(t)
	if err := authGet(t, a, tr); err == nil {
		t.Fatal("其他 CA 签发时应失败")
	}
	tr.Mode = TrustSystem
	if err := authGet(t, a, tr); err == nil {
		t.Fatal("IP 地址不能使用系统证书")
	}
	// 只能通过 HTTPS 发送凭据
	plain := TrustRecord{PrinterID: "p_x", Origin: "http://127.0.0.1:1", Mode: TrustPinned, PinSPKI: good, Revision: 1}
	if err := authGet(t, a, plain); err == nil {
		t.Fatal("HTTP 不能发送凭据")
	}
	// 目标地址策略同样适用
	tr.Mode, tr.PinSPKI = TrustPinned, good
	if _, _, err := a.authTr.client(tr, &netpolicy.Policy{}, loopback, time.Second); !errors.Is(err, netpolicy.ErrDenied) {
		t.Fatalf("默认策略应拒绝回环：%v", err)
	}
}

func TestRetireStopsTransport(t *testing.T) {
	a := newTestApp(t)
	srv, tr := tlsServer(t)
	tr.Mode, tr.PinSPKI = TrustPinned, ipp.SPKIHash(srv.Certificate().RawSubjectPublicKeyInfo)
	c, release, err := a.authTr.client(tr, netpolicy.ForTesting(), loopback, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	resp, err := c.Get(tr.Origin + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	a.authTr.retire(tr.PrinterID, tr.Origin, tr.Revision+1)
	if _, err := c.Get(tr.Origin + "/"); !errors.Is(err, ErrTransportRetired) {
		t.Fatalf("信任变化后旧传输层应停用：%v", err)
	}
	// 停用之后才完成创建的旧版本传输层：登记时拒绝
	if _, _, err := a.authTr.client(tr, netpolicy.ForTesting(), loopback, time.Second); !errors.Is(err, ErrTransportRetired) {
		t.Fatalf("旧版本不应再登记：%v", err)
	}
	// 新版本可以使用
	tr.Revision++
	c2, release2, err := a.authTr.client(tr, netpolicy.ForTesting(), loopback, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = c2.Get(tr.Origin + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	release2()
	// 移除打印机后，任何版本都不能再登记
	a.authTr.retirePrinter(tr.PrinterID)
	if _, _, err := a.authTr.client(tr, netpolicy.ForTesting(), loopback, time.Second); !errors.Is(err, ErrTransportRetired) {
		t.Fatalf("移除后不应再登记：%v", err)
	}
}

func otherCA(t *testing.T) string {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "other"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}
