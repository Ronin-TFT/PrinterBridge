package server

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestEvalIdentity(t *testing.T) {
	v2 := &Credential{Kind: CredSNMPv2c}
	v3 := &Credential{Kind: CredSNMPv3}
	rec := &PrinterRecord{Serial: "ABC123"}
	cases := []struct {
		name string
		rec  *PrinterRecord
		ai   AuthIdentity
		cred *Credential
		pr   idProbe
		want string
	}{
		{"review", &PrinterRecord{IdentityReview: true}, AuthIdentity{AckUnverified: true}, v2, idProbe{}, "identity_review"},
		{"mismatch", rec, AuthIdentity{AckUnverified: true}, v2, idProbe{Serial: "OTHER"}, "identity_mismatch"},
		{"serial ok", rec, AuthIdentity{}, v2, idProbe{Serial: " abc123 "}, ""},
		{"unverified", rec, AuthIdentity{}, v2, idProbe{}, "identity_unverified"},
		{"acked", rec, AuthIdentity{AckUnverified: true}, v2, idProbe{}, ""},
		{"engine unknown", rec, AuthIdentity{}, v3, idProbe{}, "engine_unknown"},
		{"engine pending", rec, AuthIdentity{}, v3, idProbe{EngineID: "80001f88"}, "engine_pending"},
		{"engine changed", rec, AuthIdentity{EnginePin: "80001f88"}, v3, idProbe{EngineID: "80001f89"}, "engine_changed"},
		{"engine ok", rec, AuthIdentity{EnginePin: "80001f88"}, v3, idProbe{EngineID: "80001f88"}, ""},
	}
	for _, c := range cases {
		pin, blk := evalIdentity(c.rec, c.ai, c.cred, c.pr, false)
		got := ""
		if blk != nil {
			got = blk.Code
		}
		if got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
		if c.name == "engine ok" && pin != "80001f88" {
			t.Errorf("engine ok: pin %q", pin)
		}
	}
	if (&Credential{Kind: CredSNMPv2c, PublicRead: true}).NeedsIdentity() {
		t.Error("public-read community 不需要身份确认")
	}
}

func TestGateRequiresIdentity(t *testing.T) {
	a := p1App(t)
	id, _ := addPrinter(t, a)
	c := mkCred(t, a, Credential{Name: "e", Kind: CredHTTPBasic, Username: "u"}, map[string]string{"password": "p"})
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoEWS, Selector: SelPrinter, PrinterID: id, CredentialID: c.ID}); err != nil {
		t.Fatal(err)
	}
	_, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, PrinterID: id})
	if blockCode(err) != "identity_unverified" {
		t.Fatalf("未确认身份时应阻止: %v", err)
	}
	do := adminHandler(t, a)
	if code, body := do("POST", "/printers/"+id+"/auth/ack", `{"ack":true,"revision":0}`); code != 200 {
		t.Fatalf("ack: %d %s", code, body)
	}
	gr, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, PrinterID: id})
	if err != nil {
		t.Fatal(err)
	}
	a.finishSubmission(gr, UseOK)
	var uses []UseResult
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bUses, id, &uses) })
	if len(uses) != 1 || uses[0].Outcome != UseOK || uses[0].CredentialID != c.ID {
		t.Fatalf("uses: %+v", uses)
	}
}

func TestEngineApprove(t *testing.T) {
	a := p1App(t)
	do := adminHandler(t, a)
	id, _ := addPrinter(t, a)
	if _, err := a.policyWrite(func(tx *bolt.Tx) error {
		ai, _ := getAuthIdentity(tx, id)
		ai.PendingEngine, ai.Revision = "80001f8804", ai.Revision+1
		return putJSON(tx, bAuthID, id, ai)
	}); err != nil {
		t.Fatal(err)
	}
	if code, _ := do("POST", "/printers/"+id+"/auth/engine/approve", `{"engine_id":"80001f8805","revision":1}`); code != 409 {
		t.Fatalf("wrong engine: %d", code)
	}
	if code, body := do("POST", "/printers/"+id+"/auth/engine/approve", `{"engine_id":"80001f8804","revision":1}`); code != 200 {
		t.Fatalf("approve: %d %s", code, body)
	}
	_ = a.st.View(func(tx *bolt.Tx) error {
		ai, _ := getAuthIdentity(tx, id)
		if ai.EnginePin != "80001f8804" || ai.PendingEngine != "" {
			t.Fatalf("pin: %+v", ai)
		}
		return nil
	})
	_, body := do("GET", "/trust/pending", "")
	if strings.Contains(string(body), "80001f8804") {
		t.Fatalf("批准后不应仍在待批准列表: %s", body)
	}
}

func TestCooldownSchedule(t *testing.T) {
	want := map[int]time.Duration{1: 0, 2: 15 * time.Minute, 3: 30 * time.Minute, 4: time.Hour, 20: 6 * time.Hour}
	for n, d := range want {
		if got := cooldownFor(n); got != d {
			t.Errorf("cooldownFor(%d)=%v want %v", n, got, d)
		}
	}
}

func TestLockoutAndReset(t *testing.T) {
	clk := newClock(time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC))
	a := p1App(t, withClock(clk))
	id, c := ewsSetup(t, a)
	req := subReq{Proto: ProtoEWS, PrinterID: id}
	for i := 0; i < LockoutAfter; i++ {
		gr, err := a.beginSubmission(context.Background(), req)
		if err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
		a.finishSubmission(gr, UseAuthFailed)
	}
	if _, err := a.beginSubmission(context.Background(), req); blockCode(err) != "cooldown" {
		t.Fatalf("应进入冷却: %v", err)
	}
	clk.Add(16 * time.Minute)
	gr, err := a.beginSubmission(context.Background(), req)
	if err != nil {
		t.Fatalf("冷却结束后应可重试: %v", err)
	}
	a.finishSubmission(gr, UseAuthFailed) // 第 3 次：30 分钟
	clk.Add(20 * time.Minute)
	if _, err := a.beginSubmission(context.Background(), req); blockCode(err) != "cooldown" {
		t.Fatalf("冷却应加倍: %v", err)
	}
	if err := a.resetLockout(context.Background(), id, c.AccountKey(), "test"); err != nil {
		t.Fatal(err)
	}
	gr, err = a.beginSubmission(context.Background(), req)
	if err != nil {
		t.Fatalf("重置后应可使用: %v", err)
	}
	a.finishSubmission(gr, UseOK)
}

func TestV2cNeverLocked(t *testing.T) {
	a := p1App(t)
	id, _ := addPrinter(t, a)
	c := mkCred(t, a, Credential{Name: "pub", Kind: CredSNMPv2c, SNMPVersion: "2c", PublicRead: true}, map[string]string{"community": "public"})
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoSNMP, Selector: SelDefault, CredentialID: c.ID}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		gr, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoSNMP, PrinterID: id})
		if err != nil {
			t.Fatalf("v2c 不应被锁定或要求确认身份: %v", err)
		}
		a.finishSubmission(gr, UseAuthFailed)
	}
}

func TestResetInvalidatesInFlightFailure(t *testing.T) {
	a := p1App(t)
	id, c := ewsSetup(t, a)
	gr, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, PrinterID: id})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.resetLockout(context.Background(), id, c.AccountKey(), "test"); err != nil {
		t.Fatal(err)
	}
	if gr.Ctx.Err() == nil {
		t.Fatal("重置应取消进行中的提交")
	}
	a.finishSubmission(gr, UseAuthFailed)
	_ = a.st.View(func(tx *bolt.Tx) error {
		var lo Lockout
		if err := getJSON(tx, bLockouts, lockoutKey(id, c.AccountKey()), &lo); err == nil {
			t.Fatalf("重置后进行中的失败不应计数: %+v", lo)
		}
		return nil
	})
}

func TestSubmissionsSerializedPerAccount(t *testing.T) {
	a := p1App(t)
	id, _ := ewsSetup(t, a)
	req := subReq{Proto: ProtoEWS, PrinterID: id}
	gr, err := a.beginSubmission(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := a.beginSubmission(ctx, req); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("同一域同时只能有一个提交: %v", err)
	}
	a.finishSubmission(gr, UseOK)
	gr, err = a.beginSubmission(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	a.finishSubmission(gr, UseOK)
}

func TestPolicyWriteCancelsStaleSubmissions(t *testing.T) {
	a := p1App(t)
	id, c := ewsSetup(t, a)
	gr, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, PrinterID: id})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		<-gr.Ctx.Done()
		a.finishSubmission(gr, UseError)
	}()
	pr, err := a.policyWrite(func(tx *bolt.Tx) error {
		var cc Credential
		_ = getJSON(tx, bCreds, c.ID, &cc)
		cc.Revision++
		return putJSON(tx, bCreds, cc.ID, cc)
	})
	if err != nil {
		t.Fatal(err)
	}
	if pr.InFlightCancelled != 1 || !pr.Drained {
		t.Fatalf("policy result: %+v", pr)
	}
	// 与该提交无关的修改不取消
	gr2, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, PrinterID: id})
	if err != nil {
		t.Fatal(err)
	}
	pr, err = a.policyWrite(func(tx *bolt.Tx) error { return addAudit(tx, a.now(), "t", "noop", "", "") })
	if err != nil || pr.InFlightCancelled != 0 || gr2.Ctx.Err() != nil {
		t.Fatalf("无关修改不应取消: %+v %v", pr, err)
	}
	a.finishSubmission(gr2, UseOK)
}

func TestSupersededObservationDropped(t *testing.T) {
	a := p1App(t)
	id, c := ewsSetup(t, a)
	gr, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, PrinterID: id})
	if err != nil {
		t.Fatal(err)
	}
	fp := gr.FP
	a.finishSubmission(gr, UseOK)
	if _, err := a.policyWrite(func(tx *bolt.Tx) error {
		var cc Credential
		_ = getJSON(tx, bCreds, c.ID, &cc)
		cc.Revision++
		return putJSON(tx, bCreds, cc.ID, cc)
	}); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	if _, err := a.Ingest(Observation{PrinterID: id, Address: "10.0.0.9", Snapshot: snap(toner("Cyan", "cyan", 50)), Policy: []policyFP{fp}, At: at}); err != nil {
		t.Fatal(err)
	}
	_ = a.st.View(func(tx *bolt.Tx) error {
		var p PrinterRecord
		_ = getJSON(tx, bPrinters, id, &p)
		if p.Latest != nil {
			t.Fatal("策略失效后的数据应作废")
		}
		if !p.LastAttemptAt.Equal(at) {
			t.Fatalf("仍应记录尝试时间: %v", p.LastAttemptAt)
		}
		return nil
	})
	// 有效策略正常入库
	gr, err = a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, PrinterID: id})
	if err != nil {
		t.Fatal(err)
	}
	a.finishSubmission(gr, UseOK)
	if _, err := a.Ingest(Observation{PrinterID: id, Address: "10.0.0.9", Snapshot: snap(toner("Cyan", "cyan", 50)), Policy: []policyFP{gr.FP}, At: at.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	_ = a.st.View(func(tx *bolt.Tx) error {
		var p PrinterRecord
		_ = getJSON(tx, bPrinters, id, &p)
		if p.Latest == nil {
			t.Fatal("有效策略的数据应写入")
		}
		return nil
	})
}

func TestUnverifiedIdentityListedAsPending(t *testing.T) {
	a := p1App(t)
	do := adminHandler(t, a)
	id, _ := addPrinter(t, a)
	c := mkCred(t, a, Credential{Name: "priv", Kind: CredSNMPv2c, SNMPVersion: "2c"}, map[string]string{"community": "private-comm"})
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoSNMP, Selector: SelDefault, CredentialID: c.ID}); err != nil {
		t.Fatal(err)
	}
	req := subReq{Proto: ProtoSNMP, PrinterID: id}
	_, err := a.beginSubmission(context.Background(), req)
	if blockCode(err) != "identity_unverified" {
		t.Fatalf("应阻止: %v", err)
	}
	a.applyBlock(req, err)
	_, body := do("GET", "/trust/pending", "")
	if !strings.Contains(string(body), `"kind":"identity"`) {
		t.Fatalf("待批准列表应包含身份确认: %s", body)
	}
	if code, b := do("POST", "/printers/"+id+"/auth/ack", `{"ack":true,"revision":0}`); code != 200 {
		t.Fatalf("ack: %d %s", code, b)
	}
	_, body = do("GET", "/trust/pending", "")
	if strings.Contains(string(body), `"kind":"identity"`) {
		t.Fatalf("确认后应移出列表: %s", body)
	}
}

func TestNoAuthV3NotLockable(t *testing.T) {
	if (&Credential{Kind: CredSNMPv3, Username: "u"}).Lockable() {
		t.Fatal("不认证的 SNMPv3 不应参与失败锁定")
	}
	if !(&Credential{Kind: CredSNMPv3, Username: "u", AuthProto: "SHA"}).Lockable() {
		t.Fatal("认证的 SNMPv3 应参与失败锁定")
	}
}

func TestEngineApproveMergesLockoutFirst(t *testing.T) {
	a := p1App(t)
	do := adminHandler(t, a)
	idA, _ := addPrinter(t, a)
	recB := PrinterRecord{ID: newID("p"), Address: "10.0.0.10", Enabled: true, CreatedAt: a.now().Add(time.Hour)}
	if err := a.st.Update(func(tx *bolt.Tx) error {
		_ = tx.Bucket(bAddr).Put([]byte(recB.Address), []byte(recB.ID))
		return putJSON(tx, bPrinters, recB.ID, recB)
	}); err != nil {
		t.Fatal(err)
	}
	c := mkCred(t, a, Credential{Name: "v3", Kind: CredSNMPv3, Username: "admin", AuthProto: "SHA"}, map[string]string{"auth_pass": "authpass123"})
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoSNMP, Selector: SelDefault, CredentialID: c.ID}); err != nil {
		t.Fatal(err)
	}
	const eng = "80001f8804aa"
	// A 已批准该引擎，且账号在 A 上冷却中
	if err := a.linkIdentity(context.Background(), "engine:"+eng, idA, "test"); err != nil {
		t.Fatal(err)
	}
	if err := a.st.Update(func(tx *bolt.Tx) error {
		return putJSON(tx, bLockouts, lockoutKey(idA, c.AccountKey()), Lockout{DeviceID: idA, AccountKey: c.AccountKey(),
			Failures: 2, CooldownUntil: a.now().Add(time.Hour)})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.policyWrite(func(tx *bolt.Tx) error {
		ai, _ := getAuthIdentity(tx, recB.ID)
		ai.PendingEngine, ai.Revision = eng, ai.Revision+1
		return putJSON(tx, bAuthID, recB.ID, ai)
	}); err != nil {
		t.Fatal(err)
	}
	if code, body := do("POST", "/printers/"+recB.ID+"/auth/engine/approve", `{"engine_id":"`+eng+`","revision":1}`); code != 200 {
		t.Fatalf("approve: %d %s", code, body)
	}
	_, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoSNMP, PrinterID: recB.ID, Probe: idProbe{EngineID: eng}})
	if blockCode(err) != "cooldown" {
		t.Fatalf("批准后应继承同一设备的冷却: %v", err)
	}
}

func TestAcceptIdentityInvalidatesOldFingerprints(t *testing.T) {
	a := p1App(t)
	do := adminHandler(t, a)
	id, _ := ewsSetup(t, a)
	gr, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, PrinterID: id})
	if err != nil {
		t.Fatal(err)
	}
	fp := gr.FP
	a.finishSubmission(gr, UseOK)
	// 进入身份待确认，再确认为新设备
	if err := a.st.Update(func(tx *bolt.Tx) error {
		var p PrinterRecord
		_ = getJSON(tx, bPrinters, id, &p)
		p.IdentityReview, p.PendingSerial, p.ReviewID = true, "NEW1", "rv1"
		return putJSON(tx, bPrinters, id, p)
	}); err != nil {
		t.Fatal(err)
	}
	if code, body := do("POST", "/printers/"+id+"/accept-identity", `{"pending_serial":"NEW1","review_id":"rv1"}`); code != 200 {
		t.Fatalf("accept: %d %s", code, body)
	}
	_ = a.st.View(func(tx *bolt.Tx) error {
		if fpValid(tx, fp) {
			t.Fatal("确认新设备后，之前的采集结果应作废")
		}
		ai, _ := getAuthIdentity(tx, id)
		if ai.AckUnverified {
			t.Fatal("旧设备的确认不应沿用到新设备")
		}
		return nil
	})
}

func TestAliasChainStaysFlat(t *testing.T) {
	a := p1App(t)
	base := a.now()
	var ids []string
	for i := 0; i < 20; i++ {
		rec := PrinterRecord{ID: newID("p"), Address: "10.0.1." + strings.Repeat("1", 1) + string(rune('0'+i%10)), Enabled: true,
			CreatedAt: base.Add(-time.Duration(i) * time.Hour)} // 越往后越早创建
		if err := a.st.Update(func(tx *bolt.Tx) error { return putJSON(tx, bPrinters, rec.ID, rec) }); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, rec.ID)
	}
	// 同一身份依次关联到越来越早的记录：每次合并保留更早的那个
	for _, id := range ids {
		if err := a.linkIdentity(context.Background(), "serial:same", id, "test"); err != nil {
			t.Fatal(err)
		}
	}
	oldest := ids[len(ids)-1]
	_ = a.st.View(func(tx *bolt.Tx) error {
		for _, id := range ids {
			if got := canonDevice(tx, id); got != oldest {
				t.Fatalf("%s 应解析到最早的记录 %s，得到 %s", id, oldest, got)
			}
			if v := tx.Bucket(bAliases).Get([]byte(devAliasPrefix + id)); v != nil && string(v) != oldest {
				t.Fatalf("别名链未压平: %s -> %s", id, v)
			}
		}
		return nil
	})
}

func TestMergeBarrierWaitsForAccounting(t *testing.T) {
	old := drainTimeout
	drainTimeout = 100 * time.Millisecond
	t.Cleanup(func() { drainTimeout = old })
	a := p1App(t)
	idA, c := ewsSetup(t, a) // A 较早创建
	recB := PrinterRecord{ID: newID("p"), Address: "10.0.0.10", Enabled: true, CreatedAt: a.now().Add(time.Hour)}
	if err := a.st.Update(func(tx *bolt.Tx) error { return putJSON(tx, bPrinters, recB.ID, recB) }); err != nil {
		t.Fatal(err)
	}
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoEWS, Selector: SelPrinter, PrinterID: recB.ID, CredentialID: c.ID}); err != nil {
		t.Fatal(err)
	}
	ackIdentity(t, a, recB.ID)
	if err := a.linkIdentity(context.Background(), "serial:x", recB.ID, "test"); err != nil {
		t.Fatal(err)
	}
	grA, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, PrinterID: idA})
	if err != nil {
		t.Fatal(err)
	}
	// 合并 A 和 B：A 上的提交被取消，但还没记账
	if err := a.linkIdentity(context.Background(), "serial:x", idA, "test"); err != nil {
		t.Fatal(err)
	}
	if grA.Ctx.Err() == nil {
		t.Fatal("合并应取消进行中的提交")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := a.beginSubmission(ctx, subReq{Proto: ProtoEWS, PrinterID: recB.ID}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("被取消的提交记账前，合并后的域不应接受新提交: %v", err)
	}
	a.finishSubmission(grA, UseAuthFailed)
	gr, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, PrinterID: recB.ID})
	if err != nil {
		t.Fatalf("记账后应可继续: %v", err)
	}
	a.finishSubmission(gr, UseAuthFailed)
	if _, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, PrinterID: recB.ID}); blockCode(err) != "cooldown" {
		t.Fatalf("两次失败（含合并前的那次）应进入冷却: %v", err)
	}
}

func TestObservedSerialChangeCancelsSubmissions(t *testing.T) {
	a := p1App(t)
	id, _ := ewsSetup(t, a)
	at := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	ingest(t, a, id, snap(toner("Cyan", "cyan", 50)), at) // 序列号 S 成为基准
	gr, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, PrinterID: id})
	if err != nil {
		t.Fatal(err)
	}
	other := snap(toner("Cyan", "cyan", 50))
	other.Serial = "OTHER"
	ingest(t, a, id, other, at.Add(time.Minute))
	var p PrinterRecord
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bPrinters, id, &p) })
	if !p.IdentityReview {
		t.Fatal("序列号变化应进入身份待确认")
	}
	if gr.Ctx.Err() == nil {
		t.Fatal("进入身份待确认后，进行中的提交应被取消")
	}
	a.finishSubmission(gr, UseError)
	if _, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, PrinterID: id}); blockCode(err) != "identity_review" {
		t.Fatalf("身份待确认时不应发送凭据: %v", err)
	}
}

func TestReviewClearedBeforeSweepStillInvalidates(t *testing.T) {
	a := p1App(t)
	id, _ := ewsSetup(t, a)
	at := time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)
	ingest(t, a, id, snap(toner("Cyan", "cyan", 50)), at)
	gr, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, PrinterID: id})
	if err != nil {
		t.Fatal(err)
	}
	defer a.finishSubmission(gr, UseError)
	// 不经过 Ingest 的取消步骤：直接执行事务部分，模拟进入待确认后、取消前又被另一次采集自动解除
	other := snap(toner("Cyan", "cyan", 50))
	other.Serial = "OTHER"
	if _, review, err := a.ingest(Observation{PrinterID: id, Address: "10.0.0.9", Snapshot: other, At: at.Add(time.Minute)}); err != nil || !review {
		t.Fatalf("应进入待确认: %v %v", review, err)
	}
	if _, _, err := a.ingest(Observation{PrinterID: id, Address: "10.0.0.9", Snapshot: snap(toner("Cyan", "cyan", 50)), At: at.Add(2 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	var p PrinterRecord
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bPrinters, id, &p) })
	if p.IdentityReview {
		t.Skip("原序列号再次出现时未自动解除待确认，此场景不适用")
	}
	a.cancelStale()
	if gr.Ctx.Err() == nil {
		t.Fatal("自动解除待确认后，进入待确认之前登记的提交仍应被取消")
	}
}

// 数据函数不经过闸门也能单独测试：失败计数、冷却、成功清除、重置期间的失败不计数
func TestNoteLockoutData(t *testing.T) {
	a := newTestApp(t)
	now := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	get := func() (lo Lockout) {
		_ = a.st.View(func(tx *bolt.Tx) error { _ = getJSON(tx, bLockouts, lockoutKey("d", "acct"), &lo); return nil })
		return
	}
	note := func(outcome string, count bool) {
		t.Helper()
		if err := a.st.Update(func(tx *bolt.Tx) error { return noteLockout(tx, "d", "acct", outcome, count, now) }); err != nil {
			t.Fatal(err)
		}
	}
	note(UseAuthFailed, true)
	note(UseError, true)       // 其他错误不计数
	note(UseAuthFailed, false) // 管理员已重置：不计数
	if lo := get(); lo.Failures != 1 || !lo.CooldownUntil.IsZero() {
		t.Fatalf("应只记 1 次失败、未冷却：%+v", lo)
	}
	note(UseAuthFailed, true)
	var blk *gateBlock
	_ = a.st.View(func(tx *bolt.Tx) error { blk = lockoutBlock(tx, "d", "acct", now.Add(time.Minute)); return nil })
	if lo := get(); lo.Failures != 2 || blk == nil || blk.Code != "cooldown" {
		t.Fatalf("第 2 次失败应冷却：%+v %v", lo, blk)
	}
	note(UseOK, true)
	if lo := get(); lo.Failures != 0 {
		t.Fatalf("成功应清除：%+v", lo)
	}
}

func TestRecordUseKeepsLatest(t *testing.T) {
	a := newTestApp(t)
	t0 := time.Date(2026, 1, 1, 8, 0, 0, 0, time.UTC)
	err := a.st.Update(func(tx *bolt.Tx) error {
		for i := range MaxUseResults + 5 {
			if err := recordUse(tx, "p", UseResult{CredentialID: "c", At: t0.Add(time.Duration(i) * time.Minute), Outcome: UseOK}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var uses []UseResult
	_ = a.st.View(func(tx *bolt.Tx) error { uses, err = loadUses(tx, "p"); return err })
	if err != nil || len(uses) != MaxUseResults || !uses[len(uses)-1].At.Equal(t0.Add(time.Duration(MaxUseResults+4)*time.Minute)) {
		t.Fatalf("应保留最近 %d 条：%d %v", MaxUseResults, len(uses), err)
	}
}
