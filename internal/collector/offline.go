package collector

import (
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/snmp"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/profile"
)

// ParseOffline 解析导出的 SNMP / IPP 数据（任一可为 nil），步骤与实时采集一致：
// 品牌私有 OID → 先应用规则 → 按同一规则决定是否偏好 IPP → 合并 → 再应用规则。
// 没有任何数据时返回 nil。
func ParseOffline(reg *profile.Registry, vars snmp.Vars, attrs ipp.Attributes) (*model.Printer, *profile.Profile) {
	var fromSNMP, fromIPP *model.Printer
	if len(vars) > 0 {
		fromSNMP = snmp.Parse(vars)
		ApplyExtraVars(reg.Match(fromSNMP), vars, fromSNMP)
		reg.Apply(fromSNMP)
	}
	if len(attrs) > 0 {
		fromIPP = ipp.Parse(attrs)
		reg.Apply(fromIPP)
	}
	p := Combine(fromSNMP, fromIPP, PreferIPP(reg, fromSNMP, fromIPP))
	if p == nil {
		return nil, nil
	}
	return p, reg.Apply(p)
}
