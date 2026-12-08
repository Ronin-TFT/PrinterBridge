package discovery

import (
	"fmt"
	"net"
	"net/netip"
	"sort"
)

// MaxHosts 限制单次扫描的主机数，避免误扫整个 /8 网段。
const MaxHosts = 65536

// ParsePrefixes 解析逗号分隔的网段或单个 IP（如 "192.168.1.0/24,10.0.0.5"）。
func ParsePrefixes(list []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, s := range list {
		if s == "" {
			continue
		}
		if p, err := netip.ParsePrefix(s); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("无法识别的网段或 IP：%q", s)
		}
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

// MaxPrefixes 是一次扫描最多指定的网段数。
const MaxPrefixes = 4096

// Hosts 展开网段内的可用主机地址（IPv4；/31、/32 保留全部地址，其他去掉网络号和广播地址）。
func Hosts(prefixes []netip.Prefix) ([]netip.Addr, error) {
	if len(prefixes) > MaxPrefixes {
		return nil, fmt.Errorf("网段太多（最多 %d 个）", MaxPrefixes)
	}
	seen := map[netip.Addr]bool{}
	donePfx := map[netip.Prefix]bool{}
	var out []netip.Addr
	for _, p := range prefixes {
		// 重复的网段只展开一次：否则大量重复的 /16 不会触发 MaxHosts，却要做数十亿次查表
		if p = p.Masked(); donePfx[p] {
			continue
		}
		donePfx[p] = true
		if !p.Addr().Is4() {
			return nil, fmt.Errorf("暂不支持扫描 IPv6 网段：%s", p)
		}
		bits := 32 - p.Bits()
		if bits > 16 {
			return nil, fmt.Errorf("网段 %s 太大（最多 /16）", p)
		}
		total := 1 << bits
		a := p.Addr()
		for i := 0; i < total; i++ {
			if bits >= 2 && (i == 0 || i == total-1) {
				a = a.Next()
				continue
			}
			if !seen[a] {
				seen[a] = true
				out = append(out, a)
			}
			a = a.Next()
		}
		if len(out) > MaxHosts {
			return nil, fmt.Errorf("待扫描主机超过 %d 个", MaxHosts)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Less(out[j]) })
	return out, nil
}

// Subnet 是本机的一个待扫描网段。
type Subnet struct {
	Iface  string       // 网卡名
	Prefix netip.Prefix // 实际扫描的网段
	// Full 是网卡上配置的原始网段；比 /24 大时 Prefix 会收缩为本机所在的 /24
	Full netip.Prefix
}

// Narrowed 判断扫描范围是否比网卡网段小。
func (s Subnet) Narrowed() bool { return s.Full.Bits() < s.Prefix.Bits() }

// LocalSubnets 返回本机所有私有 IPv4 网段；比 /24 大的网段收缩为本机所在的 /24。
func LocalSubnets() ([]netip.Prefix, error) {
	subs, err := LocalSubnetDetails("")
	var out []netip.Prefix
	for _, s := range subs {
		out = append(out, s.Prefix)
	}
	return out, err
}

// LocalSubnetDetails 返回本机私有 IPv4 网段的详细信息；iface 非空时只看该网卡。
func LocalSubnetDetails(iface string) ([]Subnet, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	seen := map[netip.Prefix]bool{}
	var out []Subnet
	found := false
	for _, ifc := range ifaces {
		if iface != "" && ifc.Name != iface {
			continue
		}
		found = true
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipnet.IP.To4()
			if ip4 == nil || !ipnet.IP.IsPrivate() {
				continue
			}
			addr, _ := netip.AddrFromSlice(ip4)
			ones, _ := ipnet.Mask.Size()
			full := netip.PrefixFrom(addr, ones).Masked()
			p := netip.PrefixFrom(addr, max(ones, 24)).Masked()
			if !seen[p] {
				seen[p] = true
				out = append(out, Subnet{Iface: ifc.Name, Prefix: p, Full: full})
			}
		}
	}
	if iface != "" && !found {
		return nil, fmt.Errorf("找不到网卡 %q", iface)
	}
	return out, nil
}
