package server

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
)

func TestCredentialAPISecrets(t *testing.T) {
	a := p1App(t)
	do := adminHandler(t, a)
	const secret = "very-private-community"
	code, body := do("POST", "/credentials", `{"name":"c1","kind":"snmp_v2c","snmp_version":"2c","secrets":{"community":{"op":"replace","value":"`+secret+`"}}}`)
	if code != 201 {
		t.Fatalf("create: %d %s", code, body)
	}
	if strings.Contains(string(body), secret) {
		t.Fatal("响应中出现了明文密钥")
	}
	var cr struct {
		Data struct {
			Credential map[string]any `json:"credential"`
		} `json:"data"`
	}
	_ = json.Unmarshal(body, &cr)
	c := cr.Data.Credential
	if c["has_community"] != true {
		t.Fatalf("has_community: %v", c)
	}
	id := c["id"].(string)

	// 存储中是密文，AAD 绑定到凭据 ID
	var stored Credential
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bCreds, id, &stored) })
	if strings.Contains(stored.Sealed["community"], secret) {
		t.Fatal("密钥未加密")
	}
	if v, err := a.openSecret(&stored, "community"); err != nil || v != secret {
		t.Fatalf("openSecret: %q %v", v, err)
	}

	// keep 保持；旧版本号 409；clear 后缺少 community 400
	if code, body := do("PATCH", "/credentials/"+id, `{"revision":1,"name":"c1b","snmp_version":"2c","secrets":{"community":{"op":"keep"}}}`); code != 200 {
		t.Fatalf("patch keep: %d %s", code, body)
	}
	if code, _ := do("PATCH", "/credentials/"+id, `{"revision":1,"name":"x","snmp_version":"2c"}`); code != 409 {
		t.Fatalf("stale patch: %d", code)
	}
	if code, _ := do("PATCH", "/credentials/"+id, `{"revision":2,"name":"x","snmp_version":"2c","secrets":{"community":{"op":"clear"}}}`); code != 400 {
		t.Fatalf("clear required secret: %d", code)
	}
	if code, _ := do("PATCH", "/credentials/"+id, `{"revision":2,"name":"x","kind":"snmp_v3"}`); code != 400 {
		t.Fatalf("kind change: %d", code)
	}

	// SNMPv3 密码至少 8 个字符；未知字段拒绝
	if code, _ := do("POST", "/credentials", `{"name":"v3","kind":"snmp_v3","username":"u","auth_proto":"SHA","secrets":{"auth_pass":{"op":"replace","value":"short"}}}`); code != 400 {
		t.Fatalf("short v3 pass: %d", code)
	}
	if code, _ := do("POST", "/credentials", `{"name":"v2","kind":"snmp_v2c","snmp_version":"2c","secrets":{"password":{"op":"replace","value":"abcdefgh"}}}`); code != 400 {
		t.Fatalf("unknown field: %d", code)
	}

	// 列表也不返回密钥
	_, body = do("GET", "/credentials", "")
	if strings.Contains(string(body), secret) || strings.Contains(string(body), "sealed") {
		t.Fatalf("列表泄露: %s", body)
	}

	// 审计记录了创建和修改，不含明文
	_, body = do("GET", "/audit", "")
	if !strings.Contains(string(body), "credential.create") || !strings.Contains(string(body), "credential.update") || strings.Contains(string(body), secret) {
		t.Fatalf("audit: %s", body)
	}
}

func TestCredentialDeleteNeedsFreshPreview(t *testing.T) {
	a := p1App(t)
	do := adminHandler(t, a)
	c := mkCred(t, a, Credential{Name: "c", Kind: CredSNMPv2c, SNMPVersion: "2c"}, map[string]string{"community": "abc"})
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoSNMP, Selector: SelDefault, CredentialID: c.ID}); err != nil {
		t.Fatal(err)
	}
	var brev uint64
	_ = a.st.View(func(tx *bolt.Tx) error { brev = bindingsRev(tx); return nil })
	if code, _ := do("DELETE", "/credentials/"+c.ID+"?revision=1&bindings_rev=0", ""); code != 409 {
		t.Fatalf("stale bindings_rev: %d", code)
	}
	if code, body := do("DELETE", "/credentials/"+c.ID+"?revision=1&bindings_rev="+u64s(brev), ""); code != 200 {
		t.Fatalf("delete: %d %s", code, body)
	}
	_ = a.st.View(func(tx *bolt.Tx) error {
		bs, _ := listJSON[Binding](tx, bBindings)
		if len(bs) != 0 {
			t.Fatalf("引用的绑定未删除: %v", bs)
		}
		return nil
	})
}

func TestResolutionOrder(t *testing.T) {
	a := p1App(t)
	id, _ := addPrinter(t, a) // 10.0.0.9
	mk := func(n string) Credential {
		return mkCred(t, a, Credential{Name: n, Kind: CredSNMPv2c, SNMPVersion: "2c"}, map[string]string{"community": "c-" + n})
	}
	def, wide, narrow, direct := mk("def"), mk("wide"), mk("narrow"), mk("direct")

	if r := resolve(t, a, ProtoSNMP, id, "10.0.0.9"); r.Cred != nil {
		t.Fatal("没有绑定时不应有凭据")
	}
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoSNMP, Selector: SelDefault, CredentialID: def.ID}); err != nil {
		t.Fatal(err)
	}
	if r := resolve(t, a, ProtoSNMP, id, "10.0.0.9"); r.Cred == nil || r.Cred.ID != def.ID {
		t.Fatal("应使用默认绑定")
	}
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoSNMP, Selector: SelCIDR, CIDR: "10.0.0.0/8", CredentialID: wide.ID}); err != nil {
		t.Fatal(err)
	}
	nb, err := mkBinding(t, a, Binding{Protocol: ProtoSNMP, Selector: SelCIDR, CIDR: "10.0.0.5/24", CredentialID: narrow.ID})
	if err != nil {
		t.Fatal(err)
	}
	if nb.CIDR != "10.0.0.0/24" {
		t.Fatalf("网段应规范化: %s", nb.CIDR)
	}
	if r := resolve(t, a, ProtoSNMP, id, "10.0.0.9"); r.Cred == nil || r.Cred.ID != narrow.ID {
		t.Fatal("应使用最长前缀网段")
	}
	if r := resolve(t, a, ProtoSNMP, "", "10.1.0.1"); r.Cred == nil || r.Cred.ID != wide.ID {
		t.Fatal("扫描地址应按网段解析")
	}
	// 同一范围重复（不论品牌）→ 409
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoSNMP, Selector: SelCIDR, CIDR: "10.0.0.0/24", Vendor: "HP", CredentialID: wide.ID}); err == nil {
		t.Fatal("重复范围应被拒绝")
	}
	// 品牌过滤只能缩小：打印机没有品牌时不适用
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoSNMP, Selector: SelPrinter, PrinterID: id, Vendor: "HP", CredentialID: direct.ID}); err != nil {
		t.Fatal(err)
	}
	if r := resolve(t, a, ProtoSNMP, id, "10.0.0.9"); r.Cred == nil || r.Cred.ID != narrow.ID {
		t.Fatal("品牌不匹配的绑定不应适用")
	}
	// 类型不符
	ews := mkCred(t, a, Credential{Name: "e", Kind: CredHTTPBasic, Username: "u"}, map[string]string{"password": "p"})
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoSNMP, Selector: SelCIDR, CIDR: "192.168.0.0/16", CredentialID: ews.ID}); err == nil {
		t.Fatal("凭据类型与协议不符应被拒绝")
	}
	// deny 阻止继承
	if _, err := mkBinding(t, a, Binding{Protocol: ProtoSNMP, Selector: SelCIDR, CIDR: "10.0.0.9/32", Deny: true}); err != nil {
		t.Fatal(err)
	}
	if r := resolve(t, a, ProtoSNMP, id, "10.0.0.9"); r.Cred != nil || r.Binding == nil || !r.Binding.Deny {
		t.Fatal("deny 应阻止回退到更宽的绑定")
	}
	// 停用的凭据也不回退
	if _, err := a.policyWrite(func(tx *bolt.Tx) error {
		bs, _ := listJSON[Binding](tx, bBindings)
		for _, b := range bs {
			if b.Deny {
				_ = del(tx, bBindings, b.ID)
			}
		}
		var c Credential
		_ = getJSON(tx, bCreds, narrow.ID, &c)
		c.Enabled = false
		c.Revision++
		_ = putJSON(tx, bCreds, c.ID, c)
		return bumpBindingsRev(tx)
	}); err != nil {
		t.Fatal(err)
	}
	if r := resolve(t, a, ProtoSNMP, id, "10.0.0.9"); r.Cred != nil {
		t.Fatal("停用的凭据不应回退到更宽的绑定")
	}
}

func TestMigrateLegacyCommunity(t *testing.T) {
	a := p1App(t)
	id, _ := addPrinter(t, a)
	err := a.st.Update(func(tx *bolt.Tx) error {
		var s Settings
		if err := getJSON(tx, bSettings, "main", &s); err != nil {
			return err
		}
		enc, err := a.sec.Seal("legacy-comm", "settings/community")
		if err != nil {
			return err
		}
		s.SNMPVersion, s.CommunityEnc = "2c", enc
		if err := putJSON(tx, bSettings, "main", s); err != nil {
			return err
		}
		if err := tx.Bucket(bMeta).Delete(keyCredMigration); err != nil {
			return err
		}
		if err := a.migrateCredentials(tx, a.now()); err != nil {
			return err
		}
		return a.migrateCredentials(tx, a.now()) // 可重复执行
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = a.st.View(func(tx *bolt.Tx) error {
		cs, _ := listJSON[Credential](tx, bCreds)
		bs, _ := listJSON[Binding](tx, bBindings)
		if len(cs) != 1 || len(bs) != 1 || bs[0].Selector != SelDefault || bs[0].CredentialID != cs[0].ID {
			t.Fatalf("迁移结果: %v %v", cs, bs)
		}
		if v, err := a.openSecret(&cs[0], "community"); err != nil || v != "legacy-comm" {
			t.Fatalf("迁移后的密钥: %q %v", v, err)
		}
		var s Settings
		_ = getJSON(tx, bSettings, "main", &s)
		if s.CommunityEnc != "" || s.SNMPVersion != "" {
			t.Fatal("旧设置字段未清除")
		}
		ai, _ := getAuthIdentity(tx, id)
		if ai.AckUnverified {
			t.Fatalf("迁移不应替管理员确认身份: %+v", ai)
		}
		return nil
	})
}

func TestCredentialRoutesAdminOnly(t *testing.T) {
	a := p1App(t)
	h := a.Handler()
	for _, p := range []string{"/api/v1/credentials", "/api/v1/bindings", "/api/v1/lockouts", "/api/v1/audit"} {
		rr := serve(h, "GET", p)
		if rr != 401 && rr != 403 {
			t.Errorf("%s 未登录应拒绝: %d", p, rr)
		}
	}
}

// 需要本机 snmpsim 在 127.0.0.1:1161 加载 testdata/snmprec（见 docs/development.md“没有真机也能测试”）。
func TestPublicSNMPSerialProbe(t *testing.T) {
	if os.Getenv("PB_SNMPSIM") != "1" {
		t.Skip("设置 PB_SNMPSIM=1 并启动 snmpsim 后运行")
	}
	a := p1App(t)
	rec := PrinterRecord{ID: newID("p"), Address: "127.0.0.1", Enabled: true, Endpoint: Endpoint{Kind: EndpointNetwork, IP: "127.0.0.1"}}
	if err := a.st.Update(func(tx *bolt.Tx) error { return putJSON(tx, bPrinters, rec.ID, rec) }); err != nil {
		t.Fatal(err)
	}
	mkCred(t, a, Credential{Name: "sim", Kind: CredSNMPv2c, SNMPVersion: "2c", PublicRead: true}, map[string]string{"community": "hp-color-laser"})
	co := collector.DefaultOptions()
	co.SNMP.Port = 1161
	co.DisableIPP = true
	if got := a.publicSNMPSerial(context.Background(), rec.ID, "127.0.0.1", co); got == "" {
		t.Fatal("应通过公开只读 community 读到序列号")
	} else {
		t.Log("serial:", got)
	}
}

func TestPublicProbeRequiresPublicRead(t *testing.T) {
	a := p1App(t)
	id, _ := addPrinter(t, a)
	priv := mkCred(t, a, Credential{Name: "priv", Kind: CredSNMPv2c, SNMPVersion: "2c"}, map[string]string{"community": "private-comm"})
	ackIdentity(t, a, id)
	_, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoSNMP, PrinterID: id, CredID: priv.ID, PublicProbe: true})
	if blockCode(err) != "probe_ineligible" {
		t.Fatalf("身份探测不应使用非公开 community: %v", err)
	}
	pub := mkCred(t, a, Credential{Name: "pub", Kind: CredSNMPv2c, SNMPVersion: "2c", PublicRead: true}, map[string]string{"community": "public"})
	gr, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoSNMP, PrinterID: id, CredID: pub.ID, PublicProbe: true})
	if err != nil {
		t.Fatal(err)
	}
	a.finishSubmission(gr, UseOK)
	// 选中之后被改为非公开：闸门拒绝
	if _, err := a.policyWrite(func(tx *bolt.Tx) error {
		var c Credential
		_ = getJSON(tx, bCreds, pub.ID, &c)
		c.PublicRead, c.Revision = false, c.Revision+1
		return putJSON(tx, bCreds, c.ID, c)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.beginSubmission(context.Background(), subReq{Proto: ProtoSNMP, PrinterID: id, CredID: pub.ID, PublicProbe: true}); blockCode(err) != "probe_ineligible" {
		t.Fatalf("改为非公开后应拒绝: %v", err)
	}
}
