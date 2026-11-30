package server

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"

	bolt "go.etcd.io/bbolt"
)

// EgressPolicy 是通用 Webhook 的发送策略（管理员在“设置”中配置）。群机器人只能发到官方域名（HTTPS），不受它影响。
//
//   - HTTPSOnly：只允许 https:// 地址；AllowHTTP 中列出的内部接收方仍可以用 http://。
//   - Allow：不为空时，只允许发送到列出的接收方。
//
// 每一项可以是主机名（hooks.example.com）、通配子域名（*.example.com，不含 example.com 本身）、
// IP 地址或网段（10.0.0.0/8）。主机名规则按地址中的主机名匹配；IP 和网段规则按实际连接的地址匹配
// （连接时检查，域名解析到别处也会被拒绝）。原有的限制（不跟随重定向、不连接链路本地地址）照常生效。
type EgressPolicy struct {
	HTTPSOnly bool     `json:"https_only"`
	AllowHTTP []string `json:"allow_http,omitempty"`
	Allow     []string `json:"allow,omitempty"`
}

const (
	maxEgressRules = 64
	maxEgressRule  = 253
)

type egressRule struct {
	host   string       // 完整主机名（小写，无末尾的点）
	suffix string       // 通配：".example.com"
	prefix netip.Prefix // IP 或网段
}

type egressRules []egressRule

func normHost(h string) string { return strings.TrimSuffix(strings.ToLower(h), ".") }

// parseEgressRules 解析并规范化规则列表（去掉空行和重复项）。
func parseEgressRules(field string, list []string) (egressRules, []string, error) {
	var rules egressRules
	var clean []string
	seen := map[string]bool{}
	for _, raw := range list {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if len(s) > maxEgressRule {
			return nil, nil, badRequest(field, "规则太长：%s", truncate(s, 40))
		}
		var r egressRule
		switch {
		case strings.Contains(s, "/"):
			p, err := netip.ParsePrefix(s)
			if err != nil {
				return nil, nil, badRequest(field, "网段格式不对：%s（应形如 10.0.0.0/8）", s)
			}
			if p.Addr().Is4In6() {
				// ::ffff:a.b.c.d/n 写法：换成对应的 IPv4 网段（连接地址也按 IPv4 比较）
				if p.Bits() < 96 {
					return nil, nil, badRequest(field, "网段格式不对：%s（IPv4 映射地址的前缀至少 /96）", s)
				}
				p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
			}
			r.prefix = p.Masked()
			s = r.prefix.String()
		case net.ParseIP(s) != nil:
			ad, _ := netip.ParseAddr(s)
			ad = ad.Unmap()
			r.prefix = netip.PrefixFrom(ad, ad.BitLen())
			s = ad.String()
		default:
			h := normHost(s)
			wild := strings.HasPrefix(h, "*.")
			name := strings.TrimPrefix(h, "*.")
			if name == "" || strings.Contains(name, "*") || !validHostname(name) {
				return nil, nil, badRequest(field, "不是有效的主机名：%s（可以写 hooks.example.com、*.example.com、IP 或网段）", s)
			}
			if wild {
				r.suffix = "." + name
			} else {
				r.host = name
			}
			s = h
		}
		if seen[s] {
			continue
		}
		seen[s] = true
		rules = append(rules, r)
		clean = append(clean, s)
	}
	if len(rules) > maxEgressRules {
		return nil, nil, badRequest(field, "规则最多 %d 条", maxEgressRules)
	}
	return rules, clean, nil
}

// matchHost：主机名（或 IP 字面量）是否被主机名规则或 IP 规则直接允许。
func (rs egressRules) matchHost(host string) bool {
	h := normHost(host)
	ad, err := netip.ParseAddr(h)
	for _, r := range rs {
		switch {
		case r.host != "" && r.host == h:
			return true
		case r.suffix != "" && strings.HasSuffix(h, r.suffix):
			return true
		case err == nil && r.prefix.IsValid() && r.prefix.Contains(ad.Unmap()):
			return true
		}
	}
	return false
}

func (rs egressRules) prefixes() []netip.Prefix {
	var out []netip.Prefix
	for _, r := range rs {
		if r.prefix.IsValid() {
			out = append(out, r.prefix)
		}
	}
	return out
}

// compiledEgress 是解析后的策略。
type compiledEgress struct {
	httpsOnly bool
	allowHTTP egressRules
	allow     egressRules
}

func compileEgress(p EgressPolicy) (compiledEgress, error) {
	c := compiledEgress{httpsOnly: p.HTTPSOnly}
	var err error
	if c.allowHTTP, _, err = parseEgressRules("allow_http", p.AllowHTTP); err != nil {
		return c, err
	}
	if c.allow, _, err = parseEgressRules("allow", p.Allow); err != nil {
		return c, err
	}
	return c, nil
}

// errEgress 表示地址不符合发送策略。
var errEgress = errors.New("通知地址不符合“设置”中的发送策略")

// dialRule 是连接时还要检查的条件：实际连接的地址必须在每一组网段中（每组至少命中一个）。
type dialRule [][]netip.Prefix

// check 判断地址是否符合策略。主机名没有被主机名规则直接允许、但有网段规则时，返回连接时要检查的条件
// （这时无法预先确定是否允许）；完全不可能允许时返回错误。
func (c compiledEgress) check(u *url.URL) (dialRule, error) {
	host := u.Hostname()
	var need dialRule
	if c.httpsOnly && u.Scheme != "https" {
		if !c.allowHTTP.matchHost(host) {
			ps := c.allowHTTP.prefixes()
			if len(ps) == 0 || isIPLiteral(host) {
				return nil, fmt.Errorf("%w：只允许 https:// 地址（%s 不在允许使用 http:// 的列表中）", errEgress, host)
			}
			need = append(need, ps)
		}
	}
	if len(c.allow) > 0 && !c.allow.matchHost(host) {
		ps := c.allow.prefixes()
		if len(ps) == 0 || isIPLiteral(host) {
			return nil, fmt.Errorf("%w：%s 不在允许发送的列表中", errEgress, host)
		}
		need = append(need, ps)
	}
	return need, nil
}

func isIPLiteral(h string) bool { _, err := netip.ParseAddr(h); return err == nil }

// allows 判断实际连接的地址是否满足连接时的条件。
func (d dialRule) allows(ad netip.Addr) bool {
	ad = ad.Unmap()
	for _, group := range d {
		ok := false
		for _, p := range group {
			if p.Contains(ad) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// egress 读取当前的发送策略。已经在事务中时用 egressTx（不要在事务里再开一个事务）。
func (a *App) egress() (compiledEgress, error) {
	var c compiledEgress
	err := a.st.View(func(tx *bolt.Tx) error {
		var err error
		c, err = egressTx(tx)
		return err
	})
	return c, err
}

func egressTx(tx *bolt.Tx) (compiledEgress, error) {
	var s Settings
	if err := getJSON(tx, bSettings, "main", &s); err != nil {
		return compiledEgress{}, err
	}
	return compileEgress(s.Egress)
}

// egressViolation 返回通用 Webhook 地址违反策略的原因（不违反或无法预先确定时为空）。
func egressViolation(c compiledEgress, kind, raw string) string {
	if kind != ChannelWebhook && kind != "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "通知地址无效"
	}
	if _, err := c.check(u); err != nil {
		return err.Error()
	}
	return ""
}
