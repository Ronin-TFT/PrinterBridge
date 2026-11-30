package main

import (
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/server"
)

const certUsage = `用法：printerbridge cert <子命令> [选项]

  info   显示 HTTPS 证书的地址、到期时间和指纹（客户端注册时用的指纹）
  renew  用原来的私钥重新签发证书（指纹不变，已注册的客户端不受影响），完成后重启服务
`

func cmdCert(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, certUsage)
		return &exitError{code: exitUsage}
	}
	sub := args[0]
	if sub == "-h" || sub == "--help" || sub == "help" {
		fmt.Fprint(stdout, certUsage)
		return nil
	}
	if sub != "info" && sub != "renew" {
		fmt.Fprintf(stderr, "未知的 cert 子命令：%s\n\n%s", sub, certUsage)
		return &exitError{code: exitUsage}
	}
	defCfg, _ := defaultPaths()
	fs := flag.NewFlagSet("cert "+sub, flag.ContinueOnError)
	cfgPath := fs.String("config", defCfg, "配置文件")
	var hostsFlag *string
	if sub == "renew" {
		hostsFlag = fs.String("hosts", "", "新证书的地址，逗号分隔（默认沿用原证书）")
	}
	if err := parseFlags(fs, args[1:], stderr); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("cert %s 不接受参数：%v", sub, fs.Args())
	}
	cfg, err := server.LoadConfigFile(*cfgPath, server.DefaultConfig())
	if err != nil {
		return usageErr("读取配置失败：%v", err)
	}
	if !cfg.TLS() {
		return usageErr("配置 %s 没有启用 HTTPS（tls_cert / tls_key）", *cfgPath)
	}
	var ci server.CertInfo
	if sub == "info" {
		if ci, err = server.ReadCertInfo(cfg.Server.TLSCert); err != nil {
			return err
		}
	} else {
		var hosts []string
		if *hostsFlag != "" {
			hosts = strings.Split(*hostsFlag, ",")
		}
		var backup string
		if ci, backup, err = server.RenewCert(cfg.Server.TLSCert, cfg.Server.TLSKey, hosts, time.Now()); err != nil {
			return fmt.Errorf("续期失败：%w", err)
		}
		fmt.Fprintf(stdout, "证书已续期（原证书备份为 %s）。请重启服务使新证书生效。\n", backup)
	}
	fmt.Fprintf(stdout, "证书文件：%s\n证书地址：%s\n到期时间：%s\n证书指纹：%s（注册客户端时使用，续期后不变）\n浏览器 SHA-256 指纹：%s（用来核对浏览器显示的证书，续期后会变）\n", cfg.Server.TLSCert,
		strings.Join(ci.Hosts, "、"), ci.NotAfter.Local().Format("2006-01-02 15:04"), ci.Fingerprint, ci.CertSHA256)
	if left := time.Until(ci.NotAfter); left < 30*24*time.Hour {
		fmt.Fprintln(stdout, "注意：证书将在 30 天内到期或已过期，请运行 printerbridge cert renew。")
	}
	return nil
}
