package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/server"
)

// 安装时的默认位置
func defaultPaths() (configFile, dataDir string) {
	switch runtime.GOOS {
	case "linux":
		return "/etc/printerbridge/serve.yaml", "/var/lib/printerbridge"
	case "windows":
		pd := os.Getenv("ProgramData")
		if pd == "" {
			pd = `C:\ProgramData`
		}
		return filepath.Join(pd, "PrinterBridge", "serve.yaml"), filepath.Join(pd, "PrinterBridge", "data")
	}
	d := server.DefaultConfig().Storage.DataDir
	return filepath.Join(d, "serve.yaml"), filepath.Join(d, "data")
}

const serveTemplate = `# PrinterBridge 网页界面配置（由 printerbridge init 生成）
# 界面里能改的设置（SNMP、轮询间隔、告警、通知）保存在数据库中，不在这里。
version: 1

server:
  listen: %s
  # 自签名 HTTPS 证书。续期：printerbridge cert renew -config 本文件
  tls_cert: %s
  tls_key: %s
  allow_insecure_http: false

storage:
  data_dir: %s
  # 主密钥用于加密密码、community、通知地址等，首次启动时自动生成。
  # 请和数据库分开备份；丢失后已保存的密码无法恢复。
  key_file: %s

# 主机客户端（USB 打印机）上报间隔
agent:
  report_interval: 1m
`

// cmdInit 生成服务器的配置文件和自签名 HTTPS 证书。已有的文件不会被覆盖。
func cmdInit(args []string, stdout, stderr io.Writer) error {
	defCfg, defData := defaultPaths()
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	cfgPath := fs.String("config", defCfg, "要生成的配置文件")
	dataDir := fs.String("data-dir", defData, "数据目录（数据库）")
	listen := fs.String("listen", "0.0.0.0:8787", "监听地址；0.0.0.0 表示允许局域网访问")
	hostsFlag := fs.String("hosts", "", "证书里的服务器地址，逗号分隔，如 192.168.1.10,printers.school.lan（默认自动检测本机地址）")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法：printerbridge init [选项]\n\n生成网页服务的配置文件和自签名 HTTPS 证书（已有的文件不会被覆盖）。")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args, stderr); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("init 不接受参数：%v", fs.Args())
	}
	cfgFile, err := filepath.Abs(*cfgPath)
	if err != nil {
		return err
	}
	var hosts []string
	if *hostsFlag != "" {
		hosts = strings.Split(*hostsFlag, ",")
	}

	var cfg server.Config
	if _, err := os.Stat(cfgFile); err == nil {
		// 已有配置：只检查，补齐缺少的证书，不修改配置文件
		if cfg, err = server.LoadConfigFile(cfgFile, server.DefaultConfig()); err != nil {
			return fmt.Errorf("读取已有的配置 %s 失败：%w", cfgFile, err)
		}
		fmt.Fprintf(stdout, "配置文件已存在，不会修改：%s\n", cfgFile)
		if !cfg.TLS() {
			fmt.Fprintln(stdout, "提示：这份配置没有启用 HTTPS（tls_cert / tls_key）。主机客户端需要 HTTPS；可以删除配置后重新运行 init，或手动填写证书路径。")
		}
	} else if errors.Is(err, os.ErrNotExist) {
		data, err := filepath.Abs(*dataDir)
		if err != nil {
			return err
		}
		if _, _, err := net.SplitHostPort(*listen); err != nil {
			return usageErr("监听地址格式应为 IP:端口，如 0.0.0.0:8787")
		}
		dir := filepath.Dir(cfgFile)
		tlsDir := filepath.Join(dir, "tls")
		cfg = server.DefaultConfig()
		cfg.Server.Listen = *listen
		cfg.Server.TLSCert = filepath.Join(tlsDir, "server.crt")
		cfg.Server.TLSKey = filepath.Join(tlsDir, "server.key")
		cfg.Storage.DataDir = data
		cfg.Storage.KeyFile = filepath.Join(dir, "master.key")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if err := os.MkdirAll(data, 0o700); err != nil {
			return err
		}
		// 已有数据库但主密钥不在新配置指向的位置：不要生成新配置，否则启动时会创建一把新密钥
		if _, err := os.Stat(filepath.Join(data, "printerbridge.db")); err == nil {
			if _, err := os.Stat(cfg.Storage.KeyFile); err != nil {
				return fmt.Errorf("数据目录 %s 里已有数据库，但 %s 不存在。请先恢复原来的主密钥（或改用原来的配置文件），不要重新初始化", data, cfg.Storage.KeyFile)
			}
		}
		body := fmt.Sprintf(serveTemplate, yamlStr(cfg.Server.Listen), yamlStr(cfg.Server.TLSCert), yamlStr(cfg.Server.TLSKey),
			yamlStr(cfg.Storage.DataDir), yamlStr(cfg.Storage.KeyFile))
		f, err := os.OpenFile(cfgFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
		if err != nil {
			return err
		}
		if _, err := f.WriteString(body); err != nil {
			f.Close()
			os.Remove(cfgFile)
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "已生成配置文件：%s\n", cfgFile)
	} else {
		return err
	}

	if cfg.TLS() {
		_, certErr := os.Stat(cfg.Server.TLSCert)
		_, keyErr := os.Stat(cfg.Server.TLSKey)
		switch {
		case certErr == nil && keyErr == nil:
			fmt.Fprintln(stdout, "HTTPS 证书已存在，不会重新生成。")
		case errors.Is(certErr, os.ErrNotExist) && errors.Is(keyErr, os.ErrNotExist):
			if len(hosts) == 0 {
				hosts = server.DetectHosts()
			}
			if _, err := server.GenerateSelfSigned(cfg.Server.TLSCert, cfg.Server.TLSKey, hosts, time.Now()); err != nil {
				return fmt.Errorf("生成证书失败：%w", err)
			}
			fmt.Fprintf(stdout, "已生成自签名证书：%s\n", cfg.Server.TLSCert)
		default:
			return fmt.Errorf("证书 %s 和私钥 %s 只找到一个。请恢复缺少的文件；如果确定要换新证书，把两个都移走后重新运行 init（换私钥后已注册的客户端需要重新注册）",
				cfg.Server.TLSCert, cfg.Server.TLSKey)
		}
	}
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("配置检查失败：%w", err)
	}
	printSummary(stdout, cfgFile, cfg)
	return nil
}

func printSummary(w io.Writer, cfgFile string, cfg server.Config) {
	fmt.Fprintln(w)
	key := cfg.Storage.KeyFile
	if key == "" {
		key = filepath.Join(cfg.Storage.DataDir, "master.key")
	}
	fmt.Fprintf(w, "数据目录：%s\n主密钥：  %s（首次启动时生成，请单独备份）\n", cfg.Storage.DataDir, key)
	if cfg.TLS() {
		if ci, err := server.ReadCertInfo(cfg.Server.TLSCert); err == nil {
			_, port, _ := net.SplitHostPort(cfg.Server.Listen)
			fmt.Fprintf(w, "证书地址：%s\n证书到期：%s\n证书指纹：%s（注册客户端时使用）\n浏览器 SHA-256 指纹：%s\n", strings.Join(ci.Hosts, "、"), ci.NotAfter.Local().Format("2006-01-02"), ci.Fingerprint, ci.CertSHA256)
			fmt.Fprintln(w, "\n浏览器访问（第一次会提示证书不受信任：先核对浏览器显示的 SHA-256 指纹与上面一致，再继续访问）：")
			for _, h := range ci.Hosts {
				if h == "localhost" || h == "127.0.0.1" {
					continue
				}
				if strings.Contains(h, ":") {
					h = "[" + h + "]"
				}
				fmt.Fprintf(w, "  https://%s:%s\n", h, port)
			}
			fmt.Fprintln(w, "\n证书里没有你要用的地址？删除 tls 目录下的两个文件，用 -hosts 指定地址重新运行 init。")
		}
	}
	fmt.Fprintf(w, "\n下一步：启动服务\n  printerbridge serve -config %s\n（安装为系统服务见教程：Linux 用 scripts/install-linux.sh，Windows 用 printerbridge service install）\n", quoteArg(cfgFile))
}

// yamlStr 把字符串写成 YAML 双引号字符串（Windows 路径里的反斜杠需要转义）。
func yamlStr(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + r.Replace(s) + `"`
}

func quoteArg(s string) string {
	if strings.ContainsAny(s, " \t") {
		return `"` + s + `"`
	}
	return s
}
