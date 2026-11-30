package snmp

import (
	"bytes"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"

	"github.com/Ronin-TFT/PrinterBridge/internal/redact"
)

// 整列都要替换的敏感列（所有行），以及敏感标量。
var (
	// 除序列号外，Printer-MIB 还有操作员、维修联系人、打印机名称；控制台显示内容可能含用户名或文档名
	sensitiveColumns = []string{OIDPrtGeneralSerialCol, oidPrtGeneralOperatorCol, oidPrtGeneralServiceCol,
		oidPrtGeneralNameCol, oidPrtConsoleTextCol}
	sensitiveScalars = []string{OIDSysContact, OIDSysName, OIDSysLocation}
)

// textColumns 是解析需要、导出时保留的描述文字（可能是 GBK）；另有 sysDescr 和 hrDeviceDescr。
var textColumns = []string{OIDSuppliesDescription, OIDColorantValue, OIDAlertDescription}

func inColumn(oid string, cols ...string) bool {
	for _, c := range cols {
		if oid == c || strings.HasPrefix(oid, c+".") {
			return true
		}
	}
	return false
}

// stripControl 把控制字符换成空格（换行和制表符保留）。
func stripControl(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			return ' '
		}
		return r
	}, s)
}

// Redact 在导出前去掉可能识别出具体单位或设备的信息，返回被修改的值的数量。
//
// 步骤：先收集序列号、主机名、位置、联系人的原始值，把这些 OID 替换为 REDACTED；
// 再在需要保留的描述文字中去掉这些标识的其他出现（例如 sysDescr 里带着主机名），
// 以及 IP、MAC、URL 主机名、.local 名称；其余 OctetString 一律替换。IpAddress 类型的值统一替换为 0.0.0.0。
// types 用于识别 IpAddress 类型，可以为 nil。
// extra 是从其他来源（如 IPP）得知的标识，一并去掉。
func Redact(v Vars, types Types, extra ...redact.IDs) int {
	var sc redact.Scrubber
	models := Models(v)
	sc.AddIDs(Identifiers(v), models...)
	for _, ids := range extra {
		sc.AddIDs(ids, models...)
	}
	var targets []string
	for _, oid := range sensitiveScalars {
		if _, ok := v[oid]; ok {
			targets = append(targets, oid)
		}
	}
	for _, col := range sensitiveColumns {
		for _, oid := range v.Column(col) {
			targets = append(targets, oid)
		}
	}

	n := 0
	for _, oid := range targets {
		if v.Str(oid) == redact.Placeholder {
			continue
		}
		v[oid] = []byte(redact.Placeholder)
		n++
	}
	for oid, val := range v {
		switch x := val.(type) {
		case []byte:
			if inColumn(oid, OIDHrPrinterErrorCol) && len(x) <= 4 {
				continue // 状态位
			}
			var out string
			switch {
			case oid == OIDSysDescr, inColumn(oid, OIDHrDeviceDescrCol):
				out = sc.ModelText(stripControl(DecodeText(x)))
			case inColumn(oid, textColumns...):
				out = sc.Text(stripControl(DecodeText(x)))
			default:
				// 其余文字和二进制数据（托盘名、时间、MAC 等）解析用不到，又无法逐字检查，一律替换
				out = redact.Placeholder
			}
			if out != DecodeText(x) {
				v[oid] = []byte(out)
				n++
			} else if !roundTrips(x, out) {
				// 文字没变，但原始字节里有解码时丢掉的内容：只保留文字
				v[oid] = []byte(out)
			}
		case string:
			if types != nil && types[oid] == "64" { // IpAddress
				if x != redact.IP(x) {
					v[oid] = redact.IP(x)
					n++
				}
			}
		}
	}
	return n
}

// Identifiers 返回能识别出具体设备或单位的原始值（需在 Redact 之前调用）。
// 控制台文字多是“Ready”一类的状态，不算标识。
func Identifiers(v Vars) redact.IDs {
	ids := redact.IDs{
		Strict: []string{v.Str(OIDSysContact), v.Str(OIDSysLocation)},
		Names:  []string{v.Str(OIDSysName)},
	}
	for _, col := range []string{OIDPrtGeneralSerialCol, oidPrtGeneralOperatorCol, oidPrtGeneralServiceCol} {
		for _, oid := range v.Column(col) {
			ids.Strict = append(ids.Strict, v.Str(oid))
		}
	}
	for _, oid := range v.Column(oidPrtGeneralNameCol) {
		ids.Names = append(ids.Names, v.Str(oid))
	}
	return ids
}

// Models 返回固件给出的型号文本（hrDeviceDescr）。
func Models(v Vars) []string {
	var out []string
	for _, oid := range v.Column(OIDHrDeviceDescrCol) {
		if s := v.Str(oid); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// roundTrips 判断文字是否完整代表了原始字节（UTF-8 或 GBK，末尾的 NUL 和空白除外）。
// 是则保留原始字节，供测试 GBK 解码。
func roundTrips(x []byte, text string) bool {
	x = bytes.TrimRight(x, "\x00 \t\r\n")
	if utf8.Valid(x) {
		return string(x) == text
	}
	b, err := simplifiedchinese.GB18030.NewEncoder().String(text)
	return err == nil && b == string(x)
}
