// Package server 实现 printerbridge serve：网页界面、REST API、定时扫描与轮询、
// 耗材历史、告警规则和通知。设备读取完全复用 discovery / collector 包。
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/discovery"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// DeviceIO 是对现有采集函数的封装，测试时可替换为假实现。
type DeviceIO interface {
	Scan(context.Context, discovery.Options) ([]*model.Printer, error)
	Collect(context.Context, string, collector.Options) (*model.Printer, error)
	CollectQueue(context.Context, collector.Queue, collector.Options) (*model.Printer, error)
}

// LiveDeviceIO 调用真实的网络采集。
type LiveDeviceIO struct{}

func (LiveDeviceIO) Scan(ctx context.Context, o discovery.Options) ([]*model.Printer, error) {
	return discovery.Scan(ctx, o)
}

func (LiveDeviceIO) Collect(ctx context.Context, ip string, o collector.Options) (*model.Printer, error) {
	return collector.Collect(ctx, ip, o)
}

func (LiveDeviceIO) CollectQueue(ctx context.Context, q collector.Queue, o collector.Options) (*model.Printer, error) {
	return collector.CollectQueue(ctx, q, o)
}

// Duration 在 JSON / YAML 中以 "15m"、"24h" 形式保存。
type Duration time.Duration

func (d Duration) D() time.Duration { return time.Duration(d) }

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("时长应为字符串，如 \"15m\"")
	}
	return d.parse(s)
}

func (d *Duration) UnmarshalText(b []byte) error { return d.parse(string(b)) }

func (d *Duration) parse(s string) error {
	if s == "" {
		*d = 0
		return nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("无法识别的时长 %q（示例：30s、15m、24h）", s)
	}
	*d = Duration(v)
	return nil
}

// 设备可达性
const (
	ReachUnknown     = "unknown"
	ReachReachable   = "reachable"
	ReachUnreachable = "unreachable"
)

// 数据质量
const (
	QualityComplete     = "complete"
	QualityPartial      = "partial"
	QualityDetectedOnly = "detected_only"
	QualityFailed       = "failed"
)

// OfflineAfter 是连续失败多少次后视为“无法连接”。
const OfflineAfter = 3

// SupplySlot 是一个耗材位置（如“黑色粉盒”），历史数据按它归档。
// 打印机不提供耗材的稳定 ID，这里按名称、类型、颜色匹配，见 inventory.go。
type SupplySlot struct {
	ID          string `json:"id"`
	RawName     string `json:"raw_name"`
	Name        string `json:"name"`
	Type        string `json:"type,omitempty"`
	Color       string `json:"color,omitempty"`
	Unit        string `json:"unit,omitempty"`
	Generation  int    `json:"generation"`   // 每检测到一次更换加一
	LastPercent int    `json:"last_percent"` // -1 表示未知
	Present     bool   `json:"present"`      // 最近一次采集中是否出现
	Missing     int    `json:"missing"`      // 连续多少次“完整读取了所属清单”的采集中没有出现
	// Scope 是这个耗材位置所属的耗材清单（如 SNMP 耗材表、IPP marker 列表），
	// 只有这份清单被完整读取时，没出现才计入 Missing。旧数据为空。
	Scope string `json:"scope,omitempty"`
	// ValueSource / ValueAt：最近一次有效余量的来源和时间。数值过期后不再参与告警。
	ValueSource string    `json:"value_source,omitempty"`
	ValueAt     time.Time `json:"value_at,omitzero"`
	Expired     bool      `json:"expired,omitempty"` // 已按过期处理（避免重复处理）
}

// PrinterRecord 是一台被管理的打印机。ID 随机生成，不以 IP 作主键。
type PrinterRecord struct {
	ID string `json:"id"`
	// Address 是 Endpoint.Key()：网络打印机为 IP，共享队列为 ipp:// 地址。用于查重和显示。
	Address        string         `json:"address"`
	Endpoint       Endpoint       `json:"endpoint"`
	DisplayName    string         `json:"display_name,omitempty"`
	Group          string         `json:"group,omitempty"`
	Enabled        bool           `json:"enabled"`  // false 时不轮询
	Archived       bool           `json:"archived"` // 已移除：不显示、扫描也不再加入
	Latest         *model.Printer `json:"latest,omitempty"`
	Slots          []SupplySlot   `json:"slots,omitempty"`
	LastAttemptAt  time.Time      `json:"last_attempt_at"`
	LastSuccessAt  time.Time      `json:"last_success_at"`
	Reachability   string         `json:"reachability"`
	DataQuality    string         `json:"data_quality"`
	FailureCount   int            `json:"failure_count"`
	LastError      string         `json:"last_error,omitempty"`
	IdentityReview bool           `json:"identity_review"` // 同一 IP 上出现了序列号不同的设备
	PendingSerial  string         `json:"pending_serial,omitempty"`
	ReviewID       string         `json:"review_id,omitempty"` // 每次进入待确认时新生成；确认请求必须带上它
	Serial         string         `json:"serial,omitempty"`    // 已确认的序列号；某次没读到序列号时保留，只在管理员确认换机时清除
	CreatedAt      time.Time      `json:"created_at"`
	Revision       uint64         `json:"revision"`
	// InsecureAuth 不为 nil 表示管理员允许经明文 HTTP 向这个共享队列发送账号（记录是谁、何时允许的）
	InsecureAuth *InsecureAuth `json:"insecure_auth,omitempty"`
	// Pending：客户端上报后自动加入、等待管理员批准的队列（批准前不告警）
	Pending bool `json:"pending,omitempty"`
	// AgentFreshAt：客户端队列最后一次收到新鲜观测的时间（包括报告脱机的观测；判断超时和待批准过期用）
	AgentFreshAt time.Time `json:"agent_fresh_at,omitempty"`
}

// InsecureAuth 记录允许明文发送账号的管理员和时间。
type InsecureAuth struct {
	By string    `json:"by"`
	At time.Time `json:"at"`
}

// Name 返回界面上显示的名称。
func (p *PrinterRecord) Name() string {
	if p.DisplayName != "" {
		return p.DisplayName
	}
	if p.Latest != nil {
		if p.Latest.Model != "" {
			return p.Latest.Model
		}
		if p.Latest.Hostname != "" {
			return p.Latest.Hostname
		}
	}
	return p.Address
}

// HistoryPoint 是某个耗材位置的一次读数。
type HistoryPoint struct {
	T          time.Time `json:"t"`
	Percent    int       `json:"percent"` // -1 未知
	Level      int       `json:"level"`
	Capacity   int       `json:"capacity,omitempty"`
	Generation int       `json:"generation"`
}

// ScanTarget 是一个定时扫描的网段配置。
type ScanTarget struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	CIDRs     []string  `json:"cidrs"`
	Every     Duration  `json:"every"` // 0 表示只手动扫描
	Enabled   bool      `json:"enabled"`
	NextDueAt time.Time `json:"next_due_at"`
	LastJobID string    `json:"last_job_id,omitempty"`
	Revision  uint64    `json:"revision"`
}

// 任务类型与状态
const (
	JobScan        = "scan"
	JobPoll        = "poll"
	JobChannelTest = "channel_test"

	JobQueued      = "queued"
	JobRunning     = "running"
	JobSucceeded   = "succeeded"
	JobPartial     = "partial"
	JobFailed      = "failed"
	JobCancelled   = "cancelled"
	JobInterrupted = "interrupted"
)

// Job 是一次扫描、轮询或通知测试。网络任务同一时间只运行一个。
type Job struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind"`
	Trigger    string    `json:"trigger"` // manual / schedule
	Key        string    `json:"key"`     // 去重键：同一个键同时只排队或运行一个
	TargetID   string    `json:"target_id,omitempty"`
	PrinterIDs []string  `json:"printer_ids,omitempty"`
	ChannelID  string    `json:"channel_id,omitempty"`
	State      string    `json:"state"`
	CreatedAt  time.Time `json:"created_at"`
	StartedAt  time.Time `json:"started_at,omitzero"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
	Done       int       `json:"done"`
	Total      int       `json:"total"`
	Phase      string    `json:"phase,omitempty"`
	Found      int       `json:"found"`
	Failed     int       `json:"failed"`
	Message    string    `json:"message,omitempty"`
}

// 告警规则类型
const (
	RuleSupplyLow = "supply_low"
	RuleOffline   = "offline"
	RuleFault     = "fault" // 设备故障：卡纸、缺纸、机盖打开等
)

// Rule 是一条告警规则。
type Rule struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Kind        string   `json:"kind"`
	Enabled     bool     `json:"enabled"`
	Threshold   int      `json:"threshold"`    // supply_low：余量 <= 该值视为不足
	Clear       int      `json:"clear"`        // supply_low：余量 >= 该值视为恢复
	ForSamples  int      `json:"for_samples"`  // 连续多少次满足条件才告警
	RepeatEvery Duration `json:"repeat_every"` // 持续告警时的提醒间隔；0 不重复
	Recovery    bool     `json:"recovery"`     // 恢复时是否通知
	ChannelIDs  []string `json:"channel_ids"`
	// Groups 限定规则适用的打印机分组（与打印机的“分组”完全相同才匹配）；为空表示所有打印机。
	// 多条规则可以同时匹配一台打印机，各自独立告警和通知。
	Groups []string `json:"groups,omitempty"`
	// Faults 是 fault 规则关注的故障代码（model.AllFaults 的子集）；为空表示全部。
	Faults   []string `json:"faults,omitempty"`
	Revision uint64   `json:"revision"`
}

// WatchesFault 判断 fault 规则是否关注这种故障。
func (r Rule) WatchesFault(code string) bool {
	return len(r.Faults) == 0 || slices.Contains(r.Faults, code)
}

// AppliesTo 判断规则是否适用于这台打印机。
func (r Rule) AppliesTo(rec *PrinterRecord) bool {
	if len(r.Groups) == 0 {
		return true
	}
	for _, g := range r.Groups {
		if g == rec.Group {
			return true
		}
	}
	return false
}

// 告警状态
const (
	AlertNormal  = "normal"
	AlertPending = "pending"
	AlertFiring  = "firing"
)

// AlertState 是某条规则对某台打印机（或某个耗材）的持久状态。
type AlertState struct {
	Key          string    `json:"key"` // rule/printer/subject
	RuleID       string    `json:"rule_id"`
	PrinterID    string    `json:"printer_id"`
	Subject      string    `json:"subject"` // 耗材位置 ID；离线规则为空
	SubjectName  string    `json:"subject_name,omitempty"`
	State        string    `json:"state"`
	EpisodeID    string    `json:"episode_id,omitempty"`
	FirstBadAt   time.Time `json:"first_bad_at,omitzero"`
	FiredAt      time.Time `json:"fired_at,omitzero"`
	Bad          int       `json:"bad"`
	Good         int       `json:"good"`
	NextRepeatAt time.Time `json:"next_repeat_at,omitzero"`
	Value        int       `json:"value"` // 最近的余量（离线规则为连续失败次数）
	UpdatedAt    time.Time `json:"updated_at"`

	// 人工处理（只对本次告警有效，告警结束时自动清除）：
	// 已确认的告警不再提醒；暂停期间不提醒，到期后按原来的提醒间隔继续。恢复通知不受影响。
	AckedAt     time.Time `json:"acked_at,omitzero"`
	AckedBy     string    `json:"acked_by,omitempty"`
	AckNote     string    `json:"ack_note,omitempty"`
	SnoozeUntil time.Time `json:"snooze_until,omitzero"`
	SnoozedBy   string    `json:"snoozed_by,omitempty"`

	// 抖动抑制：FlapWindow 内告警超过 maxFlaps 次后，新的告警和恢复不再发通知（界面照常显示），
	// 直到安静满一个 FlapWindow。
	FlapStart time.Time `json:"flap_start,omitzero"`
	FlapCount int       `json:"flap_count,omitempty"`
	Flapping  bool      `json:"flapping,omitempty"` // 本次告警因抖动没有发通知

	// Evidence 是故障规则最近一次读到故障时完整读到设备状态的来源：这些来源都再次读到、且没有报告这种故障时才算解除
	Evidence []string `json:"evidence,omitempty"`

	// Unsent 是本次告警的告警通知没有发出（维护时段、发送失败等）的渠道：恢复时这些渠道也不发恢复通知。
	// 之后该渠道收到过本次告警的提醒，就从这里移除。
	Unsent []string `json:"unsent,omitempty"`
}

// clearHandling 清除确认和暂停（告警结束时调用）。
func (s *AlertState) clearHandling() {
	s.AckedAt, s.AckedBy, s.AckNote, s.SnoozeUntil, s.SnoozedBy = time.Time{}, "", "", time.Time{}, ""
	s.Unsent = nil
}

// remindersMuted 判断此时是否不发提醒。
func (s *AlertState) remindersMuted(now time.Time) bool {
	return !s.AckedAt.IsZero() || now.Before(s.SnoozeUntil)
}

// 告警事件类型
const (
	EventFiring    = "firing"
	EventReminder  = "reminder"
	EventRecovered = "recovered"
	EventTest      = "test"
)

// AlertEvent 是一次告警、提醒或恢复，不可修改。
type AlertEvent struct {
	ID          string    `json:"id"`
	EpisodeID   string    `json:"episode_id"`
	Kind        string    `json:"kind"`
	RuleID      string    `json:"rule_id"`
	RuleKind    string    `json:"rule_kind"`
	PrinterID   string    `json:"printer_id"`
	PrinterIP   string    `json:"printer_ip"`
	PrinterName string    `json:"printer_name"`
	Subject     string    `json:"subject,omitempty"`
	SubjectName string    `json:"subject_name,omitempty"`
	Value       int       `json:"value"`
	Message     string    `json:"message"`
	FiredAt     time.Time `json:"fired_at,omitzero"`
	At          time.Time `json:"at"`
}

// 通知渠道类型（创建后不能修改）
const (
	ChannelWebhook  = "webhook"  // 通用 Webhook（JSON + 可选 HMAC 签名头）
	ChannelWeCom    = "wecom"    // 企业微信群机器人
	ChannelDingTalk = "dingtalk" // 钉钉群机器人（可选“加签”）
	ChannelFeishu   = "feishu"   // 飞书群机器人（可选“签名校验”）
)

// Channel 是一个通知渠道。
type Channel struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Enabled  bool   `json:"enabled"`
	URLEnc   string `json:"url_enc,omitempty"`    // 加密保存（URL 里常含密钥）
	URLHint  string `json:"url_hint,omitempty"`   // 仅显示 scheme://host，便于识别
	SecretEn string `json:"secret_enc,omitempty"` // 签名密钥（通用 Webhook 的 HMAC 密钥、钉钉/飞书的加签密钥），加密保存
	Revision uint64 `json:"revision"`

	// 最近一次“发送测试”的结果（不是配置，修改时不改变 Revision）
	LastTestAt  time.Time `json:"last_test_at,omitzero"`
	LastTestOK  bool      `json:"last_test_ok,omitempty"`
	LastTestErr string    `json:"last_test_error,omitempty"`
	LastTestRev uint64    `json:"last_test_rev,omitempty"` // 测试时渠道的 Revision

	// 当前配置（地址、签名密钥）下最近一次发送成功、失败的时间（测试和真实通知都算；改地址或密钥后清除）
	LastOKAt   time.Time `json:"last_ok_at,omitzero"`
	LastFailAt time.Time `json:"last_fail_at,omitzero"`
}

// 投递状态
const (
	DeliveryPending   = "pending"
	DeliverySent      = "sent"
	DeliveryFailed    = "failed"
	DeliveryCancelled = "cancelled"
)

// Delivery 是一条待发送或已发送的通知（发件箱），保证“至少一次”送达。
type Delivery struct {
	ID        string    `json:"id"`
	EventID   string    `json:"event_id"`
	EpisodeID string    `json:"episode_id"`
	EventKind string    `json:"event_kind"`
	RuleID    string    `json:"rule_id,omitempty"` // 旧记录没有这个字段
	ChannelID string    `json:"channel_id"`
	State     string    `json:"state"`
	Attempts  int       `json:"attempts"`
	NextAt    time.Time `json:"next_at"`
	CreatedAt time.Time `json:"created_at"`
	SentAt    time.Time `json:"sent_at,omitzero"`
	LastError string    `json:"last_error,omitempty"`
}

// Settings 是界面上可修改的运行设置。
type Settings struct {
	SNMPVersion   string       `json:"snmp_version"`
	CommunityEnc  string       `json:"community_enc,omitempty"`
	V3User        string       `json:"v3_user,omitempty"`
	V3Auth        string       `json:"v3_auth,omitempty"`
	V3AuthPassEnc string       `json:"v3_auth_pass_enc,omitempty"`
	V3Priv        string       `json:"v3_priv,omitempty"`
	V3PrivPassEnc string       `json:"v3_priv_pass_enc,omitempty"`
	PollEvery     Duration     `json:"poll_every"`
	NextPollAt    time.Time    `json:"next_poll_at"`
	RetentionDays int          `json:"retention_days"`
	Egress        EgressPolicy `json:"egress"` // 通用 Webhook 的发送策略
	Revision      uint64       `json:"revision"`
}

// User 是管理员账号。第一版只有一个管理员。
type User struct {
	ID        string    `json:"id"`
	Username  string    `json:"username"`
	Hash      []byte    `json:"hash"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"created_at"`
}

// Session 是登录会话；按令牌的 SHA-256 保存，不保存令牌本身。
type Session struct {
	UserID    string    `json:"user_id"`
	CSRF      string    `json:"csrf"`
	CreatedAt time.Time `json:"created_at"`
	LastSeen  time.Time `json:"last_seen"`
}

// 令牌权限
const (
	ScopeRead    = "read"
	ScopeOperate = "operate"
)

// APIToken 供脚本和其他系统调用 API。只保存密钥的哈希。
type APIToken struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Scope      string    `json:"scope"`
	SecretHash []byte    `json:"secret_hash"`
	CreatedAt  time.Time `json:"created_at"`
	LastUsedAt time.Time `json:"last_used_at,omitzero"`
	ExpiresAt  time.Time `json:"expires_at,omitzero"`   // 零值：不过期
	Replaces   string    `json:"replaces,omitempty"`    // 由哪个令牌更换而来
	ReplacedBy string    `json:"replaced_by,omitempty"` // 已更换为哪个令牌（旧令牌在过渡期结束后失效）
}
