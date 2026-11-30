package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/snmp"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/redact"
)

func cmdDump(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("dump", flag.ContinueOnError)
	co, finish := snmpFlags(fs)
	outPath := fs.String("o", "", "输出文件（默认：<品牌>-<型号>.snmprec）")
	noRedact := fs.Bool("no-redact", false, "不脱敏（仅自己调试用，不要公开提交）")
	eo := registerEWSDumpFlags(fs)
	if err := parseFlags(fs, args, stderr); err != nil {
		return err
	}
	if err := finish(); err != nil {
		return err
	}
	if err := eo.check(); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return usageErr("用法：printerbridge dump [选项] <IP>")
	}
	ip := fs.Arg(0)

	// 整个导出受总时限约束；dump 要遍历的数据比 get 多，未显式指定时默认放宽到 2 分钟
	userCtx := ctx
	limit := co.DeviceTimeout
	if !flagSet(fs, "device-timeout") {
		limit = 2 * time.Minute
	}
	if limit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, limit)
		defer cancel()
	}
	co.DeviceTimeout = limit
	snmpCtx, cancelSNMP := collector.SNMPStage(ctx, *co)
	v, types, snmpErr := snmp.Dump(snmpCtx, ip, co.SNMP)
	snmpStageExpired := snmpCtx.Err() == context.DeadlineExceeded
	cancelSNMP()
	if snmpErr != nil && userCtx.Err() == nil {
		switch {
		case ctx.Err() == context.DeadlineExceeded:
			snmpErr = fmt.Errorf("超过总时限 %s（可用 -device-timeout 调整）：%w", limit, snmpErr)
		case snmpStageExpired:
			snmpErr = fmt.Errorf("SNMP 阶段用完了分配的时间（总时限 %s 中为 IPP 预留了一部分，可用 -device-timeout 调大）：%w", limit, snmpErr)
		}
	}
	if snmpErr != nil && len(v) == 0 {
		fmt.Fprintln(stderr, "SNMP 导出失败：", snmpErr)
	} else if snmpErr != nil {
		fmt.Fprintln(stderr, "警告：SNMP 导出不完整：", snmpErr)
	}
	var err error

	// IPP 属性也一并导出（JSON），便于分析不支持 SNMP 的机型
	var ippAttrs ipp.Attributes
	if !co.DisableIPP {
		c := ipp.NewClient(co.IPPTimeout)
		c.Port = co.IPPPort
		ippAttrs, err = c.GetPrinterAttributes(ctx, ip)
		if err != nil {
			fmt.Fprintln(stderr, "IPP 读取失败：", err)
		}
	}
	if len(v) == 0 && len(ippAttrs) == 0 {
		if userCtx.Err() != nil {
			return &exitError{code: exitInterrupted, msg: "已中断"}
		}
		return fmt.Errorf("SNMP 和 IPP 都没有读到数据")
	}

	var parsed *model.Printer
	if len(v) > 0 {
		parsed = snmp.Parse(v)
	} else {
		parsed = ipp.Parse(ippAttrs)
	}
	co.Profiles.Apply(parsed)
	base := *outPath
	if base == "" {
		base = safeFileName(displayName(parsed)) + ".snmprec"
	}

	if len(v) > 0 {
		if !*noRedact {
			n := snmp.Redact(v, types)
			fmt.Fprintf(stderr, "已脱敏 %d 项（序列号、主机名、位置、联系人，以及文本中的 IP、MAC、网址主机名）。\n", n)
		}
		f, err := os.Create(base)
		if err != nil {
			return err
		}
		fmt.Fprintf(f, "# PrinterBridge %s dump，%d 个 OID\n", version, len(v))
		if err := snmp.WriteSnmprec(f, v, types); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		fmt.Fprintf(stderr, "SNMP 数据已写入 %s\n", base)
	}
	if len(ippAttrs) > 0 {
		if !*noRedact {
			ippAttrs = ipp.Redact(ippAttrs)
		}
		ippPath := strings.TrimSuffix(base, ".snmprec") + ".ipp.json"
		b, _ := json.MarshalIndent(ippAttrs, "", "  ")
		if err := os.WriteFile(ippPath, b, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(stderr, "IPP 数据已写入 %s\n", ippPath)
	}
	if eo.active() && ctx.Err() == nil {
		// 管理网页导出总是脱敏（-no-redact 不影响）：页面里可能有地址簿等第三方信息
		var sc redact.Scrubber
		for _, id := range []string{ip, parsed.Serial, parsed.Hostname, parsed.Location, parsed.MAC} {
			sc.AddIdentifier(id)
		}
		if err := dumpEWS(ctx, ip, parsed, co.Profiles, eo, base, &sc, stderr); err != nil {
			return err
		}
	}
	if userCtx.Err() != nil {
		return &exitError{code: exitInterrupted, msg: "已中断，写入的文件可能不完整"}
	}
	// 超过总时限、或 SNMP 只导出了一部分：文件已写入，但以“结果不完整”退出
	// （IPP 读取失败不算：很多打印机本来就不支持 IPP）
	if ctx.Err() == context.DeadlineExceeded {
		return &exitError{code: exitPartial, msg: fmt.Sprintf("超过总时限 %s，写入的文件可能不完整", limit)}
	}
	if snmpErr != nil && len(v) > 0 {
		return &exitError{code: exitPartial, msg: "SNMP 导出不完整，已写入读到的部分"}
	}
	fmt.Fprintln(stderr, "\n请检查文件内容后，提交到 https://github.com/Ronin-TFT/PrinterBridge/issues")
	return nil
}

func safeFileName(s string) string {
	s = strings.TrimSpace(strings.Trim(s, "-"))
	if s == "" {
		return "printer"
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == ' ' || r == '/' || r == '\\' || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|':
			b.WriteRune('_')
		default:
			b.WriteRune(r)
		}
	}
	return strings.ToLower(b.String())
}
