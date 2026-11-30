package ipp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// fakePrinter 返回一台四色喷墨打印机的 Get-Printer-Attributes 响应。
func fakePrinter(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ipp/print" {
			http.NotFound(w, r)
			return
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/ipp" {
			t.Errorf("Content-Type = %q", ct)
		}
		var req bytes.Buffer
		_, _ = req.ReadFrom(r.Body)
		b := req.Bytes()
		if len(b) < 8 || b[2] != 0x00 || b[3] != 0x0B {
			t.Errorf("不是 Get-Printer-Attributes 请求")
		}
		reqID := uint32(b[4])<<24 | uint32(b[5])<<16 | uint32(b[6])<<8 | uint32(b[7])

		var e Encoder
		e.Header(StatusOK, reqID)
		e.Group(TagOperation)
		e.Str(TagCharset, "attributes-charset", "utf-8")
		e.Group(TagPrinter)
		e.Str(TagText, "printer-make-and-model", "EPSON L6270 Series")
		e.Str(TagText, "printer-device-id", "MFG:EPSON;MDL:L6270 Series;SN:X7ABC12345;")
		e.Int(TagEnum, "printer-state", 5)
		e.Str(TagKeyword, "printer-state-reasons", "media-empty-error")
		e.Str(TagKeyword, "", "marker-supply-low-warning")
		e.Str(TagName, "marker-names", "Black ink")
		e.Str(TagName, "", "Cyan ink")
		e.Str(TagName, "", "Magenta ink")
		e.Str(TagName, "", "Yellow ink")
		e.Int(TagInteger, "marker-levels", 70)
		e.Int(TagInteger, "", 12)
		e.Int(TagInteger, "", -3)
		e.Int(TagInteger, "", 100)
		e.Str(TagName, "marker-colors", "#000000")
		e.Str(TagName, "", "#00FFFF")
		e.Str(TagName, "", "#FF00FF")
		e.Str(TagName, "", "#FFFF00")
		e.Int(TagInteger, "printer-impressions-completed", 2468)
		w.Header().Set("Content-Type", "application/ipp")
		_, _ = w.Write(e.Bytes())
	}))
}

func TestGetPrinterAttributes(t *testing.T) {
	srv := fakePrinter(t)
	defer srv.Close()
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())

	c := NewClient(2 * time.Second)
	c.Port, _ = strconv.Atoi(port)
	attrs, err := c.GetPrinterAttributes(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	p := Parse(attrs)
	if p.Vendor != "EPSON" || p.Model != "EPSON L6270 Series" || p.Serial != "X7ABC12345" {
		t.Errorf("厂商/型号/序列号 = %q / %q / %q", p.Vendor, p.Model, p.Serial)
	}
	if p.Status != model.StatusStopped || p.PageCount != 2468 {
		t.Errorf("状态/页数 = %s / %d", p.Status, p.PageCount)
	}
	if len(p.Alerts) != 2 || p.Alerts[0] != "缺纸" || p.Alerts[1] != "墨粉/墨水不足" {
		t.Errorf("告警 = %v", p.Alerts)
	}
	wantPct := []int{70, 12, -1, 100}
	wantColor := []string{"black", "cyan", "magenta", "yellow"}
	if len(p.Supplies) != 4 {
		t.Fatalf("耗材数量 = %d", len(p.Supplies))
	}
	for i, s := range p.Supplies {
		if s.Percent != wantPct[i] || s.Color != wantColor[i] {
			t.Errorf("耗材 %d = %+v", i, s)
		}
	}
}

func TestDecodeTruncated(t *testing.T) {
	var e Encoder
	e.Header(StatusOK, 1)
	e.Group(TagPrinter)
	e.Str(TagText, "printer-make-and-model", "X")
	b := e.Bytes()
	if _, err := Decode(bytes.NewReader(b[:len(b)-3])); err == nil {
		t.Error("截断的消息应报错")
	}
}

func TestTranslateReason(t *testing.T) {
	cases := map[string]string{
		"none":                "",
		"media-jam-error":     "卡纸",
		"toner-low-report":    "墨粉不足",
		"vendor-specific-foo": "vendor-specific-foo",
	}
	for in, want := range cases {
		if got := TranslateReason(in); got != want {
			t.Errorf("TranslateReason(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func encodeAttrs(build func(e *Encoder)) Attributes {
	var e Encoder
	e.Header(StatusOK, 1)
	e.Group(TagPrinter)
	build(&e)
	r, err := Decode(bytes.NewReader(e.Bytes()))
	if err != nil {
		panic(err)
	}
	return r.Printer
}

// marker-high-levels 是“将满”阈值，不能当成容量；带外值不能变成 0%。
func TestMarkerSemantics(t *testing.T) {
	a := encodeAttrs(func(e *Encoder) {
		e.Str(TagName, "marker-names", "Waste Toner Box")
		e.Str(TagName, "", "Black Toner")
		e.Int(TagInteger, "marker-levels", 80)
		e.Buf(TagUnknown, "", nil) // unknown 带外值
		e.Int(TagInteger, "marker-high-levels", 90)
		e.Int(TagInteger, "", 100)
		e.Str(TagKeyword, "marker-types", "waste-toner")
		e.Str(TagKeyword, "", "toner-cartridge")
	})
	p := Parse(a)
	if p.Supplies[0].Percent != 80 {
		t.Errorf("废粉盒应为 80%%，得到 %d", p.Supplies[0].Percent)
	}
	if p.Supplies[1].Percent != -1 {
		t.Errorf("unknown 值应为未知，得到 %d", p.Supplies[1].Percent)
	}
	if p.Supplies[0].Type != "wasteToner" || p.Supplies[1].Type != "tonerCartridge" {
		t.Errorf("类型未规范化：%q %q", p.Supplies[0].Type, p.Supplies[1].Type)
	}
}

func TestMalformedInteger(t *testing.T) {
	a := encodeAttrs(func(e *Encoder) {
		e.Buf(TagInteger, "printer-state", []byte{0, 3}) // 长度错误
	})
	if _, ok := a.Int("printer-state"); ok {
		t.Error("长度错误的整数应视为无效")
	}
	if p := Parse(a); p.Status != model.StatusUnknown {
		t.Errorf("状态应为未知，得到 %s", p.Status)
	}
}

func TestRedactAllowlist(t *testing.T) {
	a := encodeAttrs(func(e *Encoder) {
		e.Str(TagText, "printer-make-and-model", "EPSON L6270 Series")
		e.Str(TagName, "printer-name", "Teacher-Office-3F")
		e.Str(TagText, "printer-location", "3F Teachers Office")
		e.Str(TagURI, "printer-uri-supported", "ipp://school-printer.local/ipp/print")
		e.Str(TagURI, "printer-uuid", "urn:uuid:1234abcd-0000")
		e.Str(TagText, "printer-device-id", "MFG:EPSON;MDL:L6270 Series;SN:X7ABC12345;DES:Teacher-Office-3F;")
		e.Str(TagText, "printer-state-message", "Teacher-Office-3F ready")
		e.Str(TagName, "marker-names", "Black ink")
	})
	r := Redact(a)
	for _, k := range []string{"printer-name", "printer-location", "printer-uri-supported", "printer-uuid", "printer-state-message"} {
		if _, ok := r[k]; ok {
			t.Errorf("%s 不应导出", k)
		}
	}
	if got := r.String("printer-device-id"); got != "MFG:EPSON;MDL:L6270 Series;" {
		t.Errorf("device-id = %q", got)
	}
	if r.String("printer-make-and-model") != "EPSON L6270 Series" || r.String("marker-names") != "Black ink" {
		t.Error("白名单属性不应被改动")
	}
}

// 非法 UTF-8 的打印机名不能让 dump 脱敏崩溃，也不能原样泄露。
func TestRedactInvalidUTF8(t *testing.T) {
	a := Attributes{
		"printer-name":           {{Tag: 0x42, Str: "Office\xff\xfe01", Valid: true}},
		"printer-make-and-model": {{Tag: 0x41, Str: "Acme Office\xff\xfe01", Valid: true}},
	}
	out := Redact(a)
	vals := out["printer-make-and-model"]
	if len(vals) != 1 {
		t.Fatalf("make-and-model 丢失：%v", out)
	}
	for _, v := range vals {
		if strings.Contains(v.Str, "Office") {
			t.Errorf("未脱敏：%q", v.Str)
		}
	}
}

func TestWithPathDedup(t *testing.T) {
	got := WithPath("/ipp")
	seen := map[string]bool{}
	for _, p := range got {
		if seen[p] {
			t.Fatalf("路径重复：%v", got)
		}
		seen[p] = true
	}
	if got[0] != "/ipp" || len(got) != len(DefaultPaths) {
		t.Errorf("got %v", got)
	}
}

// 连接被拒绝与路径无关，只应尝试一次。
func TestConnErrorStopsPaths(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	c := NewClient(time.Second)
	c.Port = port
	start := time.Now()
	_, err = c.GetPrinterAttributes(context.Background(), "127.0.0.1")
	if err == nil || !isConnError(err) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 900*time.Millisecond {
		t.Errorf("耗时过长：%s", time.Since(start))
	}
}

// 404 是路径问题，应继续尝试下一个路径。
func TestHTTPErrorTriesNextPath(t *testing.T) {
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.URL.Path)
		http.NotFound(w, r)
	}))
	defer srv.Close()
	c := NewClient(time.Second)
	c.Port = srv.Listener.Addr().(*net.TCPAddr).Port
	c.Paths = []string{"/a", "/b", "/a"}
	_, _ = c.GetPrinterAttributes(context.Background(), "127.0.0.1")
	if strings.Join(hits, ",") != "/a,/b" {
		t.Errorf("hits = %v", hits)
	}
}

// 某个路径连接建立后卡住或被重置时，应继续尝试下一个路径。
func TestStallOrResetTriesNextPath(t *testing.T) {
	real := fakePrinter(t)
	defer real.Close()
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stall":
			select {
			case <-release:
			case <-r.Context().Done():
			}
		case "/reset":
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.(*net.TCPConn).SetLinger(0)
				conn.Close()
			}
		default:
			real.Config.Handler.ServeHTTP(w, r)
		}
	}))
	defer func() { close(release); srv.Close() }() // 先放行卡住的请求，再关闭服务器
	c := NewClient(300 * time.Millisecond)
	c.Port = srv.Listener.Addr().(*net.TCPAddr).Port
	c.Paths = []string{"/stall", "/reset", "/ipp/print"}
	attrs, err := c.GetPrinterAttributes(context.Background(), "127.0.0.1")
	if err != nil || attrs.String("printer-make-and-model") != "EPSON L6270 Series" {
		t.Fatalf("attrs=%v err=%v", attrs != nil, err)
	}
}

// 打印机在局域网内，IPP 不走环境变量里的代理。
func TestNoProxy(t *testing.T) {
	if sharedTransport.Proxy != nil {
		t.Error("IPP 传输不应使用代理")
	}
}

// request-id 必须在 1 到 2^31-1 之间（RFC 8011 §4.1.2）。
func TestRequestIDRange(t *testing.T) {
	for i := 0; i < 100000; i++ {
		if id := newRequestID(); id == 0 || id > 1<<31-1 {
			t.Fatalf("request-id 越界：%d", id)
		}
	}
}

func TestIsAuthError(t *testing.T) {
	yes := []error{&HTTPError{Status: 401}, &HTTPError{Status: 403}, &StatusError{Status: StatusForbidden},
		&StatusError{Status: StatusNotAuthenticated}, &StatusError{Status: StatusNotAuthorized},
		fmt.Errorf("wrapped: %w", &HTTPError{Status: 401})}
	no := []error{nil, &HTTPError{Status: 404}, &HTTPError{Status: 500}, &StatusError{Status: 0x0406}, errors.New("timeout")}
	for _, e := range yes {
		if !IsAuthError(e) {
			t.Errorf("%v 应为认证错误", e)
		}
	}
	for _, e := range no {
		if IsAuthError(e) {
			t.Errorf("%v 不应为认证错误", e)
		}
	}
}

// 只有设备 ID 的打印机，名称与型号相同时型号仍保留，序列号去掉。
func TestRedactDeviceIDModel(t *testing.T) {
	out := Redact(Attributes{
		"printer-name":      {{Tag: 0x42, Str: "EPSON L6270 Series", Valid: true}},
		"printer-device-id": {{Tag: 0x41, Str: "MFG:EPSON;MDL:EPSON L6270 Series;SN:X7ABC12345;CMD:X7ABC12345;", Valid: true}},
	})
	if got := out.String("printer-device-id"); got != "MFG:EPSON;MDL:EPSON L6270 Series;CMD:REDACTED;" {
		t.Errorf("device-id = %q", got)
	}
}
