package server

import (
	"bytes"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Config 是启动配置（serve.yaml + 命令行）。界面上可修改的设置保存在数据库里，见 Settings。
type Config struct {
	Version int `yaml:"version"`
	Server  struct {
		Listen            string `yaml:"listen"`
		TLSCert           string `yaml:"tls_cert"`
		TLSKey            string `yaml:"tls_key"`
		AllowInsecureHTTP bool   `yaml:"allow_insecure_http"`
	} `yaml:"server"`
	Storage struct {
		DataDir string `yaml:"data_dir"`
		KeyFile string `yaml:"key_file"`
	} `yaml:"storage"`
	ProfilesDir string `yaml:"profiles_dir"`
	Limits      struct {
		PollWorkers        int      `yaml:"poll_workers"`
		ScanWorkers        int      `yaml:"scan_workers"`
		ScanMaxInFlight    int      `yaml:"scan_max_inflight"`
		ScanCollectWorkers int      `yaml:"scan_collect_workers"`
		DeviceTimeout      Duration `yaml:"device_timeout"`
		ScanTimeout        Duration `yaml:"scan_timeout"`
	} `yaml:"limits"`
	// SNMPPort/IPPPort 一般不用改；打印机经过端口映射时才需要设置。
	SNMPPort uint16 `yaml:"snmp_port"`
	IPPPort  int    `yaml:"ipp_port"`
	Network  struct {
		// AllowedNetworks 是额外允许访问的网段（IP 地址和主机名解析结果都必须落在允许网段内）。
		// 默认已包含 10/8、172.16/12、192.168/16 和所有扫描网段。
		AllowedNetworks []string `yaml:"allowed_networks"`
	} `yaml:"network"`
	// Agent 是主机客户端（第 4 阶段）的设置。客户端接口只在服务器直接提供 HTTPS 时启用。
	Agent struct {
		// ReportInterval 是客户端的上报间隔（30s-1h，默认 1m）
		ReportInterval Duration `yaml:"report_interval"`
	} `yaml:"agent"`
}

// DefaultConfig 返回默认配置。
func DefaultConfig() Config {
	var c Config
	c.Version = 1
	c.Server.Listen = "127.0.0.1:8787"
	c.Storage.DataDir = defaultDataDir()
	c.SNMPPort = 161
	c.IPPPort = 631
	c.Limits.PollWorkers = 4
	c.Limits.ScanWorkers = 32
	c.Limits.ScanMaxInFlight = 64
	c.Limits.ScanCollectWorkers = 4
	c.Limits.DeviceTimeout = Duration(30 * time.Second)
	c.Limits.ScanTimeout = Duration(15 * time.Minute)
	c.Agent.ReportInterval = Duration(time.Minute)
	return c
}

func defaultDataDir() string {
	if d, err := os.UserConfigDir(); err == nil {
		return filepath.Join(d, "PrinterBridge")
	}
	return "printerbridge-data"
}

// LoadConfigFile 读取 YAML 配置，未出现的字段保留 base 中的值；不认识的字段报错。
func LoadConfigFile(path string, base Config) (Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return base, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	c := base
	if err := dec.Decode(&c); err != nil {
		return base, fmt.Errorf("%s：%w", path, err)
	}
	return c, nil
}

// Validate 检查配置并补全派生值。
func (c *Config) Validate() error {
	if c.Version != 1 {
		return fmt.Errorf("不支持的配置版本 %d", c.Version)
	}
	host, _, err := net.SplitHostPort(c.Server.Listen)
	if err != nil {
		return fmt.Errorf("监听地址 %q 无效（示例：127.0.0.1:8787）", c.Server.Listen)
	}
	if (c.Server.TLSCert == "") != (c.Server.TLSKey == "") {
		return fmt.Errorf("tls_cert 和 tls_key 需要同时设置")
	}
	if !isLoopback(host) && c.Server.TLSCert == "" && !c.Server.AllowInsecureHTTP {
		return fmt.Errorf("监听 %s 会让局域网内其他电脑访问。请配置 HTTPS 证书（tls_cert/tls_key），"+
			"或确认风险后加上 --allow-insecure-http（局域网内的登录密码可能被截获）", c.Server.Listen)
	}
	if c.Storage.DataDir == "" {
		return fmt.Errorf("data_dir 不能为空")
	}
	if c.Storage.KeyFile == "" {
		c.Storage.KeyFile = filepath.Join(c.Storage.DataDir, "master.key")
	}
	if c.SNMPPort == 0 || c.IPPPort < 1 || c.IPPPort > 65535 {
		return fmt.Errorf("snmp_port 和 ipp_port 应在 1-65535 之间")
	}
	for _, n := range c.Network.AllowedNetworks {
		p, err := netip.ParsePrefix(strings.TrimSpace(n))
		if err != nil {
			return fmt.Errorf("allowed_networks 中的网段 %q 无效", n)
		}
		if p.Bits() < 8 {
			return fmt.Errorf("allowed_networks 中的网段 %q 范围过大", n)
		}
	}
	if ri := c.Agent.ReportInterval.D(); ri != 0 && (ri < 30*time.Second || ri > time.Hour) {
		return fmt.Errorf("agent.report_interval 应在 30s 到 1h 之间")
	}
	l := &c.Limits
	if l.PollWorkers < 1 || l.PollWorkers > 64 {
		return fmt.Errorf("poll_workers 应在 1-64 之间")
	}
	if l.ScanWorkers < 1 || l.ScanCollectWorkers < 1 {
		return fmt.Errorf("scan_workers 和 scan_collect_workers 至少为 1")
	}
	if l.DeviceTimeout.D() < time.Second || l.ScanTimeout.D() < time.Minute {
		return fmt.Errorf("device_timeout 至少 1s，scan_timeout 至少 1m")
	}
	return nil
}

// TLS 是否启用 HTTPS。
func (c *Config) TLS() bool { return c.Server.TLSCert != "" }

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
