package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestTokenExpiryAndRotation(t *testing.T) {
	t0 := time.Date(2026, 5, 1, 9, 0, 0, 0, time.UTC)
	a, clk := clockApp(t, t0)
	if _, _, err := a.CreateToken("x", ScopeRead, MaxTokenDays+1, "test"); err == nil {
		t.Fatal("超过最长有效期应拒绝")
	}
	tok, full, err := a.CreateToken("监控", ScopeOperate, 30, "test")
	if err != nil {
		t.Fatal(err)
	}
	if !tok.ExpiresAt.Equal(t0.AddDate(0, 0, 30)) {
		t.Fatalf("有效期：%s", tok.ExpiresAt)
	}
	// 第 10 天更换，过渡期 24 小时
	clk.Set(t0.AddDate(0, 0, 10))
	old, nt, nfull, err := a.RotateToken(tok.ID, DefaultOverlap, "test")
	if err != nil {
		t.Fatal(err)
	}
	if nt.Name != "监控" || nt.Scope != ScopeOperate || nt.Replaces != tok.ID || old.ReplacedBy != nt.ID {
		t.Fatalf("新令牌应继承名称和权限：%+v / %+v", nt, old)
	}
	if !nt.ExpiresAt.Equal(t0.AddDate(0, 0, 40)) {
		t.Fatalf("新令牌的有效期长度应与原来相同：%s", nt.ExpiresAt)
	}
	if _, _, _, err := a.RotateToken(tok.ID, DefaultOverlap, "test"); !errors.Is(err, ErrTokenRotated) {
		t.Fatalf("已更换的令牌不能再更换：%v", err)
	}
	// 过渡期内新旧都能用
	for _, f := range []string{full, nfull} {
		if _, err := a.CheckToken(f); err != nil {
			t.Fatalf("过渡期内应可用：%v", err)
		}
	}
	// 过渡期结束：旧的失效，新的可用
	clk.Set(t0.AddDate(0, 0, 11))
	if _, err := a.CheckToken(full); err == nil {
		t.Fatal("过渡期结束后旧令牌应失效")
	}
	if _, err := a.CheckToken(nfull); err != nil {
		t.Fatal(err)
	}
	// 到期后失效
	clk.Set(t0.AddDate(0, 0, 40))
	if _, err := a.CheckToken(nfull); err == nil {
		t.Fatal("到期后应失效")
	}
	if _, _, _, err := a.RotateToken(nt.ID, 0, "test"); !errors.Is(err, ErrTokenRotated) {
		t.Fatalf("已过期的令牌不能更换：%v", err)
	}
	// 原来更早过期的不因过渡期而延长
	clk.Set(t0)
	short, _, _ := a.CreateToken("短", ScopeRead, 1, "test")
	clk.Set(t0.Add(23 * time.Hour))
	old2, _, _, err := a.RotateToken(short.ID, 72*time.Hour, "test")
	if err != nil || !old2.ExpiresAt.Equal(short.ExpiresAt) {
		t.Fatalf("过渡期不应延长原有效期：%v %s", err, old2.ExpiresAt)
	}
}

func TestEgressRules(t *testing.T) {
	if _, _, err := parseEgressRules("allow", []string{"bad host!"}); err == nil {
		t.Fatal("无效的主机名应拒绝")
	}
	if _, _, err := parseEgressRules("allow", []string{"*"}); err == nil {
		t.Fatal("单独的通配符应拒绝")
	}
	_, clean, err := parseEgressRules("allow", []string{" Hooks.Example.com. ", "*.corp.lan", "10.1.2.3", "10.0.0.1/8", "hooks.example.com", ""})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(clean, ",") != "hooks.example.com,*.corp.lan,10.1.2.3,10.0.0.0/8" {
		t.Fatalf("应规范化并去重：%v", clean)
	}
	rs, clean, err := parseEgressRules("allow", []string{"::ffff:192.168.1.0/120"})
	if err != nil || clean[0] != "192.168.1.0/24" || !dialRule([][]netip.Prefix{rs.prefixes()}).allows(netip.MustParseAddr("::ffff:192.168.1.7")) {
		t.Fatalf("IPv4 映射网段应换成 IPv4 网段：%v %v", clean, err)
	}
	if _, _, err := parseEgressRules("allow", []string{"::ffff:0:0/80"}); err == nil {
		t.Fatal("前缀短于 /96 的映射网段应拒绝")
	}
	c, err := compileEgress(EgressPolicy{HTTPSOnly: true, AllowHTTP: []string{"intranet.lan", "192.168.0.0/16"}, Allow: []string{"*.example.com", "intranet.lan", "192.168.0.0/16"}})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		raw      string
		ok       bool
		needDial bool
	}{
		{"https://hooks.example.com/x", true, false},
		{"https://example.com/x", true, true},      // 通配不含域名本身：只能看实际连接的地址是否在网段内
		{"http://hooks.example.com/x", true, true}, // http 不在 allow_http 的主机名中：同上
		{"http://intranet.lan/x", true, false},
		{"http://192.168.1.5/x", true, false},
		{"http://10.0.0.5/x", false, false},
		{"https://other.lan/x", true, true}, // 主机名不在列表中，但有网段规则：连接时检查
	}
	for _, tc := range cases {
		u, _ := url.Parse(tc.raw)
		need, err := c.check(u)
		if (err == nil) != tc.ok || (len(need) > 0) != tc.needDial {
			t.Errorf("%s：err=%v need=%v", tc.raw, err, need)
		}
	}
	// 只有主机名规则时，不匹配的直接拒绝
	hc, _ := compileEgress(EgressPolicy{HTTPSOnly: true, Allow: []string{"*.example.com"}})
	for raw, ok := range map[string]bool{"https://a.example.com/": true, "https://example.com/": false, "http://a.example.com/": false, "https://10.0.0.1/": false} {
		u, _ := url.Parse(raw)
		if need, err := hc.check(u); (err == nil) != ok || len(need) > 0 {
			t.Errorf("%s：err=%v need=%v", raw, err, need)
		}
	}
	u, _ := url.Parse("https://other.lan/x")
	need, _ := c.check(u)
	if !need.allows(netip.MustParseAddr("192.168.3.4")) || need.allows(netip.MustParseAddr("10.0.0.1")) {
		t.Fatal("连接时应按网段检查实际地址")
	}
}

// 发送策略在发送时检查：保存后改为只允许其他接收方，发送失败且不重试；连接到不在网段内的地址也会被拒绝。
func TestEgressPolicyEnforcedOnSend(t *testing.T) {
	a := newTestApp(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	queueDeliveries(t, a, "ch_e", srv.URL, 1, time.Now().Add(-time.Minute))
	setEgress := func(p EgressPolicy) {
		_ = a.st.Update(func(tx *bolt.Tx) error {
			var s Settings
			_ = getJSON(tx, bSettings, "main", &s)
			s.Egress = p
			return putJSON(tx, bSettings, "main", s)
		})
	}
	setEgress(EgressPolicy{HTTPSOnly: true})
	a.dispatchDue(context.Background())
	if hits.Load() != 0 {
		t.Fatal("只允许 HTTPS 时不应发送到 http:// 地址")
	}
	ds := deliveries(a)
	if ds[0].State != DeliveryFailed || !strings.Contains(ds[0].LastError, "发送策略") {
		t.Fatalf("应直接失败（不重试）：%+v", ds[0])
	}
	// 主机名不在列表中、网段不包含实际地址：连接时拒绝
	pol, _ := compileEgress(EgressPolicy{Allow: []string{"10.99.0.0/16"}})
	u, _ := url.Parse(srv.URL)
	need, err := pol.check(u)
	if err == nil {
		t.Fatal("IP 字面量不在网段内应直接拒绝")
	}
	host := strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
	u, _ = url.Parse(host)
	if need, err = pol.check(u); err != nil || len(need) == 0 {
		t.Fatalf("主机名应在连接时检查：%v", err)
	}
	// 先用共用的客户端连一次（连接进入连接池），受限的发送也不能复用它
	if err := a.sendWebhook(context.Background(), host, "", WebhookPayload{}, nil); err != nil {
		t.Fatal(err)
	}
	err = a.sendWebhook(context.Background(), host, "", WebhookPayload{}, need)
	var se *sendError
	if err == nil || !strings.Contains(err.Error(), "发送策略") || !errors.As(err, &se) || se.Retry {
		t.Fatalf("连接到不在网段内的地址应被拒绝且不重试：%v", err)
	}
	if hits.Load() != 1 {
		t.Fatalf("受限的发送不应发出请求：%d", hits.Load())
	}
	// 允许 127.0.0.0/8 后可以发送
	pol, _ = compileEgress(EgressPolicy{Allow: []string{"127.0.0.0/8", "::1"}})
	need, _ = pol.check(u)
	if err := a.sendWebhook(context.Background(), host, "", WebhookPayload{}, need); err != nil {
		t.Fatalf("网段内应可发送：%v", err)
	}
}

// 通过接口修改策略：返回不符合的渠道；新增不符合策略的渠道被拒绝；令牌更换接口可用。
func TestEgressAndTokenAPI(t *testing.T) {
	a := newTestApp(t)
	c := adminClient(t, a)
	queueDeliveries(t, a, "ch_api", "http://hooks.example.com/x", 0, time.Now())
	var s struct {
		Revision uint64 `json:"revision"`
	}
	if code := c.do("GET", "/settings", nil, &s); code != 200 {
		t.Fatal(code)
	}
	var res struct {
		Blocked []struct{ Name string } `json:"blocked_channels"`
	}
	if code := c.do("PUT", "/settings/egress", json.RawMessage(`{"https_only":true,"allow":["*.example.com"],"revision":`+itoa(s.Revision)+`}`), &res); code != 200 {
		t.Fatal(code)
	}
	if len(res.Blocked) != 1 || res.Blocked[0].Name != "ch_api" {
		t.Fatalf("应返回不符合策略的渠道：%+v", res)
	}
	if code := c.do("POST", "/channels", json.RawMessage(`{"kind":"webhook","name":"n","url":"https://evil.test/x","enabled":true}`), nil); code != 400 {
		t.Fatalf("不在允许列表中的地址应拒绝：%d", code)
	}
	if code := c.do("POST", "/channels", json.RawMessage(`{"kind":"webhook","name":"n","url":"https://a.example.com/x","enabled":true}`), nil); code != 201 && code != 200 {
		t.Fatalf("允许的地址应可添加：%d", code)
	}
	var tok struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	if code := c.do("POST", "/tokens", json.RawMessage(`{"name":"t","scope":"read","expires_days":90}`), &tok); code != 201 {
		t.Fatal(code)
	}
	var rot struct {
		Token string `json:"token"`
		Old   struct {
			ReplacedBy string `json:"replaced_by"`
		} `json:"old"`
	}
	if code := c.do("POST", "/tokens/"+tok.ID+"/rotate", json.RawMessage(`{"overlap_hours":1}`), &rot); code != 201 || rot.Token == "" || rot.Old.ReplacedBy == "" {
		t.Fatalf("更换令牌：%d %+v", code, rot)
	}
	if code := c.do("POST", "/tokens/"+tok.ID+"/rotate", json.RawMessage(`{}`), nil); code != 409 {
		t.Fatalf("重复更换应 409：%d", code)
	}
	var tok2 struct{ ID string }
	_ = c.do("POST", "/tokens", json.RawMessage(`{"name":"t2","scope":"read"}`), &tok2)
	for _, h := range []string{"1000", "2251799813685248", "-1"} {
		if code := c.do("POST", "/tokens/"+tok2.ID+"/rotate", json.RawMessage(`{"overlap_hours":`+h+`}`), nil); code != 400 {
			t.Fatalf("过渡期 %s 应 400：%d", h, code)
		}
	}
	var audit []struct{ Action string }
	_ = c.do("GET", "/audit", nil, &audit)
	got := map[string]bool{}
	for _, e := range audit {
		got[e.Action] = true
	}
	for _, act := range []string{"token.create", "token.rotate", "settings.egress"} {
		if !got[act] {
			t.Errorf("审计日志缺少 %s：%v", act, audit)
		}
	}
}

// 域名解析出多个地址：只要有符合策略的地址尝试过，连接失败就可以重试。
func TestDialErrorRetryWhenAllowedAddressTried(t *testing.T) {
	denied := fmt.Errorf("dial tcp: %w：不允许连接到地址 1.2.3.4", errEgress)
	if err := dialError(denied, false); !errors.Is(err, errEgress) {
		t.Fatal("所有地址都不符合策略：应是策略错误")
	}
	if err := dialError(denied, true); errors.Is(err, errEgress) {
		t.Fatal("有允许的地址尝试过：不应按策略错误处理")
	}
	if dialError(nil, true) != nil {
		t.Fatal("没有错误时应返回 nil")
	}
}
