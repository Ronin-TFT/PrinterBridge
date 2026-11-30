package main

import (
	"context"
	"flag"
	"io"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

func cmdGet(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("get", flag.ContinueOnError)
	co, finish := snmpFlags(fs)
	getFormat := formatFlag(fs)
	if err := parseFlags(fs, args, stderr); err != nil {
		return err
	}
	if err := finish(); err != nil {
		return err
	}
	format, err := getFormat()
	if err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return usageErr("用法：printerbridge get [选项] <IP>")
	}
	p, err := collector.Collect(ctx, fs.Arg(0), *co)
	ipp.CloseIdleConnections()
	if err != nil {
		if ctx.Err() != nil {
			return &exitError{code: exitInterrupted, msg: "已中断"}
		}
		return err
	}
	if err := output(stdout, []*model.Printer{p}, format); err != nil {
		return err
	}
	// 中断优先于“数据不完整”
	if ctx.Err() != nil {
		return &exitError{code: exitInterrupted, msg: "已中断，以上为部分结果"}
	}
	if p.CollectError != "" {
		return &exitError{code: exitPartial, msg: "数据不完整：" + p.CollectError}
	}
	return nil
}
