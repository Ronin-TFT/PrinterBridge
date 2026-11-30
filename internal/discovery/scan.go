// Package discovery 在局域网中发现打印机：网段 SNMP 探测 + 端口探测 + mDNS，合并去重后逐台采集。
package discovery

import (
	"context"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/snmp"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// PrinterPorts：9100 RAW/JetDirect、631 IPP、515 LPD。
var PrinterPorts = []int{9100, 631, 515}

// Options 是扫描参数。
type Options struct {
	Prefixes     []netip.Prefix
	Collect      collector.Options
	ProbeTimeout time.Duration // 单个端口 / SNMP 探测超时
	Workers      int           // 同时探测的主机数
	// MaxInFlight 限制同时进行的网络操作数（SNMP 探测 + TCP 连接），保护老旧交换机和电脑；<=0 不限
	MaxInFlight int
	// CollectWorkers 是同时采集的设备数
	CollectWorkers int
	MDNS           bool
	MDNSWait       time.Duration
	// MDNSIface 非空时 mDNS 只在该网卡上进行
	MDNSIface string
	// StrictScope 为 true 时，mDNS 发现的、不在 Prefixes 内的地址不采集
	// （用户用 -cidr / -interface 明确指定范围时启用）
	StrictScope bool
	// Progress 在探测进度变化时被调用（节流，可为 nil；调用是串行的）。
	Progress func(done, total int)
	// OnCollect 在探测结束、开始逐台采集时被调用，参数为待采集设备数（可为 nil）。
	OnCollect func(n int)
}

// DefaultOptions 返回默认扫描参数。
func DefaultOptions() Options {
	return Options{
		Collect:        collector.DefaultOptions(),
		ProbeTimeout:   800 * time.Millisecond,
		Workers:        128,
		MaxInFlight:    256,
		CollectWorkers: 16,
		MDNS:           true,
		MDNSWait:       3 * time.Second,
	}
}

type candidate struct {
	addr      netip.Addr
	snmpOK    bool
	openPorts []int
	mdns      *MDNSResult
}

// Scan 执行一次完整扫描，结果按 IP 排序。
func Scan(ctx context.Context, o Options) ([]*model.Printer, error) {
	hosts, err := Hosts(o.Prefixes)
	if err != nil {
		return nil, err
	}

	// mDNS 与网段探测并行
	var mdnsRes map[netip.Addr]*MDNSResult
	var mdnsWG sync.WaitGroup
	if o.MDNS {
		mdnsWG.Add(1)
		go func() {
			defer mdnsWG.Done()
			var ifaces []net.Interface
			if o.MDNSIface != "" {
				if ifc, err := net.InterfaceByName(o.MDNSIface); err == nil {
					ifaces = append(ifaces, *ifc)
				}
			}
			mdnsRes, _ = BrowseMDNS(ctx, o.MDNSWait, ifaces...)
		}()
	}

	cands := probeHosts(ctx, hosts, o)
	mdnsWG.Wait()

	byAddr := map[netip.Addr]*candidate{}
	for _, c := range cands {
		byAddr[c.addr] = c
	}
	for a, r := range mdnsRes {
		if c, ok := byAddr[a]; ok {
			c.mdns = r
		} else if o.StrictScope && !inPrefixes(a, o.Prefixes) {
			continue
		} else {
			// mDNS 可能发现扫描网段之外的打印机，同样纳入
			byAddr[a] = &candidate{addr: a, mdns: r}
		}
	}

	// 逐台采集
	list := make([]*candidate, 0, len(byAddr))
	for _, c := range byAddr {
		list = append(list, c)
	}
	if o.OnCollect != nil {
		o.OnCollect(len(list))
	}
	defer ipp.CloseIdleConnections()
	results := make([]*model.Printer, len(list))
	sem := make(chan struct{}, max(1, o.CollectWorkers))
	var wg sync.WaitGroup
	for i, c := range list {
		// 取消（如 Ctrl-C）后不再启动新的采集
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(i int, c *candidate) {
			defer wg.Done()
			defer func() { <-sem }()
			results[i] = collectOne(ctx, c, o)
		}(i, c)
	}
	wg.Wait()

	var out []*model.Printer
	for _, p := range results {
		if p != nil {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := netip.ParseAddr(out[i].IP)
		b, _ := netip.ParseAddr(out[j].IP)
		return a.Less(b)
	})
	return out, ctx.Err()
}

func inPrefixes(a netip.Addr, ps []netip.Prefix) bool {
	for _, p := range ps {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// limiter 限制同时进行的网络操作数；nil 表示不限。
type limiter chan struct{}

func newLimiter(n int) limiter {
	if n <= 0 {
		return nil
	}
	return make(limiter, n)
}

// acquire 在取消时返回 false。
func (l limiter) acquire(ctx context.Context) bool {
	if l == nil {
		return ctx.Err() == nil
	}
	select {
	case l <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (l limiter) release() {
	if l != nil {
		<-l
	}
}

// probeHosts 并发探测每台主机：SNMP 是否为打印机、打印端口是否开放。
// 第一遍 SNMP 不重试；端口开放但 SNMP 没响应的主机，用加倍的超时再试一次 SNMP，
// 以减少因丢包而错过 SNMP 数据的情况，又不会让空网段的流量翻倍。
func probeHosts(ctx context.Context, hosts []netip.Addr, o Options) []*candidate {
	workers := max(1, o.Workers)
	jobs := make(chan netip.Addr)
	var (
		mu     sync.Mutex
		out    []*candidate
		done   int
		lastPg int
		wg     sync.WaitGroup
		pgMu   sync.Mutex
		shown  int
	)
	lim := newLimiter(o.MaxInFlight)
	probeCfg := o.Collect.SNMP
	probeCfg.Timeout = o.ProbeTimeout
	probeCfg.Retries = 0
	retryCfg := probeCfg
	retryCfg.Timeout = 2 * o.ProbeTimeout
	ports := probePorts(o)
	step := max(1, len(hosts)/100) // 进度最多更新约 100 次

	snmpProbe := func(ip string, cfg snmp.Config) bool {
		if o.Collect.DisableSNMP || !lim.acquire(ctx) {
			return false
		}
		defer lim.release()
		pctx := ctx
		if o.Collect.SNMPAuth != nil {
			// 经过凭据绑定与失败锁定：每次探测都是一次凭据使用
			g, err := o.Collect.SNMPAuth(ctx, ip)
			if err != nil {
				return false
			}
			timeout, retries := cfg.Timeout, cfg.Retries
			pctx, cfg = g.Ctx, g.Config
			cfg.Timeout, cfg.Retries = timeout, retries
			v, ok, err := snmp.Probe(pctx, ip, cfg)
			if v != nil && !snmp.IsAuthFailure(err) {
				g.Done(nil)
			} else {
				g.Done(err)
			}
			return err == nil && ok
		}
		_, ok, err := snmp.Probe(pctx, ip, cfg)
		return err == nil && ok
	}

	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for a := range jobs {
				c := &candidate{addr: a}
				ip := a.String()
				var inner sync.WaitGroup
				inner.Add(1)
				go func() {
					defer inner.Done()
					c.snmpOK = snmpProbe(ip, probeCfg)
				}()
				c.openPorts = probePortsLimited(ctx, ip, ports, o.ProbeTimeout, lim)
				inner.Wait()
				if !c.snmpOK && len(c.openPorts) > 0 && ctx.Err() == nil {
					c.snmpOK = snmpProbe(ip, retryCfg)
				}

				mu.Lock()
				if c.snmpOK || len(c.openPorts) > 0 {
					out = append(out, c)
				}
				done++
				n := done
				report := n == len(hosts) || n-lastPg >= step
				if report {
					lastPg = n
				}
				mu.Unlock()
				// 进度回调放在结果锁之外，避免慢的终端输出拖住所有探测协程
				if report && o.Progress != nil {
					pgMu.Lock()
					if n > shown { // 不让较早的进度覆盖较新的
						shown = n
						o.Progress(n, len(hosts))
					}
					pgMu.Unlock()
				}
			}
		}()
	}
	for _, a := range hosts {
		select {
		case jobs <- a:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()
	return out
}

// probePorts 返回要探测的端口：默认打印端口，加上用户指定的 IPP 端口。
func probePorts(o Options) []int {
	ports := append([]int{}, PrinterPorts...)
	if p := ippPort(o); !hasPort(ports, p) {
		ports = append(ports, p)
	}
	return ports
}

func ippPort(o Options) int {
	if o.Collect.IPPPort > 0 {
		return o.Collect.IPPPort
	}
	return 631
}

// ProbePorts 返回开放的 TCP 端口。
func ProbePorts(ctx context.Context, ip string, ports []int, timeout time.Duration) []int {
	return probePortsLimited(ctx, ip, ports, timeout, nil)
}

func probePortsLimited(ctx context.Context, ip string, ports []int, timeout time.Duration, lim limiter) []int {
	var (
		mu   sync.Mutex
		open []int
		wg   sync.WaitGroup
	)
	d := net.Dialer{Timeout: timeout}
	for _, port := range ports {
		wg.Add(1)
		go func(port int) {
			defer wg.Done()
			if !lim.acquire(ctx) {
				return
			}
			defer lim.release()
			conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, strconv.Itoa(port)))
			if err != nil {
				return
			}
			conn.Close()
			mu.Lock()
			open = append(open, port)
			mu.Unlock()
		}(port)
	}
	wg.Wait()
	sort.Ints(open)
	return open
}

func hasPort(ports []int, p int) bool {
	for _, x := range ports {
		if x == p {
			return true
		}
	}
	return false
}

// collectOne 采集一台候选设备。无法读取数据时，只有在有较强证据（SNMP 打印机、9100 端口、mDNS 打印服务）
// 时才作为“仅在线检测”的打印机返回，避免把开了 631 的普通电脑（CUPS）误报为打印机。
func collectOne(ctx context.Context, c *candidate, o Options) *model.Printer {
	ip := c.addr.String()
	co := o.Collect
	// mDNS 广播了 IPP/IPPS 服务时，优先使用广播的端口和资源路径
	if c.mdns != nil {
		for _, svc := range c.mdns.Services {
			switch svc.Type {
			case "_ipp._tcp":
				co.IPPEndpoints = append(co.IPPEndpoints, collector.IPPEndpoint{Port: svc.Port, Path: svc.Path})
			case "_ipps._tcp":
				co.IPPEndpoints = append(co.IPPEndpoints, collector.IPPEndpoint{Port: svc.Port, Path: svc.Path, TLS: true})
			}
		}
	}
	// IPP 端口没开、也没有 mDNS 广播的 IPP 服务时，跳过 IPP，节省时间
	if !hasPort(c.openPorts, ippPort(o)) && len(co.IPPEndpoints) == 0 {
		co.DisableIPP = true
	}
	// 探测阶段 SNMP 没有响应时，不再重复等待 SNMP 超时
	if !c.snmpOK {
		co.DisableSNMP = true
	}
	p, err := collector.Collect(ctx, ip, co)
	strong := c.snmpOK || hasPort(c.openPorts, 9100) || c.mdns != nil
	if err != nil {
		if !strong {
			return nil
		}
		p = &model.Printer{IP: ip, Status: model.StatusUnknown, CollectedAt: time.Now(), CollectError: err.Error()}
	}
	if len(c.openPorts) > 0 {
		p.OpenPorts = c.openPorts
		p.AddSource(model.SourcePort)
	}
	if c.mdns != nil {
		p.AddSource(model.SourceMDNS)
		if p.Hostname == "" {
			p.Hostname = c.mdns.Instance
		}
		if p.Model == "" {
			p.Model = c.mdns.TXT["ty"]
		}
		if p.Location == "" {
			p.Location = c.mdns.TXT["note"]
		}
		if p.Vendor == "" {
			p.Vendor = c.mdns.TXT["usb_mfg"]
		}
		// 补充了 mDNS 信息后重新识别品牌（Apply 可重复调用）
		if p.Profile == "" {
			o.Collect.Profiles.Apply(p)
		}
	}
	return p
}
