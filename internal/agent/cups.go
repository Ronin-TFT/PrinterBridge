package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/netpolicy"
)

// 本机 CUPS 的连接方式（只在客户端中使用；服务器的目标地址策略不变，仍然拒绝本机地址）：
//   - unix 套接字 /run/cups/cups.sock（或指定的路径）；
//   - 或固定的本机地址 http://127.0.0.1:631 / http://[::1]:631（可改端口）。
//
// 只访问固定路径、不跟随跳转、不用代理、不发送账号；响应大小和时间都有上限。
var DefaultCUPSSockets = []string{"/run/cups/cups.sock", "/var/run/cups/cups.sock"}

// CUPS 读取本机 CUPS 的打印队列。
type CUPS struct {
	// Socket 是 unix 套接字路径；为空时使用 Origin
	Socket string
	// Origin 是 http://127.0.0.1:端口 或 http://[::1]:端口
	Origin  string
	Timeout time.Duration
	// SysfsRoot 用于测试；为空时为 /sys
	SysfsRoot string
}

const (
	cupsMaxBody   = 4 << 20
	cupsMaxQueues = agentproto.MaxQueues
	// CUPS printer-type 位（cups.h）：打印机组、远程队列、隐式组（不是本机直接连接的打印机）
	cupsTypeClass  = 0x0001
	cupsTypeRemote = 0x0002
	cupsTypeImplic = 0x10000
)

// ParseCUPSTarget 解析 -cups 选项：unix:/路径，或 http://127.0.0.1:端口 / http://[::1]:端口。
func ParseCUPSTarget(s string) (CUPS, error) {
	switch {
	case s == "":
		for _, p := range DefaultCUPSSockets {
			if fi, err := os.Stat(p); err == nil && fi.Mode()&os.ModeSocket != 0 {
				return CUPS{Socket: p}, nil
			}
		}
		return CUPS{Origin: "http://127.0.0.1:631"}, nil
	case strings.HasPrefix(s, "unix:"):
		p := strings.TrimPrefix(s, "unix:")
		if !strings.HasPrefix(p, "/") {
			return CUPS{}, errors.New("unix 套接字需要绝对路径，如 unix:/run/cups/cups.sock")
		}
		return CUPS{Socket: p}, nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "http" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return CUPS{}, errors.New("CUPS 地址只能是 unix:/路径 或 http://127.0.0.1:端口 / http://[::1]:端口")
	}
	a, err := netip.ParseAddr(u.Hostname())
	if err != nil || !(a == netip.MustParseAddr("127.0.0.1") || a == netip.IPv6Loopback()) {
		return CUPS{}, errors.New("CUPS 只能通过本机地址 127.0.0.1 或 [::1] 访问")
	}
	port := 631
	if p := u.Port(); p != "" {
		if port, err = strconv.Atoi(p); err != nil || port < 1 || port > 65535 {
			return CUPS{}, errors.New("CUPS 端口无效")
		}
	}
	return CUPS{Origin: "http://" + net.JoinHostPort(a.String(), strconv.Itoa(port))}, nil
}

func (c *CUPS) client() (*http.Client, string) {
	tr := &http.Transport{Proxy: nil, DisableKeepAlives: true, MaxResponseHeaderBytes: 64 << 10}
	base := c.Origin
	if c.Socket != "" {
		sock := c.Socket
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}
		base = "http://localhost"
	} else {
		u, _ := url.Parse(c.Origin)
		addr := u.Host
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr) // 只连接固定的本机地址
		}
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return &http.Client{Transport: tr, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, base
}

var cupsAttrs = []string{
	"printer-name", "printer-info", "printer-make-and-model", "printer-state", "printer-state-reasons",
	"printer-device-id", "printer-type", "device-uri",
	"marker-names", "marker-levels", "marker-colors", "marker-types",
}

// Collect 用 CUPS-Get-Printers 一次读取全部本机队列（固定路径 /）。
func (c *CUPS) Collect(ctx context.Context) ([]agentproto.Queue, bool, error) {
	hc, base := c.client()
	var e ipp.Encoder
	e.Header(ipp.OpCUPSGetPrinters, 1)
	e.Group(ipp.TagOperation)
	e.Str(ipp.TagCharset, "attributes-charset", "utf-8")
	e.Str(ipp.TagLanguage, "attributes-natural-language", "en")
	e.Int(ipp.TagInteger, "limit", cupsMaxQueues+1)
	for i, a := range cupsAttrs {
		name := ""
		if i == 0 {
			name = "requested-attributes"
		}
		e.Str(ipp.TagKeyword, name, a)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/", bytes.NewReader(e.Bytes()))
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Content-Type", "application/ipp")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("无法连接本机 CUPS：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("本机 CUPS 返回 HTTP %d", resp.StatusCode)
	}
	body, err := netpolicy.ReadLimited(resp.Body, cupsMaxBody)
	if err != nil {
		return nil, false, fmt.Errorf("本机 CUPS：%w", err)
	}
	r, err := ipp.Decode(bytes.NewReader(body))
	if err != nil {
		return nil, false, err
	}
	switch {
	case r.Status == 0x0406: // client-error-not-found：没有任何队列
		return []agentproto.Queue{}, true, nil
	case r.Status > 0x00FF:
		return nil, false, fmt.Errorf("本机 CUPS 返回 IPP 状态 0x%04x", r.Status)
	}
	complete := len(r.Printers) <= cupsMaxQueues
	var out []agentproto.Queue
	for _, a := range r.Printers {
		if len(out) >= cupsMaxQueues {
			break
		}
		if t, ok := a.Int("printer-type"); ok && t&(cupsTypeClass|cupsTypeRemote|cupsTypeImplic) != 0 {
			continue // 打印机组或远程队列：不是本机连接的打印机
		}
		q, ok := cupsQueue(a)
		if ok {
			out = append(out, q)
		}
	}
	c.addSysfsID(out, r.Printers)
	return out, complete, nil
}

// cupsQueue 把一组 CUPS 属性转换成上报的队列。
func cupsQueue(a ipp.Attributes) (agentproto.Queue, bool) {
	name := a.String("printer-name")
	key, ok := queueKey(name)
	if !ok {
		return agentproto.Queue{}, false
	}
	q := agentproto.Queue{
		Key: key, DisplayName: clip(a.String("printer-info"), 256), Driver: clip(a.String("printer-make-and-model"), 256),
		IEEE1284ID: clip(a.String("printer-device-id"), 1024), Status: agentproto.StatusUnknown,
	}
	if q.DisplayName == "" {
		q.DisplayName = clip(name, 256)
	}
	if st, ok := a.Int("printer-state"); ok {
		switch st {
		case 3:
			q.Status = agentproto.StatusIdle
		case 4:
			q.Status = agentproto.StatusPrinting
		case 5:
			q.Status = agentproto.StatusStopped
		}
	}
	reasons := slices.Clone(a.Strings("printer-state-reasons"))
	// 与故障有关的原因排在前面，超过上限时先丢别的；丢了故障原因或读不到这个属性时加上不完整标记
	isFault := func(r string) bool { return model.FaultFromReason(r) != "" }
	slices.SortStableFunc(reasons, func(x, y string) int {
		switch {
		case isFault(x) == isFault(y):
			return 0
		case isFault(x):
			return -1
		}
		return 1
	})
	incomplete := len(reasons) == 0
	for _, r := range reasons {
		if r == "none" || r == "" {
			continue
		}
		if len(q.Reasons) >= agentproto.MaxReasons-1 { // 留一个位置给不完整标记
			incomplete = incomplete || isFault(r)
			continue
		}
		q.Reasons = append(q.Reasons, clip(r, 128))
		base := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(r, "-report"), "-warning"), "-error")
		if base == "offline" || base == "shutdown" {
			q.Status = agentproto.StatusOffline
		}
	}
	if incomplete {
		q.Reasons = append(q.Reasons, agentproto.ReasonsIncomplete)
	}
	p := ipp.Parse(a)
	for _, s := range p.Supplies {
		if len(q.Supplies) >= agentproto.MaxSupplies {
			break
		}
		q.Supplies = append(q.Supplies, agentproto.Supply{Name: clip(s.Name, 128), Color: clip(s.Color, 32), Type: clip(s.Type, 32),
			Level: agentproto.ClampLevel(s.Level), Capacity: agentproto.ClampLevel(s.Capacity), Unit: s.Unit})
	}
	q.SuppliesComplete = ipp.MarkerInventoryComplete(a) && len(q.Supplies) == len(p.Supplies)
	return q, true
}

// clip 截断到 n 字节以内（不截断 UTF-8 字符），并去掉控制字符。
func clip(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, ""))
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

// addSysfsID 补充 IEEE 1284 设备 ID：只有恰好一个 USB 队列缺少设备 ID、且本机恰好一个 USB 打印机设备时
// 才能确定对应关系，其他情况不猜。
func (c *CUPS) addSysfsID(out []agentproto.Queue, attrs []ipp.Attributes) {
	ids := sysfsIDs(c.SysfsRoot)
	if len(ids) != 1 {
		return
	}
	uri := map[string]string{}
	for _, a := range attrs {
		if k, ok := queueKey(a.String("printer-name")); ok {
			uri[k] = a.String("device-uri")
		}
	}
	cand := -1
	for i, q := range out {
		u := uri[q.Key]
		if !(strings.HasPrefix(u, "usb:") || strings.HasPrefix(u, "hp:/usb/")) {
			continue
		}
		if cand >= 0 {
			return // 多个 USB 队列：无法确定
		}
		cand = i
	}
	if cand >= 0 && out[cand].IEEE1284ID == "" {
		out[cand].IEEE1284ID = clip(ids[0], 1024)
	}
}
