package netpolicy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDenied(t *testing.T) {
	p := &Policy{}
	for _, s := range []string{"127.0.0.1", "::1", "169.254.169.254", "fe80::1", "224.0.0.1", "0.0.0.0", "::",
		"255.255.255.255", "100.100.100.200", "fd00:ec2::254", "::ffff:127.0.0.1"} {
		if !p.Denied(netip.MustParseAddr(s)) {
			t.Errorf("%s 应被拒绝", s)
		}
	}
	for _, s := range []string{"192.168.1.20", "10.0.0.5", "202.112.1.1", "fd12::5"} {
		if p.Denied(netip.MustParseAddr(s)) {
			t.Errorf("%s 不应被拒绝", s)
		}
	}
	if ForTesting().Denied(netip.MustParseAddr("127.0.0.1")) {
		t.Error("测试策略应允许回环")
	}
}

func TestResolve(t *testing.T) {
	p := &Policy{}
	ctx := context.Background()
	// IP 字面量同样必须在允许网段内
	if a, err := p.Resolve(ctx, Origin{"http", "192.168.1.20", 631}); err != nil || a.String() != "192.168.1.20" {
		t.Fatalf("私有 IP 字面量应允许：%v %v", a, err)
	}
	if _, err := p.Resolve(ctx, Origin{"http", "202.112.1.1", 631}); !errors.Is(err, ErrDenied) {
		t.Fatalf("不在允许网段内的公网 IP 应拒绝：%v", err)
	}
	p2 := &Policy{Allowed: []netip.Prefix{netip.MustParsePrefix("202.112.0.0/16")}}
	if _, err := p2.Resolve(ctx, Origin{"http", "202.112.1.1", 631}); err != nil {
		t.Fatalf("配置的网段应允许：%v", err)
	}
	if _, err := p.Resolve(ctx, Origin{"http", "127.0.0.1", 631}); !errors.Is(err, ErrDenied) {
		t.Fatalf("回环应拒绝：%v", err)
	}
	// 主机名解析到回环：拒绝
	if _, err := p.Resolve(ctx, Origin{"http", "localhost", 631}); !errors.Is(err, ErrDenied) {
		t.Fatalf("解析到回环的主机名应拒绝：%v", err)
	}
}

func TestAllowedNetworks(t *testing.T) {
	p := &Policy{}
	if p.inAllowed(netip.MustParseAddr("202.112.1.1")) {
		t.Fatal("公网地址默认不在允许网段内")
	}
	p.Allowed = []netip.Prefix{netip.MustParsePrefix("202.112.0.0/16")}
	if !p.inAllowed(netip.MustParseAddr("202.112.1.1")) {
		t.Fatal("配置的网段应允许")
	}
	if !p.inAllowed(netip.MustParseAddr("192.168.3.4")) {
		t.Fatal("私有网段默认允许")
	}
}

func hostPort(t *testing.T, raw string) (string, int) {
	u, _ := url.Parse(raw)
	port, _ := strconv.Atoi(u.Port())
	return u.Hostname(), port
}

func TestSessionPinsAndRedirects(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("不应访问其他服务器")
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/away":
			http.Redirect(w, r, other.URL+"/x", http.StatusFound)
		case "/userinfo":
			if _, _, ok := r.BasicAuth(); ok {
				t.Error("不应发送跳转地址里的用户名密码")
			}
			u := *r.URL
			u.Scheme, u.Host, u.User, u.Path = "http", r.Host, url.UserPassword("u", "p"), "/ok"
			http.Redirect(w, r, u.String(), http.StatusFound)
		case "/loop":
			http.Redirect(w, r, "/loop", http.StatusFound)
		case "/big":
			_, _ = w.Write(bytes.Repeat([]byte("a"), 2048))
		default:
			_, _ = io.WriteString(w, "ok")
		}
	}))
	defer srv.Close()
	host, port := hostPort(t, srv.URL)
	o := Origin{Scheme: "http", Host: host, Port: port}
	ctx := context.Background()

	if _, err := (&Policy{}).NewSession(ctx, o, time.Second, nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("默认策略应拒绝回环：%v", err)
	}
	s, err := ForTesting().NewSession(ctx, o, time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) error {
		resp, err := s.Client.Get(o.String() + path)
		if err == nil {
			resp.Body.Close()
		}
		return err
	}
	if err := get("/same"); err != nil {
		t.Fatalf("同源跳转应允许：%v", err)
	}
	if err := get("/away"); err == nil || !strings.Contains(err.Error(), "拒绝跳转") {
		t.Fatalf("跳到其他端口应拒绝：%v", err)
	}
	if err := get("/userinfo"); !errors.Is(err, ErrDenied) {
		t.Fatalf("带用户名密码的跳转应拒绝：%v", err)
	}
	if err := get("/loop"); err == nil {
		t.Fatal("跳转次数应受限")
	}
	// 请求里写了别的主机：仍然只连接批准的 IP，或直接拒绝
	resp, err := s.Client.Get("http://example.invalid:" + strconv.Itoa(port) + "/")
	if err == nil {
		resp.Body.Close()
		t.Fatal("应拒绝连接未批准的主机")
	}
	// 响应体上限
	resp, err = s.Client.Get(o.String() + "/big")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := ReadLimited(resp.Body, 1024); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("超过上限应报错：%v", err)
	}
}

func TestReadLimitedExact(t *testing.T) {
	b, err := ReadLimited(strings.NewReader("abcd"), 4)
	if err != nil || string(b) != "abcd" {
		t.Fatalf("恰好等于上限应成功：%q %v", b, err)
	}
	if _, err := ReadLimited(strings.NewReader("abcde"), 4); !errors.Is(err, ErrTooLarge) {
		t.Fatal("多一个字节应失败")
	}
}

func TestOriginOf(t *testing.T) {
	u, _ := url.Parse("HTTPS://Printer.Local/x")
	o, err := OriginOf(u)
	if err != nil || o != (Origin{"https", "printer.local", 443}) {
		t.Fatalf("%+v %v", o, err)
	}
	u, _ = url.Parse("ftp://h/x")
	if _, err := OriginOf(u); err == nil {
		t.Fatal("不支持的协议应报错")
	}
}

func TestBudget(t *testing.T) {
	b := NewBudget(100)
	if _, err := b.Read(strings.NewReader("123456789"), 8); !errors.Is(err, ErrTooLarge) || errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("超过单个上限：%v", err)
	}
	b = NewBudget(10)
	if _, err := b.Read(strings.NewReader("abcdef"), 8); err != nil {
		t.Fatal(err)
	}
	if d, err := b.Read(strings.NewReader("1234"), 8); err != nil || string(d) != "1234" {
		t.Fatalf("恰好用完预算应成功：%q %v", d, err)
	}
	if _, err := b.Read(strings.NewReader("x"), 8); !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("预算用完后应失败：%v", err)
	}
	b = NewBudget(10)
	_, _ = b.Read(strings.NewReader("abcdef"), 8)
	if _, err := b.Read(strings.NewReader("12345"), 8); !errors.Is(err, ErrBudgetExhausted) {
		t.Fatalf("超过剩余预算应失败：%v", err)
	}
	var nb *Budget
	if _, err := nb.Read(strings.NewReader("abc"), 2); !errors.Is(err, ErrTooLarge) {
		t.Fatal("nil 预算只限单个响应")
	}
}

// PinnedSession 不解析主机名，只连接给出的地址；地址同样要通过策略检查，且须与 IP 字面量一致。
func TestPinnedSession(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	lo := netip.MustParseAddr("127.0.0.1")
	p := ForTesting()

	// 主机名无法解析（.invalid），但连接固定到给出的地址，因此能访问
	o := Origin{Scheme: "http", Host: "queue.invalid", Port: port}
	s, err := p.PinnedSession(o, lo, 2*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := s.Client.Get("http://queue.invalid:" + u.Port() + "/")
	if err != nil {
		t.Fatalf("应连接固定地址而不解析主机名：%v", err)
	}
	resp.Body.Close()

	if _, err := (&Policy{}).PinnedSession(o, lo, time.Second, nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("地址仍要经过策略检查：%v", err)
	}
	if _, err := p.PinnedSession(Origin{Scheme: "http", Host: "127.0.0.1", Port: port}, netip.MustParseAddr("127.0.0.2"), time.Second, nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("与 IP 字面量不一致时应拒绝：%v", err)
	}
	if _, err := p.PinnedSession(o, netip.Addr{}, time.Second, nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("没有地址时应拒绝：%v", err)
	}
}
