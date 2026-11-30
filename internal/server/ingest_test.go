package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// 网络打印机：SNMP 失败而补充的 IPP 读到了数据——数据照常写入，但按“主要阶段失败”计入离线
func TestReachabilityFollowsPrimaryStage(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	mk := func(snmpOutcome string) *model.Printer {
		p := snap(toner("Black", "black", 40))
		p.Supplies[0].Source, p.Supplies[0].Scope = model.SourceIPP, model.ScopeIPP
		sn := stg(model.SourceSNMP, snmpOutcome, false, model.ScopeSNMP)
		if snmpOutcome == model.OutcomeFailed {
			sn.Error = "timeout"
		}
		p.Stages = []model.StageOutcome{sn, stg(model.SourceIPP, model.OutcomeOK, true, model.ScopeIPP)}
		return p
	}
	now := time.Now()
	for i := range OfflineAfter {
		ingest(t, a, id, mk(model.OutcomeFailed), now.Add(time.Duration(i)*time.Minute))
	}
	rec := recOf(t, a, id)
	if rec.Reachability != ReachUnreachable || rec.FailureCount != OfflineAfter || !strings.Contains(rec.LastError, "timeout") {
		t.Fatalf("SNMP 失败时应计入离线：%+v", rec)
	}
	if len(rec.Slots) != 1 || rec.Slots[0].LastPercent != 40 {
		t.Fatalf("IPP 读到的数据仍应写入：%+v", rec.Slots)
	}
	// 关闭 SNMP（阶段为 skipped）时，IPP 是主要阶段
	ingest(t, a, id, mk(model.OutcomeSkipped), now.Add(time.Hour))
	if rec := recOf(t, a, id); rec.Reachability != ReachReachable || rec.FailureCount != 0 {
		t.Fatalf("SNMP 关闭、IPP 成功时应在线：%+v", rec)
	}
	// 共享队列只看 IPP
	ok, _ := primaryStage(EndpointIPPQueue, mk(model.OutcomeFailed))
	if !ok {
		t.Fatal("共享队列的主要阶段是 IPP")
	}
}

func TestSerialSurvivesSerialLessSnapshot(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	t0 := time.Now()
	devA := snap(toner("Cyan", "cyan", 50))
	ingest(t, a, id, devA, t0)
	noSerial := snap(toner("Cyan", "cyan", 50))
	noSerial.Serial = ""
	ingest(t, a, id, noSerial, t0.Add(time.Minute))
	devB := snap(toner("Cyan", "cyan", 90))
	devB.Serial = "OTHER"
	ingest(t, a, id, devB, t0.Add(2*time.Minute))
	var rec PrinterRecord
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bPrinters, id, &rec) })
	if !rec.IdentityReview || rec.PendingSerial != "OTHER" {
		t.Fatalf("序列号 S →（未读到）→ OTHER 应进入待确认：review=%v pending=%q", rec.IdentityReview, rec.PendingSerial)
	}
	pts, _ := a.st.History(id, rec.Slots[0].ID, t0.Add(-time.Hour), t0.Add(time.Hour), 0)
	for _, p := range pts {
		if p.Percent == 90 {
			t.Fatal("待确认的新设备读数不应写入旧设备的历史")
		}
	}
}

func TestAcceptIdentityOnlyOnce(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	t0 := time.Now()
	devA := snap(toner("Cyan", "cyan", 50))
	devB := snap(toner("Cyan", "cyan", 90))
	devB.Serial = "B"
	ingest(t, a, id, devA, t0)
	ingest(t, a, id, devB, t0.Add(time.Minute))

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
	accept := func(serial, review string) int {
		body := `{"pending_serial":"` + serial + `","review_id":"` + review + `"}`
		req := httptest.NewRequest("POST", "/api/v1/printers/"+id+"/accept-identity", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sess})
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		return rr.Code
	}
	record := func() PrinterRecord {
		var rec PrinterRecord
		_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bPrinters, id, &rec) })
		return rec
	}
	staleTab := record().ReviewID // 第二个标签页显示的 A→B 确认
	if code := accept("WRONG", staleTab); code != 409 {
		t.Fatalf("序列号不对应 409，得到 %d", code)
	}
	if code := accept("B", staleTab); code != 200 {
		t.Fatalf("确认失败：%d", code)
	}
	if r := record(); r.Serial != "B" {
		t.Fatalf("确认后 B 应成为身份基准，得到 %q", r.Serial)
	}
	ingest(t, a, id, devB, t0.Add(2*time.Minute))
	if code := accept("B", staleTab); code != 409 {
		t.Fatalf("重复确认应 409，得到 %d", code)
	}
	// A 回来并被确认，随后 B 又出现：旧标签页的确认不能用于这次新的待确认
	ingest(t, a, id, devA, t0.Add(3*time.Minute))
	if code := accept("S", record().ReviewID); code != 200 {
		t.Fatalf("确认 A 失败：%d", code)
	}
	ingest(t, a, id, devA, t0.Add(4*time.Minute))
	ingest(t, a, id, devB, t0.Add(5*time.Minute))
	if !record().IdentityReview {
		t.Fatal("B 再次出现应进入待确认")
	}
	if code := accept("B", staleTab); code != 409 {
		t.Fatalf("旧页面的确认不应对新的待确认生效，得到 %d", code)
	}
	if rec := record(); rec.Latest == nil || len(rec.Slots) == 0 {
		t.Fatal("被拒绝的确认不应删除数据")
	}
}

func TestIdentityReviewFollowsObservations(t *testing.T) {
	a := newTestApp(t)
	id, _ := addPrinter(t, a)
	t0 := time.Now()
	dev := func(serial string, pct int) *model.Printer {
		p := snap(toner("Cyan", "cyan", pct))
		p.Serial = serial
		return p
	}
	rec := func() PrinterRecord {
		var r PrinterRecord
		_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bPrinters, id, &r) })
		return r
	}
	ingest(t, a, id, dev("A", 50), t0)
	ingest(t, a, id, dev("B", 60), t0.Add(time.Minute))
	rB := rec().ReviewID
	// 待确认 B 期间出现 C：改为待确认 C，B 的确认编号失效
	ingest(t, a, id, dev("C", 70), t0.Add(2*time.Minute))
	if r := rec(); !r.IdentityReview || r.PendingSerial != "C" || r.ReviewID == rB {
		t.Fatalf("应改为待确认 C 并换新编号：%+v", r)
	}
	// 原设备 A 回来：取消待确认，照常写入
	ingest(t, a, id, dev("A", 40), t0.Add(3*time.Minute))
	if r := rec(); r.IdentityReview || r.Latest == nil || r.Latest.Serial != "A" || r.Slots[0].LastPercent != 40 {
		t.Fatalf("原设备回来应取消待确认并更新数据：%+v", r)
	}
	// 确认换成 B 后，B 成为基准：再出现 C 仍需确认
	ingest(t, a, id, dev("B", 60), t0.Add(4*time.Minute))
	_ = a.st.Update(func(tx *bolt.Tx) error {
		var p PrinterRecord
		_ = getJSON(tx, bPrinters, id, &p)
		p.Serial = p.PendingSerial
		p.Latest, p.Slots, p.IdentityReview, p.PendingSerial, p.ReviewID = nil, nil, false, "", ""
		return putJSON(tx, bPrinters, id, p)
	})
	ingest(t, a, id, dev("C", 70), t0.Add(5*time.Minute))
	if r := rec(); !r.IdentityReview || r.PendingSerial != "C" {
		t.Fatalf("确认 B 后出现 C 应需要确认：%+v", r)
	}
}
