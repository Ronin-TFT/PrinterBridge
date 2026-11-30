package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/server"
)

// cmdServe 启动网页界面和后台自动化（定时轮询、定时扫描、告警通知）。
func cmdServe(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "配置文件（YAML，见 deploy/serve.example.yaml）")
	listen := fs.String("listen", "", "监听地址，默认 127.0.0.1:8787（只允许本机访问）")
	dataDir := fs.String("data-dir", "", "数据目录（数据库、首次设置令牌）")
	keyFile := fs.String("key-file", "", "主密钥文件，默认 <数据目录>/master.key；建议与数据库分开备份")
	profiles := fs.String("profiles", "", "额外的品牌规则目录")
	tlsCert := fs.String("tls-cert", "", "HTTPS 证书文件")
	tlsKey := fs.String("tls-key", "", "HTTPS 私钥文件")
	insecure := fs.Bool("allow-insecure-http", false, "允许在非本机地址上使用 HTTP（局域网内密码可能被截获）")
	check := fs.Bool("check-config", false, "只检查配置，不启动")
	verbose := fs.Bool("v", false, "输出调试日志")
	printToken := fs.Bool("print-setup-token", false, "在输出中显示首次设置令牌（默认只在终端里直接运行时显示，作为服务运行时只写文件位置，避免令牌留在日志里）")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法：printerbridge serve [选项]\n\n启动网页界面（默认 http://127.0.0.1:8787）。")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args, stderr); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("serve 不接受参数：%v", fs.Args())
	}

	cfg := server.DefaultConfig()
	if *cfgPath != "" {
		var err error
		if cfg, err = server.LoadConfigFile(*cfgPath, cfg); err != nil {
			return usageErr("读取配置失败：%v", err)
		}
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if set["listen"] {
		cfg.Server.Listen = *listen
	}
	if set["data-dir"] {
		cfg.Storage.DataDir = *dataDir
	}
	if set["key-file"] {
		cfg.Storage.KeyFile = *keyFile
	}
	if set["profiles"] {
		cfg.ProfilesDir = *profiles
	}
	if set["tls-cert"] {
		cfg.Server.TLSCert = *tlsCert
	}
	if set["tls-key"] {
		cfg.Server.TLSKey = *tlsKey
	}
	if set["allow-insecure-http"] {
		cfg.Server.AllowInsecureHTTP = *insecure
	}
	if err := cfg.Validate(); err != nil {
		return usageErr("%v", err)
	}
	if *check {
		rep, err := server.Preflight(cfg, time.Now())
		for _, l := range rep.Lines {
			fmt.Fprintln(stdout, "  "+l)
		}
		if err != nil {
			return fmt.Errorf("检查未通过：%w", err)
		}
		for _, w := range rep.Warnings {
			fmt.Fprintln(stdout, "  注意："+w)
		}
		fmt.Fprintln(stdout, "配置检查通过。")
		return nil
	}

	lv := slog.LevelInfo
	if *verbose {
		lv = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: lv}))
	server.Version = version
	app, err := server.New(cfg, server.Options{Logger: log})
	if err != nil {
		return err
	}
	defer app.Close()
	fmt.Fprintf(stdout, "PrinterBridge 网页界面：%s\n", app.URL())
	if tok, path := app.SetupInfo(); tok != "" {
		if *printToken || isTerminal(stdout) {
			fmt.Fprintf(stdout, "\n首次使用：打开上面的地址，用下面的设置令牌创建管理员账号。\n  设置令牌：%s\n  （也保存在 %s，创建管理员后自动删除）\n\n", tok, path)
		} else {
			fmt.Fprintf(stdout, "首次使用：打开上面的地址创建管理员账号，需要的设置令牌在 %s（只有管理员能读取，创建管理员后自动删除）\n", path)
		}
	}
	if err := app.Run(ctx); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "已停止。")
	return nil
}
