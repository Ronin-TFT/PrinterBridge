package server

import (
	"context"
	"net/netip"
	"testing"

	bolt "go.etcd.io/bbolt"
)

func TestScanSharesLockoutWithKnownPrinter(t *testing.T) {
	a := p1App(t)
	id, c := ewsSetup(t, a)
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoEWS, Selector: SelCIDR, CIDR: "10.0.0.0/24", CredentialID: c.ID}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < LockoutAfter; i++ {
		gr, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, PrinterID: id})
		if err != nil {
			t.Fatal(err)
		}
		a.finishSubmission(gr, UseAuthFailed)
	}
	_, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, IP: netip.MustParseAddr("10.0.0.9")})
	if blockCode(err) != "cooldown" {
		t.Fatalf("扫描已知地址应共用锁定: %v", err)
	}
	// 扫描到已在清单中的地址按该打印机处理（绑定、身份、引擎 ID）
	if got := a.knownPrinter(netip.MustParseAddr("10.0.0.9")); got != id {
		t.Fatalf("knownPrinter: %q", got)
	}
	// 新地址：需要确认身份的凭据一律不发送
	if _, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoEWS, IP: netip.MustParseAddr("10.0.0.77")}); blockCode(err) != "scan_unapproved" {
		t.Fatalf("新地址不应使用需要确认身份的凭据: %v", err)
	}
}

func TestScanUnknownOnlyPublicRead(t *testing.T) {
	a := p1App(t)
	priv := mkCred(t, a, Credential{Name: "priv", Kind: CredSNMPv2c, SNMPVersion: "2c"}, map[string]string{"community": "private-comm"})
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoSNMP, Selector: SelCIDR, CIDR: "10.0.0.0/24", CredentialID: priv.ID}); err != nil {
		t.Fatal(err)
	}
	pub := mkCred(t, a, Credential{Name: "pub", Kind: CredSNMPv2c, SNMPVersion: "2c", PublicRead: true}, map[string]string{"community": "public"})
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoSNMP, Selector: SelCIDR, CIDR: "10.0.1.0/24", CredentialID: pub.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoSNMP, IP: netip.MustParseAddr("10.0.0.50")}); blockCode(err) != "scan_unapproved" {
		t.Fatalf("私有 community 不应发给新地址: %v", err)
	}
	gr, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoSNMP, IP: netip.MustParseAddr("10.0.1.50")})
	if err != nil {
		t.Fatalf("公开只读 community 可用于新地址: %v", err)
	}
	a.finishSubmission(gr, UseOK)
}

func TestSupersededScanDoesNotCreateRecord(t *testing.T) {
	a := p1App(t)
	c := mkCred(t, a, Credential{Name: "pub", Kind: CredSNMPv2c, SNMPVersion: "2c", PublicRead: true}, map[string]string{"community": "public"})
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoSNMP, Selector: SelDefault, CredentialID: c.ID}); err != nil {
		t.Fatal(err)
	}
	gr, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoSNMP, IP: netip.MustParseAddr("10.0.0.88")})
	if err != nil {
		t.Fatal(err)
	}
	a.finishSubmission(gr, UseOK)
	if _, err := a.policyWrite(func(tx *bolt.Tx) error { return bumpBindingsRev(tx) }); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Ingest(Observation{Address: "10.0.0.88", Snapshot: snap(toner("Cyan", "cyan", 50)), FromScan: true, At: a.now(), Policy: []policyFP{gr.FP}}); err != nil {
		t.Fatal(err)
	}
	_ = a.st.View(func(tx *bolt.Tx) error {
		if tx.Bucket(bAddr).Get([]byte("10.0.0.88")) != nil {
			t.Fatal("作废的扫描结果不应加入清单")
		}
		recs, _ := listJSON[PrinterRecord](tx, bPrinters)
		for _, r := range recs {
			if r.Address == "10.0.0.88" {
				t.Fatal("不应留下空记录")
			}
		}
		return nil
	})
}
