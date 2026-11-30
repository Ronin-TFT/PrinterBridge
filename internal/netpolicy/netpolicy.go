// Package netpolicy 限制程序主动发起的 HTTP 请求（IPP、打印机管理网页）只能访问被批准的打印机地址，
// 防止通过打印机返回的数据、品牌规则或配置把请求引向本机服务、云平台元数据接口或其他内网主机。
//
// 规则（见 docs/phase2-design.md §0.3）：
//   - 只连接批准的 scheme/主机/端口；主机名每次采集只解析一次，并直接连接解析出的 IP，
//     采集过程中 DNS 结果变化（DNS rebinding）不会改变连接目标；
//   - 永远拒绝本机回环、链路本地、组播、未指定地址和已知的云平台元数据地址；
//   - 主机名解析出的地址必须落在允许的网段内（默认 RFC1918 私有网段，加上配置的网段）；
//     管理员直接填写或扫描发现的 IP 视为已批准，只检查上面的拒绝列表；
//   - 不走代理；跳转最多 3 次，且只能跳到同一 scheme/主机/端口；
//   - 响应体有大小上限，超过即视为失败。
package netpolicy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MaxRedirects 是允许的最多跳转次数。
const MaxRedirects = 3

// DefaultMaxBody 是单个响应体的默认上限（解压后字节数）。
const DefaultMaxBody = 2 << 20

// DefaultPollBudget 是一次采集（一台设备的所有请求、路径和地址合计）允许读取的响应字节数。
const DefaultPollBudget = 4 << 20

// DefaultAllowed 是默认允许的网段（主机名解析结果必须落在其中）。
var DefaultAllowed = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("fc00::/7"),
}

// 已知的云平台元数据地址（不在链路本地范围内的那些）。
var metadataAddrs = []netip.Addr{
	netip.MustParseAddr("100.100.100.200"), // 阿里云
	netip.MustParseAddr("fd00:ec2::254"),   // AWS IPv6
}

// Policy 是一组目标地址限制。零值可用（使用 DefaultAllowed）。
type Policy struct {
	// Allowed 是额外允许的网段（与 DefaultAllowed 合并）。
	Allowed []netip.Prefix
	// allowLoopback 仅供测试（httptest 服务器在 127.0.0.1 上），不能通过配置打开。
	allowLoopback bool
}

// ForTesting 返回允许回环地址的策略，只用于单元测试。
func ForTesting() *Policy { return &Policy{allowLoopback: true} }

// ErrDenied 表示目标地址被策略拒绝。
var ErrDenied = errors.New("目标地址不在允许范围内")

// Denied 判断地址是否属于永远拒绝的类别。
func (p *Policy) Denied(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsUnspecified() || a.IsMulticast() || a.IsLinkLocalUnicast() ||
		a.IsLinkLocalMulticast() || a.IsInterfaceLocalMulticast() {
		return true
	}
	if a.IsLoopback() {
		return p == nil || !p.allowLoopback
	}
	if a == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return true
	}
	for _, m := range metadataAddrs {
		if a == m {
			return true
		}
	}
	return false
}

// inAllowed 判断地址是否在允许网段内。
func (p *Policy) inAllowed(a netip.Addr) bool {
	a = a.Unmap()
	if p != nil && p.allowLoopback && a.IsLoopback() {
		return true
	}
	for _, list := range [][]netip.Prefix{DefaultAllowed, p.allowedExtra()} {
		for _, pr := range list {
			if pr.Contains(a) {
				return true
			}
		}
	}
	return false
}

func (p *Policy) allowedExtra() []netip.Prefix {
	if p == nil {
		return nil
	}
	return p.Allowed
}

// Origin 是一个批准的请求目标：scheme + 主机 + 端口。
type Origin struct {
	Scheme string // http / https
	Host   string // IP 或主机名（小写，不带方括号）
	Port   int
}

func (o Origin) String() string {
	return o.Scheme + "://" + net.JoinHostPort(o.Host, strconv.Itoa(o.Port))
}

// Resolve 解析目标并检查策略，返回本次采集要连接的 IP。
// IP 字面量和主机名的解析结果一样，都必须不在拒绝列表内且在允许网段内（主机名取第一个符合的地址）。
func (p *Policy) Resolve(ctx context.Context, o Origin) (netip.Addr, error) {
	if a, err := netip.ParseAddr(o.Host); err == nil {
		if p.Denied(a) {
			return netip.Addr{}, fmt.Errorf("%w：%s", ErrDenied, a)
		}
		if !p.inAllowed(a) {
			return netip.Addr{}, fmt.Errorf("%w：%s 不在允许的网段内（可在配置 network.allowed_networks 中添加）", ErrDenied, a)
		}
		return a.Unmap(), nil
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", o.Host)
	if err != nil {
		return netip.Addr{}, err
	}
	for _, a := range addrs {
		if !p.Denied(a) && p.inAllowed(a) {
			return a.Unmap(), nil
		}
	}
	return netip.Addr{}, fmt.Errorf("%w：%s 解析到的地址都不在允许的网段内", ErrDenied, o.Host)
}

// Session 是一次采集内对某个已批准目标的 HTTP 访问：固定连接解析出的 IP。
type Session struct {
	Origin Origin
	IP     netip.Addr
	Client *http.Client
	// Transport 暴露出来，便于调用方在结束时关闭空闲连接
	Transport *http.Transport
}

// NewSession 解析目标、检查策略，并创建只能连接该 IP 和端口的 HTTP 客户端。
// tr 为 nil 时新建；传入时其 TLSClientConfig 等设置保留，代理、拨号、压缩会被覆盖。
func (p *Policy) NewSession(ctx context.Context, o Origin, timeout time.Duration, tr *http.Transport) (*Session, error) {
	if o.Scheme != "http" && o.Scheme != "https" {
		return nil, fmt.Errorf("不支持的协议 %q", o.Scheme)
	}
	if o.Port <= 0 || o.Port > 65535 {
		return nil, fmt.Errorf("端口 %d 无效", o.Port)
	}
	ip, err := p.Resolve(ctx, o)
	if err != nil {
		return nil, err
	}
	return p.PinnedSession(o, ip, timeout, tr)
}

// PinnedSession 与 NewSession 相同，但不再解析主机名，而是连接调用方给出的 IP（通常是同一次采集
// 中先前的 Session.IP）。这样同一次采集内的多个请求一定连到同一个地址，不会因为 DNS 结果变化
// 而改连到别处。IP 同样要通过策略检查；目标是 IP 字面量时必须与其一致。
func (p *Policy) PinnedSession(o Origin, ip netip.Addr, timeout time.Duration, tr *http.Transport) (*Session, error) {
	if o.Scheme != "http" && o.Scheme != "https" {
		return nil, fmt.Errorf("不支持的协议 %q", o.Scheme)
	}
	if o.Port <= 0 || o.Port > 65535 {
		return nil, fmt.Errorf("端口 %d 无效", o.Port)
	}
	ip = ip.Unmap()
	if !ip.IsValid() {
		return nil, fmt.Errorf("%w：没有地址", ErrDenied)
	}
	if lit, err := netip.ParseAddr(o.Host); err == nil && lit.Unmap() != ip {
		return nil, fmt.Errorf("%w：%s 与目标 %s 不一致", ErrDenied, ip, lit)
	}
	if p.Denied(ip) {
		return nil, fmt.Errorf("%w：%s", ErrDenied, ip)
	}
	if !p.inAllowed(ip) {
		return nil, fmt.Errorf("%w：%s 不在允许的网段内（可在配置 network.allowed_networks 中添加）", ErrDenied, ip)
	}
	if tr == nil {
		tr = &http.Transport{}
	}
	pinned := net.JoinHostPort(ip.String(), strconv.Itoa(o.Port))
	d := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	tr.Proxy = nil
	tr.DisableCompression = true // 自己不请求压缩，响应大小即解码后的大小
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		// 不论请求里写的是什么主机名，都只连接本次解析并检查过的 IP
		if addr != net.JoinHostPort(o.Host, strconv.Itoa(o.Port)) && addr != pinned {
			return nil, fmt.Errorf("%w：拒绝连接 %s", ErrDenied, addr)
		}
		return d.DialContext(ctx, network, pinned)
	}
	tr.MaxIdleConnsPerHost = 1
	tr.IdleConnTimeout = 10 * time.Second
	tr.ResponseHeaderTimeout = timeout
	c := &http.Client{Timeout: timeout, Transport: tr, CheckRedirect: o.checkRedirect}
	return &Session{Origin: o, IP: ip, Client: c, Transport: tr}, nil
}

// DirectSession 不检查、不固定目标地址（命令行使用，与命令行的匿名 IPP 一致），
// 但同样禁用代理和压缩，并且只允许跳转到同一 origin。
func DirectSession(o Origin, timeout time.Duration) *Session {
	tr := &http.Transport{
		Proxy: nil, DisableCompression: true, MaxIdleConnsPerHost: 1,
		IdleConnTimeout: 10 * time.Second, ResponseHeaderTimeout: timeout,
	}
	return &Session{Origin: o, Client: &http.Client{Timeout: timeout, Transport: tr, CheckRedirect: o.checkRedirect}, Transport: tr}
}

// checkRedirect 只允许跳转到同一 scheme/主机/端口，最多 MaxRedirects 次。
func (o Origin) checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) > MaxRedirects {
		return fmt.Errorf("跳转次数超过 %d 次", MaxRedirects)
	}
	// 跳转地址里带用户名密码时，HTTP 客户端会自动发送 Basic 认证：一律拒绝
	if req.URL.User != nil {
		return fmt.Errorf("%w：跳转地址不能包含用户名或密码", ErrDenied)
	}
	got, err := OriginOf(req.URL)
	if err != nil {
		return err
	}
	if got != o {
		return fmt.Errorf("%w：拒绝跳转到 %s", ErrDenied, got)
	}
	return nil
}

// OriginOf 从 URL 中取出规范化的 Origin（缺省端口按 scheme 补齐）。
func OriginOf(u *url.URL) (Origin, error) {
	o := Origin{Scheme: strings.ToLower(u.Scheme), Host: strings.ToLower(u.Hostname())}
	switch o.Scheme {
	case "http":
		o.Port = 80
	case "https":
		o.Port = 443
	default:
		return o, fmt.Errorf("不支持的协议 %q", u.Scheme)
	}
	if ps := u.Port(); ps != "" {
		n, err := strconv.Atoi(ps)
		if err != nil || n <= 0 || n > 65535 {
			return o, fmt.Errorf("端口 %q 无效", ps)
		}
		o.Port = n
	}
	if o.Host == "" {
		return o, errors.New("缺少主机")
	}
	return o, nil
}

// ErrTooLarge 表示响应体超过上限。
var ErrTooLarge = errors.New("响应内容超过大小上限")

// ReadLimited 读取最多 max 字节；多出哪怕一个字节也返回 ErrTooLarge（不返回截断的数据）。
func ReadLimited(r io.Reader, max int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > max {
		return nil, ErrTooLarge
	}
	return b, nil
}

// ErrBudgetExhausted 表示本次采集读取的响应总量已超过上限；遇到它应停止本次采集的所有请求。
var ErrBudgetExhausted = fmt.Errorf("%w（本次采集合计）", ErrTooLarge)

// Budget 是一次采集共享的响应字节预算。nil 表示不限总量（只限单个响应）。
type Budget struct {
	mu   sync.Mutex
	left int64
}

// NewBudget 创建总量为 n 字节的预算。
func NewBudget(n int64) *Budget { return &Budget{left: n} }

// Read 读取一个响应体：单个响应不超过 perBody，且合计不超过剩余预算。
// 超过单个上限返回 ErrTooLarge；超过合计预算返回 ErrBudgetExhausted，之后的读取都会失败。
func (b *Budget) Read(r io.Reader, perBody int64) ([]byte, error) {
	if b == nil {
		return ReadLimited(r, perBody)
	}
	b.mu.Lock()
	left := b.left
	b.mu.Unlock()
	if left <= 0 {
		return nil, ErrBudgetExhausted
	}
	limit := min(perBody, left)
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	b.mu.Lock()
	b.left -= int64(len(data))
	b.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		if limit < perBody {
			return nil, ErrBudgetExhausted
		}
		return nil, ErrTooLarge
	}
	return data, nil
}
