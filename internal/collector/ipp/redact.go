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
// extra 是从其他来源（如 SNMP）得知的标识，一并去掉。
func Redact(a Attributes, extra ...redact.IDs) Attributes {
	var sc redact.Scrubber
	models := Models(a)
	sc.AddIDs(Identifiers(a), models...)
	for _, ids := range extra {
		sc.AddIDs(ids, models...)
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
				cp[i].Str = filterDeviceID(cp[i].Str, &sc)
				continue
			}
			if name == "printer-make-and-model" {
				cp[i].Str = sc.ModelText(cp[i].Str)
			} else {
				cp[i].Str = sc.Text(cp[i].Str)
			}
		}
		out[name] = cp
	}
	return out
}

func filterDeviceID(s string, sc *redact.Scrubber) string {
	var keep []string
	for _, part := range strings.Split(s, ";") {
		k, val, ok := strings.Cut(part, ":")
		if ok && deviceIDKeep[strings.ToUpper(strings.TrimSpace(k))] {
			// 逐项脱敏：型号项允许保留与打印机名称相同的型号
			k, val = strings.TrimSpace(k), strings.TrimSpace(val)
			switch strings.ToUpper(k) {
			case "MDL", "MODEL":
				val = sc.ModelText(val)
			default:
				val = sc.Text(val)
			}
			keep = append(keep, k+":"+val)
		}
	}
	if len(keep) == 0 {
		return ""
	}
	return strings.Join(keep, ";") + ";"
}

// Identifiers 返回属性里能识别出具体设备或单位的值。
func Identifiers(a Attributes) redact.IDs {
	var ids redact.IDs
	for _, k := range []string{"printer-location", "printer-serial-number", "printer-uuid"} {
		for _, v := range a[k] {
			ids.Strict = append(ids.Strict, strings.TrimPrefix(v.Str, "urn:uuid:"))
		}
	}
	for _, k := range []string{"printer-name", "printer-info", "printer-dns-sd-name"} {
		for _, v := range a[k] {
			ids.Names = append(ids.Names, v.Str)
		}
	}
	if sn := parseDeviceID(a.String("printer-device-id"))["SN"]; sn != "" {
		ids.Strict = append(ids.Strict, sn)
	}
	return ids
}

// Models 返回固件给出的型号文本。
func Models(a Attributes) []string {
	var out []string
	if s := a.String("printer-make-and-model"); s != "" {
		out = append(out, s)
	}
	id := parseDeviceID(a.String("printer-device-id"))
	if id["MDL"] != "" {
		out = append(out, id["MDL"])
	}
	return out
}
