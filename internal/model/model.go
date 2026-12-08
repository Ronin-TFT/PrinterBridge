// Package model 定义打印机及耗材的通用数据结构，所有采集方式（SNMP、IPP 等）都输出这些结构。
package model

import "time"

// 耗材余量的特殊值，沿用 RFC 3805（Printer-MIB）的约定。
const (
	LevelOther         = -1 // 其他/未定义
	LevelUnknown       = -2 // 未知
	LevelSomeRemaining = -3 // 有余量但无法给出具体数值
)

// UnitPercent 表示余量本身就是百分比。
const UnitPercent = "percent"

// Source 表示数据来源。
type Source string

const (
	SourceSNMP Source = "snmp"
	SourceIPP  Source = "ipp"
	SourceEWS  Source = "ews" // 打印机管理网页
	// SourceAgent：主机客户端上报的本机队列（第 4 阶段）
	SourceAgent Source = "agent"
	SourceMDNS  Source = "mdns"
	SourcePort  Source = "port"
)

// Status 是归一化后的打印机状态。
type Status string

const (
	StatusUnknown  Status = "unknown"
	StatusIdle     Status = "idle"
	StatusPrinting Status = "printing"
	StatusWarmup   Status = "warmup"
	StatusStopped  Status = "stopped"
	StatusOffline  Status = "offline"
)

// Supply 是一种耗材（墨盒、硒鼓、废粉盒、鼓组件等）。
type Supply struct {
	Name     string `json:"name"`               // 显示名称（经过品牌规则和翻译）
	RawName  string `json:"raw_name,omitempty"` // 打印机返回的原始名称
	Color    string `json:"color,omitempty"`
	Type     string `json:"type,omitempty"`
	Unit     string `json:"unit,omitempty"`     // 余量单位，如 percent、items、sheets；空表示未知
	Level    int    `json:"level"`              // 原始余量，可能是特殊值（<0）
	Capacity int    `json:"capacity,omitempty"` // 原始最大容量，<=0 表示未知
	Percent  int    `json:"percent"`            // 0-100；-1 表示无法计算
	Note     string `json:"note,omitempty"`     // 如“有余量”“未知”
	// Source 是余量数值的来源（snmp / ipp …）；Scope 是“这个耗材存在”由哪一份耗材清单得出
	// （如 SNMP 列出了黑色粉盒、但余量来自 IPP 时，Scope 为 SNMP 清单，Source 为 ipp）。
	Source Source `json:"source,omitempty"`
	Scope  string `json:"scope,omitempty"`
}

// 耗材清单范围
const (
	ScopeSNMP = "snmp:prtMarkerSupplies"
	ScopeIPP  = "ipp:marker"
	// ScopeEWSPrefix + 品牌规则 ID：由管理网页适配器得出的耗材清单
	ScopeEWSPrefix = "ews:"
	// ScopeAgentPrefix + 本机队列键：客户端上报的某个队列的耗材清单
	ScopeAgentPrefix = "agent:"
)

// 采集阶段结果
const (
	OutcomeOK          = "ok"
	OutcomePartial     = "partial"
	OutcomeFailed      = "failed"
	OutcomeSkipped     = "skipped"
	OutcomeUnsupported = "unsupported"
)

// TLSSeen 是一次匿名 TLS 握手看到的服务器证书：Origin 为 https://主机:端口，SPKI 为公钥 SHA-256（十六进制）。
type TLSSeen struct {
	Origin string `json:"origin"`
	SPKI   string `json:"spki"`
}

// StageOutcome 记录一次采集中某个阶段（SNMP、IPP …）的结果。
type StageOutcome struct {
	Source  Source `json:"source"`
	Outcome string `json:"outcome"`
	Error   string `json:"error,omitempty"`
	// Code 是机器可读的原因（如 no_credential、cooldown、identity_unverified），主要用于“跳过”
	Code string `json:"code,omitempty"`
	// InventoryComplete 表示这个阶段完整读到了它负责的耗材清单（InventoryScope），
	// 只有这时“某个耗材没出现”才可以作为耗材被移除的依据
	InventoryComplete bool   `json:"inventory_complete,omitempty"`
	InventoryScope    string `json:"inventory_scope,omitempty"`
	// TLS：通过 HTTPS 访问时，每个地址（origin）握手看到的证书公钥（用于证书信任审批）。
	// 握手成功即记录，不论随后的请求是否成功。
	TLS []TLSSeen `json:"tls,omitempty"`
	// Auth 表示匿名请求被要求登录，本阶段尝试了使用账号（是否真正发送见 Code：跳过时没有发送）
	Auth bool `json:"auth,omitempty"`
}

// ComputePercent 根据 Level 与 Capacity 计算百分比并填写 Note。
func (s *Supply) ComputePercent() {
	switch {
	case s.Level == LevelSomeRemaining:
		s.Percent, s.Note = -1, "有余量"
	case s.Level == LevelUnknown || s.Level == LevelOther || s.Level < 0:
		s.Percent, s.Note = -1, "未知"
	case s.Capacity > 0:
		p := s.Level * 100 / s.Capacity
		if p > 100 {
			p = 100
		}
		s.Percent = p
	case s.Unit == UnitPercent && s.Level <= 100:
		// 容量未知但单位明确是百分比
		s.Percent = s.Level
	default:
		// 容量未知、单位也不是百分比（如订书钉剩余 40 个），无法换算
		s.Percent, s.Note = -1, "未知"
	}
}

// Printer 是一台打印机的完整快照。
type Printer struct {
	IP          string   `json:"ip"`
	MAC         string   `json:"mac,omitempty"`
	Hostname    string   `json:"hostname,omitempty"`
	Vendor      string   `json:"vendor,omitempty"`
	VendorZH    string   `json:"vendor_zh,omitempty"`
	Profile     string   `json:"profile,omitempty"` // 命中的品牌适配规则 ID
	SysObjectID string   `json:"sys_object_id,omitempty"`
	Description string   `json:"description,omitempty"` // sysDescr 或 IPP printer-info
	Model       string   `json:"model,omitempty"`
	Serial      string   `json:"serial,omitempty"`
	Location    string   `json:"location,omitempty"`
	Status      Status   `json:"status"`
	Alerts      []string `json:"alerts,omitempty"`     // 显示用（经过品牌规则和翻译）
	RawAlerts   []string `json:"raw_alerts,omitempty"` // 原始告警；品牌规则每次都从这里重新生成 Alerts
	Faults      []string `json:"faults,omitempty"`     // 设备故障代码（见 fault.go），供故障告警规则使用
	// FaultReports 是各来源完整读到的故障状态（没有完整读到的来源不在其中）：某种故障是否已解除，
	// 要看之前报告过它的来源这次是否都完整读到、且不再报告
	FaultReports []FaultReport `json:"fault_reports,omitempty"`
	PageCount    int64         `json:"page_count,omitempty"`
	Supplies     []Supply      `json:"supplies,omitempty"`
	Sources      []Source      `json:"sources"`
	OpenPorts    []int         `json:"open_ports,omitempty"`
	CollectedAt  time.Time     `json:"collected_at"`
	CollectError string        `json:"collect_error,omitempty"`
	// Stages 是各采集阶段的结构化结果（旧版本数据没有这个字段）
	Stages []StageOutcome `json:"stages,omitempty"`
}

// Stage 返回某个来源的阶段结果，没有时返回 nil。
func (p *Printer) Stage(src Source) *StageOutcome {
	for i := range p.Stages {
		if p.Stages[i].Source == src {
			return &p.Stages[i]
		}
	}
	return nil
}

// HasSource 判断是否已包含某个来源。
func (p *Printer) HasSource(s Source) bool {
	for _, x := range p.Sources {
		if x == s {
			return true
		}
	}
	return false
}

// AddSource 追加来源（去重）。
func (p *Printer) AddSource(s Source) {
	if !p.HasSource(s) {
		p.Sources = append(p.Sources, s)
	}
}
