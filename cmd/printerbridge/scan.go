package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/discovery"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

func cmdScan(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("scan", flag.ContinueOnError)
	co, finish := snmpFlags(fs)
	getFormat := formatFlag(fs)
	cidr := fs.String("cidr", "", "要扫描的网段，逗号分隔，如 192.168.1.0/24,10.0.5.0/24（默认：本机所在网段）")
	iface := fs.String("interface", "", "只扫描指定网卡所在的网段（如 eth0）")
	dryRun := fs.Bool("dry-run", false, "只显示将要扫描的网段和主机数，不实际扫描")
	noMDNS := fs.Bool("no-mdns", false, "不使用 mDNS 发现")
	workers := fs.Int("workers", 128, "同时探测的主机数")
	inflight := fs.Int("max-inflight", 256, "探测阶段同时进行的网络连接上限（网络设备较老时可调小）")
	collectWorkers := fs.Int("collect-workers", 16, "同时读取数据的打印机数")
	probe := fs.Duration("probe-timeout", 800*time.Millisecond, "探测阶段的超时")
	if err := parseFlags(fs, args, stderr); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("多余的参数：%s（网段请用 -cidr 指定）", strings.Join(fs.Args(), " "))
	}
	if err := finish(); err != nil {
		return err
	}
	format, err := getFormat()
	if err != nil {
		return err
	}
	if *workers < 1 || *collectWorkers < 1 {
		return usageErr("-workers 和 -collect-workers 至少为 1")
	}

	o := discovery.DefaultOptions()
	o.Collect = *co
	o.Workers = *workers
	o.MaxInFlight = *inflight
	o.CollectWorkers = *collectWorkers
	o.ProbeTimeout = *probe
	o.MDNS = !*noMDNS
	o.MDNSIface = *iface
	o.StrictScope = *cidr != "" || *iface != ""

	if *cidr != "" {
		if *iface != "" {
			return usageErr("-cidr 与 -interface 不能同时使用")
		}
		ps, err := discovery.ParsePrefixes(strings.Split(*cidr, ","))
		if err != nil {
			return usageErr("%v", err)
		}
		o.Prefixes = ps
	} else {
		subs, err := discovery.LocalSubnetDetails(*iface)
		if err != nil {
			return err
		}
		if len(subs) == 0 {
			return fmt.Errorf("没有找到本机的局域网网段，请用 -cidr 指定")
		}
		for _, sub := range subs {
			o.Prefixes = append(o.Prefixes, sub.Prefix)
			fmt.Fprintf(stderr, "网卡 %s：扫描 %s", sub.Iface, sub.Prefix)
			if sub.Narrowed() {
				fmt.Fprintf(stderr, "（网卡网段为 %s，默认只扫描本机所在的 /24；需要全部请用 -cidr %s）", sub.Full, sub.Full)
			}
			fmt.Fprintln(stderr)
		}
	}
	hosts, err := discovery.Hosts(o.Prefixes)
	if err != nil {
		return usageErr("%v", err)
	}
	names := make([]string, len(o.Prefixes))
	for i, p := range o.Prefixes {
		names[i] = p.String()
	}
	if *dryRun {
		fmt.Fprintf(stdout, "将扫描 %s，共 %d 台主机。\n", strings.Join(names, ", "), len(hosts))
		return nil
	}

	interactive := format == "table" && isTerminal(stderr)
	fmt.Fprintf(stderr, "正在扫描 %s（%d 台主机）...\n", strings.Join(names, ", "), len(hosts))
	if interactive {
		o.Progress = func(done, total int) {
			fmt.Fprintf(stderr, "\r  已探测 %d/%d", done, total)
		}
		o.OnCollect = func(n int) {
			fmt.Fprintf(stderr, "\n  正在读取 %d 台设备的数据...", n)
		}
	}
	start := time.Now()
	printers, err := discovery.Scan(ctx, o)
	if interactive {
		fmt.Fprintln(stderr)
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	full, partial, detected := summarize(printers)
	fmt.Fprintf(stderr, "完成，用时 %s，发现 %d 台打印机（完整 %d，部分数据 %d，仅检测到在线 %d）。\n\n",
		time.Since(start).Round(100*time.Millisecond), len(printers), full, partial, detected)
	if oerr := output(stdout, printers, format); oerr != nil {
		return oerr
	}
	if err != nil {
		return &exitError{code: exitInterrupted, msg: "扫描被中断，以上为部分结果"}
	}
	return nil
}

// summarize 统计：完整读取、部分数据、仅检测到在线（没有 SNMP/IPP 数据）的设备数。
func summarize(ps []*model.Printer) (full, partial, detected int) {
	for _, p := range ps {
		switch {
		case !p.HasSource(model.SourceSNMP) && !p.HasSource(model.SourceIPP):
			detected++
		case p.CollectError != "":
			partial++
		default:
			full++
		}
	}
	return
}
