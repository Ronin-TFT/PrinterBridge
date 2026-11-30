package ipp

import (
	"strings"

	"github.com/Ronin-TFT/PrinterBridge/internal/redact"
)

// dumpAllowlist 是公开提交的 dump 中保留的属性；其余属性（名称、位置、URI、UUID、
// 序列号、网络配置等）一律不导出。
var dumpAllowlist = map[string]bool{
	"printer-make-and-model":        true,
	"printer-device-id":             true, // 只保留 MFG/MDL/CMD/CLS，见下
	"printer-state":                 true,
	"printer-state-reasons":         true,
	"marker-names":                  true,
	"marker-levels":                 true,
	"marker-colors":                 true,
	"marker-types":                  true,
	"printer-impressions-completed": true,
}

var deviceIDKeep = map[string]bool{"MFG": true, "MANUFACTURER": true, "MDL": true, "MODEL": true, "CMD": true, "COMMAND SET": true, "CLS": true, "CLASS": true}

// Redact 返回只包含白名单属性、且已去掉设备标识的副本。
func Redact(a Attributes) Attributes {
	var sc redact.Scrubber
	for _, k := range []string{"printer-name", "printer-location", "printer-info", "printer-serial-number", "printer-uuid", "printer-dns-sd-name"} {
		for _, v := range a[k] {
			sc.AddIdentifier(strings.TrimPrefix(v.Str, "urn:uuid:"))
		}
	}
	for k, v := range parseDeviceID(a.String("printer-device-id")) {
		if k == "SN" {
			sc.AddIdentifier(v)
		}
	}

	out := Attributes{}
	for name, vals := range a {
		if !dumpAllowlist[name] {
			continue
		}
		cp := make([]Value, len(vals))
		copy(cp, vals)
		for i := range cp {
			if name == "printer-device-id" {
				cp[i].Str = filterDeviceID(cp[i].Str)
			}
			cp[i].Str = sc.Text(cp[i].Str)
		}
		out[name] = cp
	}
	return out
}

func filterDeviceID(s string) string {
	var keep []string
	for _, part := range strings.Split(s, ";") {
		k, _, ok := strings.Cut(part, ":")
		if ok && deviceIDKeep[strings.ToUpper(strings.TrimSpace(k))] {
			keep = append(keep, strings.TrimSpace(part))
		}
	}
	if len(keep) == 0 {
		return ""
	}
	return strings.Join(keep, ";") + ";"
}
