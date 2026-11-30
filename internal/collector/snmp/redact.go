package snmp

import (
	"github.com/Ronin-TFT/PrinterBridge/internal/redact"
)

// 整列都要替换的敏感列（所有行），以及敏感标量。
var (
	sensitiveColumns = []string{OIDPrtGeneralSerialCol}
	sensitiveScalars = []string{OIDSysContact, OIDSysName, OIDSysLocation}
)

// Redact 在导出前去掉可能识别出具体单位或设备的信息，返回被修改的值的数量。
//
// 步骤：先收集序列号、主机名、位置、联系人的原始值，把这些 OID 替换为 REDACTED；
// 再在所有文本值中去掉这些标识的其他出现（例如 sysDescr 里带着主机名），
// 以及 IP、MAC、URL 主机名、.local 名称。IpAddress 类型的值统一替换为 0.0.0.0。
// types 用于识别 IpAddress 类型，可以为 nil。
func Redact(v Vars, types Types) int {
	var sc redact.Scrubber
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
	for _, oid := range targets {
		sc.AddIdentifier(v.Str(oid))
	}

	n := 0
	for _, oid := range targets {
		v[oid] = []byte(redact.Placeholder)
		n++
	}
	for oid, val := range v {
		switch x := val.(type) {
		case []byte:
			// 用 DecodeText 处理 GBK 等编码，脱敏后以 UTF-8 写回
			orig := DecodeText(x)
			if out := sc.Text(orig); out != orig {
				v[oid] = []byte(out)
				n++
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
