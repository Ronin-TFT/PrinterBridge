package ipp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/netpolicy"
)

// RequestedAttributes 是采集时请求的属性。
var RequestedAttributes = []string{
	"printer-make-and-model", "printer-info", "printer-location", "printer-name",
	"printer-state", "printer-state-reasons", "printer-device-id", "printer-uuid",
	"marker-names", "marker-levels", "marker-colors", "marker-types",
	"printer-impressions-completed", "printer-serial-number",
}

// DefaultPaths 是常见的打印机 IPP 路径，按顺序尝试。
var DefaultPaths = []string{"/ipp/print", "/ipp", "/ipp/printer", "/printers/default", "/"}

// Client 是 IPP 客户端。
type Client struct {
	HTTP  *http.Client
	Port  int
	Paths []string
	TLS   bool // true 时使用 ipps（HTTPS）
	// Session 不为 nil 时，请求经过目标地址策略（固定连接已检查过的 IP、限制跳转），
	// 主机和端口取自 Session.Origin，Host 参数与 Port 字段被忽略。
	Session *netpolicy.Session
	// MaxBody 是响应体上限，<=0 时用 netpolicy.DefaultMaxBody。
	MaxBody int64
	// Budget 是本次采集共享的响应总量预算，nil 表示只限单个响应。
	Budget *netpolicy.Budget
	// PeerSPKI 是最近一次 HTTPS 响应中服务器证书公钥（SubjectPublicKeyInfo）的 SHA-256，十六进制。
	PeerSPKI string
	// Auth 不为 nil 时用 HTTP Basic 发送账号。调用方负责只在已校验的 TLS（或管理员明确允许的
	// 明文 HTTP）上设置它。带账号的请求不跟随任何跳转。
	Auth *BasicAuth
}

// BasicAuth 是 IPP 队列的账号。
type BasicAuth struct {
	User, Pass string
}

// sharedTransport 在所有客户端之间复用（扫描时会创建大量客户端），限制空闲连接数量。
//
// ipps 时不校验证书：打印机几乎都用自签名证书，而这里只读取状态、不发送任何凭据，
// 被中间人伪造的后果仅限于显示错误的耗材数据。
var sharedTransport = func() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // 见上方说明
	// 打印机都在局域网内，直接连接；不走环境变量里的 HTTP 代理（避免内网地址和请求内容经过代理）
	tr.Proxy = nil
	tr.MaxIdleConns = 64
	tr.MaxIdleConnsPerHost = 1
	tr.IdleConnTimeout = 10 * time.Second
	return tr
}()

// CloseIdleConnections 关闭复用中的空闲连接，扫描结束时调用。
func CloseIdleConnections() { sharedTransport.CloseIdleConnections() }

// NewClient 创建带超时的客户端。
func NewClient(timeout time.Duration) *Client {
	return &Client{
		HTTP:  &http.Client{Timeout: timeout, Transport: sharedTransport},
		Port:  631,
		Paths: DefaultPaths,
	}
}

// WithPath 返回以 path 开头、后接默认路径（去重）的路径列表。
func WithPath(path string) []string {
	out := []string{path}
	for _, p := range DefaultPaths {
		if p != path {
			out = append(out, p)
		}
	}
	return out
}

// GetPrinterAttributes 依次尝试各路径，返回第一个成功的响应。
// 连接层面的失败（拒绝连接、超时、TLS 握手失败）与路径无关，不再尝试其他路径。
func (c *Client) GetPrinterAttributes(ctx context.Context, host string) (Attributes, error) {
	var lastErr error
	seen := map[string]bool{}
	for _, path := range c.Paths {
		if seen[path] {
			continue
		}
		seen[path] = true
		attrs, err := c.getAt(ctx, host, path)
		if err == nil {
			return attrs, nil
		}
		lastErr = err
		if ctx.Err() != nil || isConnError(err) || errors.Is(err, netpolicy.ErrBudgetExhausted) {
			break
		}
	}
	return nil, lastErr
}

// isConnError 判断是否为与路径无关的连接错误：建立 TCP 连接失败，或 TLS 握手失败。
// 连接建立之后的超时、连接重置可能只和某个路径有关，仍然继续尝试其他路径。
func isConnError(err error) bool {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true
	}
	var rec tls.RecordHeaderError
	if errors.As(err, &rec) {
		return true
	}
	var alert tls.AlertError
	return errors.As(err, &alert)
}

func (c *Client) getAt(ctx context.Context, host, path string) (Attributes, error) {
	hostPort := net.JoinHostPort(host, strconv.Itoa(c.Port))
	ippScheme, httpScheme := "ipp", "http"
	if c.TLS {
		ippScheme, httpScheme = "ipps", "https"
	}
	hc := c.HTTP
	if c.Session != nil {
		o := c.Session.Origin
		hostPort = net.JoinHostPort(o.Host, strconv.Itoa(o.Port))
		ippScheme, httpScheme, hc = "ipp", o.Scheme, c.Session.Client
		if o.Scheme == "https" {
			ippScheme = "ipps"
		}
	}
	uri := ippScheme + "://" + hostPort + path

	var e Encoder
	e.Header(OpGetPrinterAttributes, newRequestID())
	e.Group(TagOperation)
	e.Str(TagCharset, "attributes-charset", "utf-8")
	e.Str(TagLanguage, "attributes-natural-language", "en")
	e.Str(TagURI, "printer-uri", uri)
	for i, a := range RequestedAttributes {
		name := ""
		if i == 0 {
			name = "requested-attributes"
		}
		e.Str(TagKeyword, name, a)
	}

	// 握手完成时就记录证书：即使之后没有收到响应（连接被关闭、超时），也要留下证据供管理员审批。
	// 回调可能在 Do 返回之后才在传输层的协程里执行，所以先记在本次请求自己的、加锁的状态里，
	// Do 返回后取出并冻结，之后的回调不再改动结果。
	seen := &handshakeSeen{}
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{TLSHandshakeDone: seen.done})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpScheme+"://"+hostPort+path, bytes.NewReader(e.Bytes()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/ipp")
	if c.Auth != nil {
		req.SetBasicAuth(c.Auth.User, c.Auth.Pass)
		// 账号只发给这一个地址：复制客户端并禁止跳转（跳转响应按失败处理）
		nc := *hc
		nc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		hc = &nc
	}
	resp, err := hc.Do(req)
	if spki := seen.freeze(); spki != "" {
		c.PeerSPKI = spki
	}
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		c.PeerSPKI = SPKIHash(resp.TLS.PeerCertificates[0].RawSubjectPublicKeyInfo)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPError{Path: path, Status: resp.StatusCode}
	}
	max := c.MaxBody
	if max <= 0 {
		max = netpolicy.DefaultMaxBody
	}
	body, err := c.Budget.Read(resp.Body, max)
	if err != nil {
		return nil, fmt.Errorf("IPP %s：%w", path, err)
	}
	r, err := Decode(bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if r.Status > 0x00FF { // 0x0000-0x00FF 为成功
		return nil, &StatusError{Path: path, Status: r.Status}
	}
	if len(r.Printer) == 0 {
		return nil, fmt.Errorf("IPP %s 没有返回打印机属性", path)
	}
	return r.Printer, nil
}

// handshakeSeen 记录一次请求中 TLS 握手看到的证书公钥；freeze 之后不再接受新的回调。
type handshakeSeen struct {
	mu     sync.Mutex
	spki   string
	frozen bool
}

func (h *handshakeSeen) done(st tls.ConnectionState, err error) {
	if err != nil || len(st.PeerCertificates) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.frozen {
		h.spki = SPKIHash(st.PeerCertificates[0].RawSubjectPublicKeyInfo)
	}
}

func (h *handshakeSeen) freeze() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.frozen = true
	return h.spki
}

// MarkerInventoryComplete 判断响应里的耗材清单是否完整可信：必须有 marker-names，
// 且 marker-levels 与之一一对应。缺少或不一致时，不能据此认定某个耗材“已经不存在”。
// 每个名称都必须是有效、非空的 name/text 值（带外值 unknown、no-value 等不算）；余量可以是“未知”。
func MarkerInventoryComplete(a Attributes) bool {
	names := a["marker-names"]
	if len(names) == 0 || len(a["marker-levels"]) != len(names) {
		return false
	}
	for _, v := range names {
		switch v.Tag {
		case TagName, TagText, TagNameLang, TagTextLang:
		default:
			return false
		}
		if !v.Valid || strings.TrimSpace(v.Str) == "" {
			return false
		}
	}
	return true
}

// HTTPError 是 IPP 请求返回的非 200 HTTP 状态。
type HTTPError struct {
	Path   string
	Status int
}

func (e *HTTPError) Error() string { return fmt.Sprintf("IPP %s 返回 HTTP %d", e.Path, e.Status) }

// StatusError 是 IPP 响应中的错误状态码（0x0100 以上）。
type StatusError struct {
	Path   string
	Status uint16
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("IPP %s 返回状态 0x%04x", e.Path, e.Status)
}

// IPP 中与认证相关的状态码（RFC 8011 §B.1.4）。
const (
	StatusForbidden        = 0x0401 // client-error-forbidden
	StatusNotAuthenticated = 0x0402 // client-error-not-authenticated
	StatusNotAuthorized    = 0x0403 // client-error-not-authorized
)

// IsAuthError 判断错误是否表示“需要登录或账号被拒绝”：HTTP 401/403，
// 或 IPP 状态 forbidden / not-authenticated / not-authorized。
// 匿名请求返回它表示需要账号；带账号的请求返回它是明确的认证失败（计入失败锁定）。
func IsAuthError(err error) bool {
	var he *HTTPError
	if errors.As(err, &he) {
		return he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden
	}
	var se *StatusError
	if errors.As(err, &se) {
		switch se.Status {
		case StatusForbidden, StatusNotAuthenticated, StatusNotAuthorized:
			return true
		}
	}
	return false
}

// SPKIHash 返回证书公钥信息的 SHA-256（十六进制小写）。
func SPKIHash(rawSPKI []byte) string {
	h := sha256.Sum256(rawSPKI)
	return hex.EncodeToString(h[:])
}

// Parse 把 IPP 打印机属性转换为打印机快照（不填写 IP 和采集时间，不识别品牌）。
func Parse(a Attributes) *model.Printer {
	p := &model.Printer{Status: model.StatusUnknown}
	p.AddSource(model.SourceIPP)

	devID := parseDeviceID(a.String("printer-device-id"))
	p.Model = a.String("printer-make-and-model")
	if p.Model == "" {
		p.Model = strings.TrimSpace(devID["MFG"] + " " + devID["MDL"])
	}
	// 先记录原始厂商名，规范化由品牌适配规则完成
	p.Vendor = devID["MFG"]
	p.Description = a.String("printer-info")
	p.Location = a.String("printer-location")
	p.Hostname = a.String("printer-name")
	p.Serial = a.String("printer-serial-number")
	if p.Serial == "" {
		p.Serial = devID["SN"]
	}
	if n, ok := a.Int("printer-impressions-completed"); ok && n >= 0 {
		p.PageCount = int64(n)
	}

	if st, ok := a.Int("printer-state"); ok {
		switch st {
		case 3:
			p.Status = model.StatusIdle
		case 4:
			p.Status = model.StatusPrinting
		case 5:
			p.Status = model.StatusStopped
		}
	}
	reasons := a.Strings("printer-state-reasons")
	for _, r := range reasons {
		if s := TranslateReason(r); s != "" {
			p.Alerts = append(p.Alerts, s)
		}
	}
	if len(reasons) > 0 { // 没有问题时打印机报告 "none"；完全没有这个属性说明读不到状态
		p.AddFaultReport(model.SourceIPP, FaultsFromReasons(reasons))
	}

	names := a.Strings("marker-names")
	levels := a.Ints("marker-levels", model.LevelUnknown)
	colors := a.Strings("marker-colors")
	types := a.Strings("marker-types")
	for i, name := range names {
		// marker-levels 本身就是百分比（0-100，或 -1/-2/-3 特殊值）；
		// marker-high-levels 是“将满”阈值，不是容量，不能作为分母
		s := model.Supply{Name: name, Level: model.LevelUnknown, Capacity: 100, Unit: model.UnitPercent}
		if i < len(levels) {
			s.Level = levels[i]
		}
		if i < len(colors) {
			s.Color = ColorName(colors[i])
		}
		if i < len(types) {
			s.Type = NormalizeType(types[i])
		}
		s.ComputePercent()
		p.Supplies = append(p.Supplies, s)
	}
	return p
}

// NormalizeType 把 IPP 的 marker-types 关键字（如 "toner-cartridge"）转成与 SNMP 一致的
// 驼峰写法（"tonerCartridge"），这样品牌规则和翻译规则只需要写一套类型名。
func NormalizeType(t string) string {
	parts := strings.Split(strings.TrimSpace(t), "-")
	for i := 1; i < len(parts); i++ {
		if parts[i] != "" {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
	}
	return strings.Join(parts, "")
}

// parseDeviceID 解析 IEEE 1284 设备 ID（如 "MFG:HP;MDL:LaserJet M404;"）。
func parseDeviceID(s string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(s, ";") {
		k, v, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		k = strings.ToUpper(strings.TrimSpace(k))
		switch k {
		case "MANUFACTURER":
			k = "MFG"
		case "MODEL":
			k = "MDL"
		case "SERIALNUMBER", "SERN":
			k = "SN"
		}
		out[k] = strings.TrimSpace(v)
	}
	return out
}

// ColorName 把 marker-colors 的 "#RRGGBB" 转成颜色名；多色（如三色墨盒）返回 "multi"。
func ColorName(c string) string {
	c = strings.ToUpper(strings.TrimSpace(c))
	if strings.Count(c, "#") > 1 {
		return "multi"
	}
	switch c {
	case "#000000":
		return "black"
	case "#00FFFF":
		return "cyan"
	case "#FF00FF":
		return "magenta"
	case "#FFFF00":
		return "yellow"
	case "", "NONE":
		return ""
	}
	return strings.ToLower(c)
}

var reasonNames = map[string]string{
	"media-empty":                      "缺纸",
	"media-needed":                     "缺纸",
	"media-low":                        "纸张不足",
	"media-jam":                        "卡纸",
	"door-open":                        "机盖打开",
	"cover-open":                       "机盖打开",
	"toner-low":                        "墨粉不足",
	"toner-empty":                      "墨粉用尽",
	"marker-supply-low":                "墨粉/墨水不足",
	"marker-supply-empty":              "墨粉/墨水用尽",
	"marker-waste-almost-full":         "废粉/废墨将满",
	"marker-waste-full":                "废粉/废墨已满",
	"offline":                          "脱机",
	"paused":                           "已暂停",
	"input-tray-missing":               "进纸盒缺失",
	"output-tray-missing":              "出纸盒缺失",
	"output-area-almost-full":          "出纸盒将满",
	"output-area-full":                 "出纸盒已满",
	"developer-low":                    "显影剂不足",
	"developer-empty":                  "显影剂用尽",
	"opc-near-eol":                     "感光鼓寿命将尽",
	"opc-life-over":                    "感光鼓寿命已尽",
	"fuser-under-temperature":          "定影器温度过低",
	"fuser-over-temperature":           "定影器温度过高",
	"spool-area-full":                  "缓存已满",
	"connecting-to-device":             "正在连接设备",
	"shutdown":                         "已关机",
	"timed-out":                        "超时",
	"interpreter-resource-unavailable": "解释器资源不足",
	"user-intervention-required":       "需要人工处理",
}

// FaultsFromReasons 从 printer-state-reasons 得出故障代码（去重）。
func FaultsFromReasons(reasons []string) []string {
	var out []string
	for _, r := range reasons {
		if f := model.FaultFromReason(r); f != "" && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

// TranslateReason 把 printer-state-reasons 关键字翻译为中文；"none" 返回空串，
// 未知关键字原样返回，方便社区补充。
func TranslateReason(r string) string {
	base := r
	for _, suf := range []string{"-report", "-warning", "-error"} {
		base = strings.TrimSuffix(base, suf)
	}
	if base == "none" || base == "" {
		return ""
	}
	if s, ok := reasonNames[base]; ok {
		return s
	}
	return r
}

// newRequestID 返回随机的 request-id。RFC 8011 §4.1.2 规定取值为 1 到 2^31-1，
// 严格实现的打印机（如 CUPS ippeveprinter）收到最高位为 1 的值会返回 bad-request。
func newRequestID() uint32 {
	return rand.Uint32N(math.MaxInt32) + 1
}
