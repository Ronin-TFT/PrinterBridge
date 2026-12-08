package discovery

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/grandcat/zeroconf"
)

// MDNSServices 是打印机常用的 DNS-SD 服务类型。
var MDNSServices = []string{"_ipp._tcp", "_ipps._tcp", "_printer._tcp", "_pdl-datastream._tcp"}

// MDNSService 是一条服务广播。
type MDNSService struct {
	Type string // 如 "_ipp._tcp"
	Port int
	Path string // TXT 中 rp 字段（IPP 资源路径），已补全前导 "/"
}

// MDNSResult 是一台通过 mDNS 发现的设备。
type MDNSResult struct {
	Addr     netip.Addr
	Instance string            // 服务实例名，一般是打印机名称
	Services []MDNSService     // 发现到的服务
	TXT      map[string]string // TXT 记录（ty=型号、note=位置 等）
}

// mDNS 结果上限：局域网里任何设备都能广播，伪造大量服务不能撑大内存和后续采集量。
const (
	maxMDNSAddrs    = 1024 // 不同 IPv4 地址数
	maxMDNSServices = 16   // 每个地址保留的服务数（去重后）
	maxMDNSTXT      = 32   // 每个地址保留的 TXT 键数
	maxMDNSValue    = 255  // TXT 值的最大长度
)

// BrowseMDNS 在 wait 时间内浏览打印机服务，按 IPv4 地址合并结果。
// ifaces 非空时只在这些网卡上收发 mDNS。
func BrowseMDNS(ctx context.Context, wait time.Duration, ifaces ...net.Interface) (map[netip.Addr]*MDNSResult, error) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()

	var (
		mu  sync.Mutex
		out = map[netip.Addr]*MDNSResult{}
		wg  sync.WaitGroup
	)
	var firstErr error
	for _, svc := range MDNSServices {
		var opts []zeroconf.ClientOption
		if len(ifaces) > 0 {
			opts = append(opts, zeroconf.SelectIfaces(ifaces))
		}
		resolver, err := zeroconf.NewResolver(opts...)
		if err != nil {
			firstErr = err
			continue
		}
		entries := make(chan *zeroconf.ServiceEntry, 32)
		wg.Add(1)
		go func(svc string) {
			defer wg.Done()
			for e := range entries {
				for _, ip := range e.AddrIPv4 {
					a, ok := netip.AddrFromSlice(ip.To4())
					if !ok {
						continue
					}
					mu.Lock()
					r := out[a]
					if r == nil {
						if len(out) >= maxMDNSAddrs {
							mu.Unlock()
							continue
						}
						r = &MDNSResult{Addr: a, Instance: e.Instance, TXT: map[string]string{}}
						out[a] = r
					}
					ms := MDNSService{Type: svc, Port: e.Port}
					for _, kv := range e.Text {
						if k, v, ok := strings.Cut(kv, "="); ok {
							k = strings.ToLower(k)
							if len(v) > maxMDNSValue {
								v = v[:maxMDNSValue]
							}
							if _, have := r.TXT[k]; have || len(r.TXT) < maxMDNSTXT {
								r.TXT[k] = v
							}
							if k == "rp" {
								ms.Path = "/" + strings.TrimPrefix(v, "/")
							}
						}
					}
					dup := false
					for _, x := range r.Services {
						dup = dup || x == ms
					}
					if !dup && len(r.Services) < maxMDNSServices {
						r.Services = append(r.Services, ms)
					}
					mu.Unlock()
				}
			}
		}(svc)
		// Browse 一开始就启动了内部循环，无论成功还是失败，entries 都由 zeroconf 在循环结束时关闭，
		// 这里绝不能再关闭（否则会重复关闭导致 panic）。
		if err := resolver.Browse(ctx, svc, "local.", entries); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	<-ctx.Done()
	wg.Wait()
	if len(out) == 0 && firstErr != nil {
		return nil, firstErr
	}
	return out, nil
}
