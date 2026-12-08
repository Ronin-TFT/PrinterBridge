package model

import (
	"slices"
	"strings"
)

// 设备故障代码：由采集层从标准数据（SNMP hrPrinterDetectedErrorState、IPP printer-state-reasons）
// 直接得出，不依赖翻译或品牌规则改写后的显示文本，供“设备故障”告警规则使用。
// 耗材不足、用尽由耗材规则负责，不在这里重复。
const (
	FaultJam         = "jam"          // 卡纸
	FaultPaperEmpty  = "paper_empty"  // 缺纸（含进纸盒为空）
	FaultDoorOpen    = "door_open"    // 机盖打开
	FaultService     = "service"      // 需要维修
	FaultTrayMissing = "tray_missing" // 进纸盒或出纸盒缺失
	FaultOutputFull  = "output_full"  // 出纸盒已满
	FaultWasteFull   = "waste_full"   // 废粉/废墨已满
)

// AllFaults 是全部故障代码（界面和通知中的显示顺序）。
var AllFaults = []string{FaultJam, FaultPaperEmpty, FaultDoorOpen, FaultService, FaultTrayMissing, FaultOutputFull, FaultWasteFull}

// FaultNames 是故障代码的中文名称。
var FaultNames = map[string]string{
	FaultJam:         "卡纸",
	FaultPaperEmpty:  "缺纸",
	FaultDoorOpen:    "机盖打开",
	FaultService:     "需要维修",
	FaultTrayMissing: "纸盒缺失",
	FaultOutputFull:  "出纸盒已满",
	FaultWasteFull:   "废粉/废墨已满",
}

// reasonFaults 是 IPP printer-state-reasons（以及 CUPS、Windows 客户端上报的同名原因）对应的故障代码。
var reasonFaults = map[string]string{
	"media-jam":           FaultJam,
	"media-empty":         FaultPaperEmpty,
	"media-needed":        FaultPaperEmpty,
	"door-open":           FaultDoorOpen,
	"cover-open":          FaultDoorOpen,
	"interlock-open":      FaultDoorOpen,
	"input-tray-missing":  FaultTrayMissing,
	"output-tray-missing": FaultTrayMissing,
	"output-area-full":    FaultOutputFull,
	"marker-waste-full":   FaultWasteFull,
}

// FaultFromReason 返回一个 printer-state-reasons 关键字对应的故障代码，不是故障时返回空串。
// 带 -report 后缀的只是提示信息，不算故障。
func FaultFromReason(r string) string {
	if strings.HasSuffix(r, "-report") {
		return ""
	}
	return reasonFaults[strings.TrimSuffix(strings.TrimSuffix(r, "-warning"), "-error")]
}

// ValidFault 判断是否为已知的故障代码。
func ValidFault(code string) bool {
	_, ok := FaultNames[code]
	return ok
}

// FaultReport 是一个来源完整读到的故障状态（Faults 为空表示这个来源确认没有故障）。
type FaultReport struct {
	Source Source   `json:"source"`
	Faults []string `json:"faults,omitempty"`
}

// AddFaultReport 记录一个来源完整读到的故障状态，并把故障并入 Faults。同一来源只记录第一次。
func (p *Printer) AddFaultReport(s Source, faults []string) {
	if slices.ContainsFunc(p.FaultReports, func(r FaultReport) bool { return r.Source == s }) {
		return
	}
	p.FaultReports = append(p.FaultReports, FaultReport{Source: s, Faults: slices.Clone(faults)})
	for _, f := range faults {
		p.AddFault(f)
	}
}

// AddFault 加入一个故障代码（去重）。
func (p *Printer) AddFault(code string) {
	if code != "" && !slices.Contains(p.Faults, code) {
		p.Faults = append(p.Faults, code)
	}
}
