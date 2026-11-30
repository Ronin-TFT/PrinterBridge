package server

import (
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
)

// 打印机的接入方式（见 docs/phase2-design.md §0.1）
const (
	EndpointNetwork    = "network_printer" // 网络打印机：SNMP + IPP（默认路径）
	EndpointIPPQueue   = "ipp_queue"       // 共享打印队列：只访问给定的 IPP 路径
	EndpointAgentQueue = "agent_queue"     // 客户端上报的本机队列（第 4 阶段）
)

// Endpoint 描述如何访问一台打印机。
type Endpoint struct {
	Kind string `json:"kind"`
	// network_printer
	IP string `json:"ip,omitempty"`
	// ipp_queue：scheme 为 http/https（ipp:// 对应 http，ipps:// 对应 https），路径原样保存
	Scheme string `json:"scheme,omitempty"`
	Host   string `json:"host,omitempty"`
	Port   int    `json:"port,omitempty"`
	Path   string `json:"path,omitempty"`
	// agent_queue
	AgentID  string `json:"agent_id,omitempty"`
	QueueKey string `json:"queue_key,omitempty"`
}

// Key 返回唯一键：同一种接入方式下，键相同即为同一台打印机。也用作界面上显示的“地址”。
func (e Endpoint) Key() string {
	switch e.Kind {
	case EndpointIPPQueue:
		return e.URI()
	case EndpointAgentQueue:
		return "agent:" + e.AgentID + "/" + e.QueueKey
	default:
		return e.IP
	}
}

// URI 返回共享队列的 ipp:// 或 ipps:// 地址。
func (e Endpoint) URI() string {
	s := "ipp"
	if e.Scheme == "https" {
		s = "ipps"
	}
	host := e.Host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return s + "://" + host + ":" + strconv.Itoa(e.Port) + e.Path
}

// Queue 转换为采集参数。
func (e Endpoint) Queue() collector.Queue {
	return collector.Queue{Scheme: e.Scheme, Host: e.Host, Port: e.Port, Path: e.Path}
}

// ParseQueueURI 解析并规范化共享队列地址：
//   - 支持 ipp://、ipps://、http://、https://；ipp/ipps 缺省端口 631，http/https 分别为 80/443；
//   - 主机名转小写；不允许用户名密码、查询参数和片段；
//   - 路径原样保留（不做任何改写，也不追加默认路径）。
func ParseQueueURI(raw string) (Endpoint, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 512 {
		return Endpoint{}, fmt.Errorf("请填写队列地址（如 ipp://192.168.1.20:631/printers/Office）")
	}
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return Endpoint{}, fmt.Errorf("队列地址里不能有空格或控制字符")
		}
	}
	if strings.ContainsAny(raw, "?#") {
		return Endpoint{}, fmt.Errorf("队列地址里不能有 ? 或 # 部分")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return Endpoint{}, fmt.Errorf("无法识别的队列地址：%v", err)
	}
	e := Endpoint{Kind: EndpointIPPQueue}
	switch strings.ToLower(u.Scheme) {
	case "ipp":
		e.Scheme, e.Port = "http", 631
	case "ipps":
		e.Scheme, e.Port = "https", 631
	case "http":
		e.Scheme, e.Port = "http", 80
	case "https":
		e.Scheme, e.Port = "https", 443
	default:
		return Endpoint{}, fmt.Errorf("队列地址应以 ipp://、ipps://、http:// 或 https:// 开头")
	}
	if u.User != nil {
		return Endpoint{}, fmt.Errorf("队列地址里不能包含用户名或密码（账号请在凭据中配置）")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return Endpoint{}, fmt.Errorf("队列地址里不能有 ? 或 # 部分")
	}
	if u.Opaque != "" {
		return Endpoint{}, fmt.Errorf("无法识别的队列地址")
	}
	e.Host = strings.ToLower(u.Hostname())
	if e.Host == "" {
		return Endpoint{}, fmt.Errorf("队列地址缺少主机")
	}
	if a, err := netip.ParseAddr(e.Host); err == nil {
		if a.Zone() != "" {
			return Endpoint{}, fmt.Errorf("不支持带网卡标识的 IPv6 地址")
		}
		e.Host = a.Unmap().String()
	} else if !validHostname(e.Host) {
		return Endpoint{}, fmt.Errorf("主机名 %q 无效", e.Host)
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return Endpoint{}, fmt.Errorf("端口 %q 无效", p)
		}
		e.Port = n
	}
	e.Path = u.EscapedPath()
	if e.Path == "" || e.Path == "/" {
		return Endpoint{}, fmt.Errorf("请填写队列路径（如 /printers/Office）")
	}
	return e, nil
}

func validHostname(h string) bool {
	if len(h) > 253 {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

// endpointOf 返回记录的接入方式；旧版本记录没有该字段，按网络打印机处理。
func endpointOf(p *PrinterRecord) Endpoint {
	if p.Endpoint.Kind == "" {
		return Endpoint{Kind: EndpointNetwork, IP: p.Address}
	}
	return p.Endpoint
}

// bindAddr 返回按网段匹配凭据绑定用的地址：网络打印机是它的 IP；共享队列在地址是 IP 字面量时
// 就是它，是主机名时无法预先确定（采集时按本次解析出的地址匹配），返回零值。
func bindAddr(ep Endpoint) netip.Addr {
	host := ep.IP
	if ep.Kind == EndpointIPPQueue {
		host = ep.Host
	}
	a, _ := netip.ParseAddr(host)
	return a.Unmap()
}
