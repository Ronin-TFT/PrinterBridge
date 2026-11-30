package main

import (
	"errors"
	"flag"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
)

// parseFlags 解析选项；选项错误时 flag 包已打印说明，这里只返回用法错误码。
func parseFlags(fs *flag.FlagSet, args []string, stderr io.Writer) error {
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return &exitError{code: exitUsage}
	}
	return nil
}

// formatFlag 注册 -format 以及兼容的 -json / -csv，返回解析后的格式。
func formatFlag(fs *flag.FlagSet) func() (string, error) {
	format := fs.String("format", "", "输出格式：table、json、jsonl（每行一台）、csv（每个耗材一行，Excel 可直接打开）")
	asJSON := fs.Bool("json", false, "等同 -format json")
	asCSV := fs.Bool("csv", false, "等同 -format csv")
	return func() (string, error) {
		f := strings.ToLower(*format)
		for _, alias := range []struct {
			on   bool
			name string
		}{{*asJSON, "json"}, {*asCSV, "csv"}} {
			if !alias.on {
				continue
			}
			if f != "" && f != alias.name {
				return "", usageErr("-%s 与 -format %s 冲突", alias.name, f)
			}
			f = alias.name
		}
		switch f {
		case "":
			return "table", nil
		case "table", "json", "jsonl", "csv":
			return f, nil
		}
		return "", usageErr("不支持的输出格式：%s（可选 table、json、jsonl、csv）", f)
	}
}

// snmpFlags 注册 SNMP / IPP 相关的公共选项；返回的 finish 需在 fs.Parse 之后调用。
func snmpFlags(fs *flag.FlagSet) (o *collector.Options, finish func() error) {
	opts := collector.DefaultOptions()
	o = &opts
	fs.StringVar(&o.SNMP.Version, "snmp-version", o.SNMP.Version, "SNMP 版本：1、2c、3")
	port := fs.Uint("snmp-port", 161, "SNMP 端口")
	fs.DurationVar(&o.SNMP.Timeout, "timeout", o.SNMP.Timeout, "单次请求超时")
	fs.IntVar(&o.SNMP.Retries, "retries", o.SNMP.Retries, "SNMP 请求失败后的重试次数")
	fs.DurationVar(&o.DeviceTimeout, "device-timeout", o.DeviceTimeout, "单台设备的总采集时限（SNMP + IPP，0 表示不限）")
	fs.StringVar(&o.SNMP.User, "v3-user", "", "SNMPv3 用户名（密码用环境变量 PB_V3_AUTH_PASS、PB_V3_PRIV_PASS 传入）")
	fs.StringVar(&o.SNMP.AuthProtocol, "v3-auth", "", "SNMPv3 认证协议：MD5、SHA、SHA256、SHA512")
	fs.StringVar(&o.SNMP.PrivProtocol, "v3-priv", "", "SNMPv3 加密协议：DES、AES、AES256")
	fs.IntVar(&o.IPPPort, "ipp-port", o.IPPPort, "IPP 端口")
	fs.BoolVar(&o.DisableIPP, "no-ipp", false, "不使用 IPP")
	fs.BoolVar(&o.DisableEWS, "no-ews", false, "不读取打印机管理网页（只有品牌规则启用了网页适配器的机型才会读取）")
	profDir := profilesFlag(fs)
	finish = func() error {
		if *port == 0 || *port > 65535 {
			return usageErr("SNMP 端口无效：%d", *port)
		}
		if o.SNMP.Retries < 0 {
			return usageErr("-retries 不能为负数")
		}
		o.SNMP.Port = uint16(*port)
		o.IPPTimeout = o.SNMP.Timeout + time.Second
		// community 和 SNMPv3 密码只从环境变量读取：命令行参数会留在 shell 历史和进程列表里
		if v := os.Getenv("PB_COMMUNITY"); v != "" {
			o.SNMP.Community = v
		}
		o.SNMP.AuthPass = os.Getenv("PB_V3_AUTH_PASS")
		o.SNMP.PrivPass = os.Getenv("PB_V3_PRIV_PASS")
		reg, err := loadProfiles(*profDir)
		o.Profiles = reg
		return err
	}
	return o, finish
}

// flagSet 判断某个选项是否在命令行上显式给出。
func flagSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}
