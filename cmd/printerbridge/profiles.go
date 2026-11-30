package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/snmp"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/profile"
)

// profilesFlag 注册 -profiles 选项：额外的规则目录，同 id 覆盖内置规则。
func profilesFlag(fs *flag.FlagSet) *string {
	return fs.String("profiles", os.Getenv("PB_PROFILES"),
		"额外的品牌规则目录（*.yaml，同 id 覆盖内置规则；也可用环境变量 PB_PROFILES）")
}

func loadProfiles(dir string) (*profile.Registry, error) {
	r, err := profile.Load(dir)
	if err != nil {
		return nil, fmt.Errorf("加载品牌规则失败：%w", err)
	}
	return r, nil
}

// cmdProfiles 列出已加载的规则，同时起到校验 YAML 的作用。
func cmdProfiles(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("profiles", flag.ContinueOnError)
	dir := profilesFlag(fs)
	if err := parseFlags(fs, args, stderr); err != nil {
		return err
	}
	reg, err := loadProfiles(*dir)
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\t品牌\t企业号\t关键词\t已验证\t来源")
	for _, p := range reg.Profiles() {
		vendor := p.Vendor
		if p.VendorZH != "" && p.VendorZH != p.Vendor {
			vendor += " " + p.VendorZH
		}
		if p.Kind == "common" {
			vendor = "（通用规则）"
		}
		verified := "否"
		if p.Verified {
			verified = "是"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", p.ID, vendor,
			strings.Join(p.Match.Enterprise, ","), strings.Join(p.Match.Keywords, ","), verified, p.File)
	}
	return tw.Flush()
}

// cmdParse 离线解析 dump 文件：没有打印机也能调试品牌规则。
// 可同时传入 .snmprec 和 .ipp.json，结果按采集时的规则合并。
func cmdParse(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("parse", flag.ContinueOnError)
	dir := profilesFlag(fs)
	getFormat := formatFlag(fs)
	if err := parseFlags(fs, args, stderr); err != nil {
		return err
	}
	format, err := getFormat()
	if err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return usageErr("用法：printerbridge parse [选项] <文件.snmprec> [文件.ipp.json]")
	}
	reg, err := loadProfiles(*dir)
	if err != nil {
		return err
	}

	var fromSNMP, fromIPP *model.Printer
	var vars snmp.Vars
	for _, path := range fs.Args() {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		if strings.HasSuffix(path, ".json") {
			var attrs ipp.Attributes
			if err = json.NewDecoder(f).Decode(&attrs); err == nil {
				fromIPP = collector.Merge(fromIPP, ipp.Parse(attrs))
			}
		} else {
			if vars, err = snmp.ReadSnmprec(f); err == nil {
				fromSNMP = collector.Merge(fromSNMP, snmp.Parse(vars))
			}
		}
		f.Close()
		if err != nil {
			return fmt.Errorf("%s：%w", path, err)
		}
	}
	// 与实时采集使用同一套步骤：品牌私有 OID → 先应用规则 → 按同一规则决定是否偏好 IPP → 合并
	if fromSNMP != nil && vars != nil {
		collector.ApplyExtraVars(reg.Match(fromSNMP), vars, fromSNMP)
	}
	if fromSNMP != nil {
		reg.Apply(fromSNMP)
	}
	if fromIPP != nil {
		reg.Apply(fromIPP)
	}
	result := collector.Combine(fromSNMP, fromIPP, collector.PreferIPP(reg, fromSNMP, fromIPP))
	if result == nil {
		return fmt.Errorf("没有读到任何数据")
	}
	result.IP = "（离线）"
	prof := reg.Apply(result)
	if prof != nil {
		fmt.Fprintf(stderr, "命中品牌规则：%s（%s）\n\n", prof.ID, prof.File)
	} else {
		fmt.Fprint(stderr, "没有命中任何品牌规则，只应用了通用规则。\n\n")
	}
	return output(stdout, []*model.Printer{result}, format)
}
