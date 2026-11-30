package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/agent"
	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
)

// stdin 可在测试中替换（注册码只从标准输入读取，不接受命令行参数）。
var stdin io.Reader = os.Stdin

const agentUsage = `用法：printerbridge agent <子命令> [选项]

在连接了 USB 打印机的 Windows / Linux 电脑上运行，读取本机打印队列并上报给服务器。

  enroll   用管理员在网页“客户端”页生成的注册码注册（注册码从标准输入读取）
  run      开始定时上报（一般作为系统服务运行）
  status   显示注册信息和待发送的数据
  collect  读取一次本机打印队列并输出 JSON（不上报，排查问题用）
`

func cmdAgent(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, agentUsage)
		return &exitError{code: exitUsage}
	}
	switch args[0] {
	case "enroll":
		return agentEnroll(ctx, args[1:], stdout, stderr)
	case "run":
		return agentRun(ctx, args[1:], stdout, stderr)
	case "status":
		return agentStatus(args[1:], stdout, stderr)
	case "collect":
		return agentCollect(ctx, args[1:], stdout, stderr)
	case "winspool-helper":
		// 内部使用：在子进程中调用 winspool，输出 JSON（卡住时由父进程结束）
		ps, err := agent.EnumLocalPrinters()
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(ps)
	case "-h", "--help", "help":
		fmt.Fprint(stdout, agentUsage)
		return nil
	}
	fmt.Fprintf(stderr, "未知的 agent 子命令：%s\n\n%s", args[0], agentUsage)
	return &exitError{code: exitUsage}
}

func stateDirFlag(fs *flag.FlagSet) *string {
	return fs.String("state-dir", agent.DefaultStateDir(), "状态目录（注册信息、密钥、待发送数据）")
}

func agentEnroll(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("agent enroll", flag.ContinueOnError)
	server := fs.String("server", "", "服务器地址，如 https://192.168.1.10:8787（必须是 HTTPS）")
	fp := fs.String("server-fingerprint", "", "服务器证书指纹 sha256:…（自签名证书时必填，见服务器启动日志或网页“客户端”页）")
	dir := stateDirFlag(fs)
	force := fs.Bool("force", false, "已注册时重新注册（会得到新的客户端 ID，旧的队列需要在网页上重新批准）")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法：printerbridge agent enroll -server https://主机:8787 [-server-fingerprint sha256:…]\n\n注册码从标准输入读取（不要写在命令行里）。")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args, stderr); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("注册码不能作为命令行参数（会留在命令历史里），请在提示后输入或从标准输入传入")
	}
	srv, err := agent.ParseServer(*server)
	if err != nil {
		return usageErr("%v", err)
	}
	pin, err := agent.ParseFingerprint(*fp)
	if err != nil {
		return usageErr("%v", err)
	}
	st := &agent.Store{Dir: *dir}
	if c, err := st.LoadConfig(); err == nil && !*force {
		return usageErr("已经注册过（客户端 %s，服务器 %s）。确实要重新注册请加 -force", c.AgentID, c.Server)
	}
	fmt.Fprint(stderr, "请输入注册码：")
	line, err := bufio.NewReader(io.LimitReader(stdin, 256)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	code := strings.TrimSpace(line)
	fmt.Fprintln(stderr)
	if code == "" {
		return usageErr("没有读到注册码")
	}
	hc, err := agent.NewHTTPClient(pin, 20*time.Second)
	if err != nil {
		return usageErr("%v", err)
	}
	host, _ := os.Hostname()
	cl := &agent.Client{Server: srv, HTTP: hc}
	resp, err := cl.Enroll(ctx, agentproto.EnrollRequest{Code: code, Hostname: host, OS: runtime.GOOS + "/" + runtime.GOARCH, Version: version})
	if err != nil {
		return fmt.Errorf("注册失败：%w", err)
	}
	if err := st.SaveEnrollment(agent.Config{Server: srv, AgentID: resp.AgentID, ServerFingerprint: pin, IntervalS: resp.IntervalS}, resp.AgentKey); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "注册成功：客户端 %s。\n现在可以运行 printerbridge agent run（建议配置为系统服务）。本机队列上报后，需要管理员在网页上批准。\n", resp.AgentID)
	return nil
}

func collectorFor(cupsTarget string) (agent.Collector, error) {
	if runtime.GOOS == "windows" {
		return &agent.Winspool{}, nil
	}
	c, err := agent.ParseCUPSTarget(cupsTarget)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func agentRun(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("agent run", flag.ContinueOnError)
	dir := stateDirFlag(fs)
	cups := fs.String("cups", "", "本机 CUPS 地址：unix:/run/cups/cups.sock 或 http://127.0.0.1:631（默认自动选择）")
	once := fs.Bool("once", false, "只运行一个周期（采集、上报、补传）后退出")
	verbose := fs.Bool("v", false, "输出调试日志")
	if err := parseFlags(fs, args, stderr); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("agent run 不接受参数：%v", fs.Args())
	}
	coll, err := collectorFor(*cups)
	if err != nil {
		return usageErr("%v", err)
	}
	st := &agent.Store{Dir: *dir}
	cfg, err := st.LoadConfig()
	if err != nil {
		return err
	}
	key, err := st.LoadKey()
	if err != nil {
		return err
	}
	hc, err := agent.NewHTTPClient(cfg.ServerFingerprint, 30*time.Second)
	if err != nil {
		return err
	}
	lv := slog.LevelInfo
	if *verbose {
		lv = slog.LevelDebug
	}
	r := &agent.Runner{
		Store: st, Client: &agent.Client{Server: cfg.Server, AgentID: cfg.AgentID, Key: key, HTTP: hc},
		Collector: coll, Log: slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: lv})),
		Interval: time.Duration(cfg.IntervalS) * time.Second,
	}
	err = r.Init()
	if err == nil {
		if *once {
			err = r.Tick(ctx)
		} else {
			fmt.Fprintf(stdout, "开始上报到 %s（客户端 %s）。\n", cfg.Server, cfg.AgentID)
			err = r.Run(ctx)
		}
	}
	if errors.Is(err, agent.ErrReenroll) {
		// 单独的退出码：系统服务据此不再自动重启（见 deploy/printerbridge-agent.service）
		return &exitError{code: exitReenroll, msg: err.Error()}
	}
	return err
}

// exitReenroll：客户端密钥被服务器拒绝，需要重新注册
const exitReenroll = 4

func agentStatus(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("agent status", flag.ContinueOnError)
	dir := stateDirFlag(fs)
	if err := parseFlags(fs, args, stderr); err != nil {
		return err
	}
	st := &agent.Store{Dir: *dir}
	cfg, err := st.LoadConfig()
	if err != nil {
		return err
	}
	s, err := st.LoadState(cfg.AgentID)
	if err != nil {
		return err
	}
	reps, gaps, hist := agent.Summary(s)
	fmt.Fprintf(stdout, "服务器：%s\n客户端：%s\n下一个序号：%d\n待发送：%d 次上报、%d 段空缺；待补传：%d 次\n",
		cfg.Server, cfg.AgentID, s.NextSeq, reps, gaps, hist)
	if cfg.ServerFingerprint != "" {
		fmt.Fprintf(stdout, "服务器证书指纹：%s\n", cfg.ServerFingerprint)
	}
	if s.AuthFailed {
		fmt.Fprintln(stdout, "状态：服务器拒绝了客户端密钥，需要重新注册（agent enroll -force）")
	}
	return nil
}

func agentCollect(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("agent collect", flag.ContinueOnError)
	cups := fs.String("cups", "", "本机 CUPS 地址：unix:/run/cups/cups.sock 或 http://127.0.0.1:631")
	if err := parseFlags(fs, args, stderr); err != nil {
		return err
	}
	coll, err := collectorFor(*cups)
	if err != nil {
		return usageErr("%v", err)
	}
	qs, complete, err := coll.Collect(ctx)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(map[string]any{"inventory_complete": complete, "queues": qs})
}
