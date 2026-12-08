// Package agentproto 定义主机客户端（printerbridge agent）与服务器之间的上报协议
// （见 docs/phase2-design.md 第 4 阶段）。服务器和客户端共用这些类型与校验规则。
package agentproto

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// 协议常量
const (
	// ProtocolVersion 随每个请求放在 HeaderProtocol 中；不一致时服务器拒绝请求。
	ProtocolVersion = "1"
	HeaderProtocol  = "X-PB-Agent-Protocol"
	// AuthScheme：Authorization: PBAgent <agent_id>:<agent_key>（与 API 令牌的 Bearer 区分）
	AuthScheme = "PBAgent"

	MaxReportBytes  = 256 << 10 // 单个上报请求体上限
	MaxQueues       = 256       // 单次上报的队列数上限
	MaxSupplies     = 64        // 每个队列的耗材数上限
	MaxReasons      = 32
	MaxGapSpan      = 100000 // 单个空缺记录最多覆盖的序号数
	NonceTTL        = 30 * time.Second
	MaxHistoryAge   = time.Hour // 补传的历史数据最长保留时间
	MinInterval     = 30 * time.Second
	DefaultInterval = time.Minute
	MaxInterval     = time.Hour
	// FreshFactor：数据年龄不超过 FreshFactor × 上报间隔才参与健康判断和告警
	FreshFactor = 2
)

// 队列状态
const (
	StatusIdle     = "idle"
	StatusPrinting = "printing"
	StatusStopped  = "stopped"
	StatusOffline  = "offline" // 本机报告打印机脱机（如 USB 线拔出）
	StatusUnknown  = "unknown"
)

// Supply 是一种耗材的读数（来自本机 CUPS 的 marker-* 属性）。
type Supply struct {
	Name     string `json:"name"`
	Color    string `json:"color,omitempty"`
	Type     string `json:"type,omitempty"`
	Level    int    `json:"level"`
	Capacity int    `json:"capacity,omitempty"`
	Unit     string `json:"unit,omitempty"`
}

// ReasonsIncomplete 放在 Queue.Reasons 中，表示这次没有完整读到状态原因（读不到这个属性，或者
// 太多被截断时丢了与故障有关的原因）。服务器据此不把“没有报告卡纸”当作卡纸已解除，也不显示它。
const ReasonsIncomplete = "printerbridge-reasons-incomplete"

// Queue 是一个本机打印队列的一次观测。
type Queue struct {
	Key         string   `json:"local_queue_key"`
	DisplayName string   `json:"display_name,omitempty"`
	Driver      string   `json:"driver,omitempty"`
	IEEE1284ID  string   `json:"ieee1284_id,omitempty"`
	Status      string   `json:"status"`
	Reasons     []string `json:"reasons,omitempty"`
	Supplies    []Supply `json:"supplies,omitempty"`
	// SuppliesComplete：完整读到了这个队列的耗材清单（只有这时“耗材没出现”才算数）
	SuppliesComplete bool `json:"supplies_complete,omitempty"`
	// CapturedMonoMS 是采集时客户端进程的单调时钟读数（毫秒，自 boot_id 对应的进程启动起）
	CapturedMonoMS int64 `json:"captured_mono_ms"`
	// ObservedAt 是采集时客户端的系统时间（只在年龄未知时参考，并且会被服务器限制在合理范围内）
	ObservedAt time.Time `json:"observed_at"`
}

// Content 是一次上报不可变的内容。重发时内容不变，服务器按它的哈希去重。
type Content struct {
	Seq    uint64 `json:"seq"`
	BootID string `json:"boot_id"`
	// InventoryComplete：完整列出了本机的全部队列（只有这时“队列没出现”才算数）
	InventoryComplete bool `json:"inventory_complete"`
	// CapturedMonoMS 是列出队列清单时的单调时钟读数（与 Queue.CapturedMonoMS 同一时钟）
	CapturedMonoMS int64   `json:"captured_mono_ms"`
	Queues         []Queue `json:"queues"`
}

// Report 是一次上报请求：内容 + 每次发送时重新生成的信封（nonce、年龄）。
type Report struct {
	Content
	Nonce string `json:"nonce,omitempty"`
	// AgeMS 是各队列观测在发送时的年龄（按队列键）；没有的队列视为年龄未知
	AgeMS map[string]int64 `json:"age_ms,omitempty"`
	// InventoryAgeMS 是队列清单在发送时的年龄；为空表示未知（此时“队列没出现”不作为移除依据）
	InventoryAgeMS *int64 `json:"inventory_age_ms,omitempty"`
}

// Gap 声明一段不再上报的序号 [From, To]。
type Gap struct {
	From uint64 `json:"from"`
	To   uint64 `json:"to"`
}

// History 是补传的历史数据（不参与实时序号，只写入历史）。
type History struct {
	Seq    uint64           `json:"seq"`
	BootID string           `json:"boot_id"`
	Queues []Queue          `json:"queues"`
	AgeMS  map[string]int64 `json:"age_ms,omitempty"`
}

// EnrollRequest 是注册请求。
type EnrollRequest struct {
	Code     string `json:"code"`
	Hostname string `json:"hostname,omitempty"`
	OS       string `json:"os,omitempty"`
	Version  string `json:"version,omitempty"`
}

// EnrollResponse 是注册结果。AgentKey 只返回这一次。
type EnrollResponse struct {
	AgentID   string `json:"agent_id"`
	AgentKey  string `json:"agent_key"`
	IntervalS int    `json:"interval_s"`
}

// StateResponse 是 GET /agent/v1/state 的结果。
type StateResponse struct {
	AgentID   string `json:"agent_id"`
	LastSeq   uint64 `json:"last_seq"`
	IntervalS int    `json:"interval_s"`
}

// NonceResponse 是 POST /agent/v1/nonce 的结果。
type NonceResponse struct {
	Nonce string `json:"nonce"`
	TTLS  int    `json:"ttl_s"`
}

// AckResponse 是上报、空缺和历史请求成功时的结果。
type AckResponse struct {
	Status  string `json:"status"` // ok / duplicate
	LastSeq uint64 `json:"last_seq,omitempty"`
	// Fresh / HistoryOnly：本次上报中参与健康判断的队列数和只记入历史的队列数
	Fresh       int `json:"fresh,omitempty"`
	HistoryOnly int `json:"history_only,omitempty"`
	// Ignored：服务器上这个客户端的队列记录已达上限，没有加入的新队列数
	Ignored int `json:"ignored,omitempty"`
}

// 错误代码
const (
	CodeOutOfOrder = "out_of_order" // 序号不连续：从 Expected 继续
	CodeConflict   = "conflict"     // 这个序号已用其他内容提交：内容改为补传历史，从 Expected 继续
	CodeAuth       = "unauthorized" // 密钥无效或已吊销：需要重新注册
	CodeRateLimit  = "rate_limited"
	CodeProtocol   = "protocol"
	CodeInvalid    = "invalid"
)

// ErrorResponse 是失败时的结果。
type ErrorResponse struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Expected uint64 `json:"expected,omitempty"`
}

// Hash 返回内容的规范哈希（不含信封字段）。
func (c *Content) Hash() string {
	b, _ := json.Marshal(c)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// 字段长度上限（字节）
const (
	maxKey     = 128
	maxName    = 256
	maxDevID   = 1024
	maxReason  = 128
	maxSupName = 128
	maxShort   = 32
	maxBootID  = 64
)

// ValidKey 判断队列键是否合法：1-128 字节的有效 UTF-8，不含控制字符。
func ValidKey(k string) bool {
	return k != "" && len(k) <= maxKey && cleanText(k)
}

func cleanText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func checkText(field, s string, n int) error {
	if len(s) > n || !cleanText(s) {
		return fmt.Errorf("%s 过长或含有控制字符", field)
	}
	return nil
}

// ValidBootID 判断 boot_id 是否合法：1-64 个字母、数字或连字符。
func ValidBootID(s string) bool {
	if s == "" || len(s) > maxBootID {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '-') {
			return false
		}
	}
	return true
}

// ValidateQueues 校验队列列表（上报和补传共用）。
func ValidateQueues(qs []Queue, ages map[string]int64) error {
	if len(qs) > MaxQueues {
		return fmt.Errorf("队列数超过 %d", MaxQueues)
	}
	seen := make(map[string]bool, len(qs))
	for i := range qs {
		q := &qs[i]
		if !ValidKey(q.Key) {
			return fmt.Errorf("第 %d 个队列的 local_queue_key 无效", i+1)
		}
		if seen[q.Key] {
			return fmt.Errorf("队列 %q 重复", q.Key)
		}
		seen[q.Key] = true
		for _, f := range []struct {
			name, v string
			n       int
		}{{"display_name", q.DisplayName, maxName}, {"driver", q.Driver, maxName}, {"ieee1284_id", q.IEEE1284ID, maxDevID}} {
			if err := checkText(f.name, f.v, f.n); err != nil {
				return err
			}
		}
		switch q.Status {
		case StatusIdle, StatusPrinting, StatusStopped, StatusOffline, StatusUnknown:
		default:
			return fmt.Errorf("队列 %q 的状态 %q 无效", q.Key, q.Status)
		}
		if len(q.Reasons) > MaxReasons {
			return fmt.Errorf("队列 %q 的状态原因过多", q.Key)
		}
		for _, r := range q.Reasons {
			if err := checkText("reasons", r, maxReason); err != nil {
				return err
			}
		}
		if len(q.Supplies) > MaxSupplies {
			return fmt.Errorf("队列 %q 的耗材过多", q.Key)
		}
		for _, s := range q.Supplies {
			if err := checkText("supplies.name", s.Name, maxSupName); err != nil {
				return err
			}
			for _, v := range []string{s.Color, s.Type, s.Unit} {
				if err := checkText("supplies", v, maxShort); err != nil {
					return err
				}
			}
			if !ValidLevel(s.Level) || !ValidLevel(s.Capacity) {
				return fmt.Errorf("队列 %q 的耗材余量超出范围", q.Key)
			}
		}
		if q.CapturedMonoMS < 0 {
			return fmt.Errorf("队列 %q 的采集时间无效", q.Key)
		}
		if q.ObservedAt.IsZero() {
			return fmt.Errorf("队列 %q 缺少 observed_at", q.Key)
		}
	}
	for k, v := range ages {
		if !seen[k] {
			return fmt.Errorf("age_ms 中的队列 %q 不在上报中", k)
		}
		if v < 0 {
			return fmt.Errorf("队列 %q 的 age_ms 无效", k)
		}
	}
	return nil
}

// Validate 校验一次上报。
func (r *Report) Validate() error {
	if r.Seq == 0 || r.Seq == ^uint64(0) {
		return errors.New("seq 无效（序号用尽时需要重新注册）")
	}
	if !ValidBootID(r.BootID) {
		return errors.New("boot_id 无效")
	}
	if len(r.Nonce) > 128 {
		return errors.New("nonce 过长")
	}
	if r.CapturedMonoMS < 0 || r.InventoryAgeMS != nil && *r.InventoryAgeMS < 0 {
		return errors.New("采集时间无效")
	}
	return ValidateQueues(r.Queues, r.AgeMS)
}

// Validate 校验一次补传。
func (h *History) Validate() error {
	if h.Seq == 0 || h.Seq == ^uint64(0) {
		return errors.New("seq 无效")
	}
	if !ValidBootID(h.BootID) {
		return errors.New("boot_id 无效")
	}
	return ValidateQueues(h.Queues, h.AgeMS)
}

// ParseAuth 解析 Authorization 头，返回 agent_id 和密钥。
func ParseAuth(h string) (id, key string, ok bool) {
	rest, ok := strings.CutPrefix(h, AuthScheme+" ")
	if !ok {
		return "", "", false
	}
	id, key, ok = strings.Cut(strings.TrimSpace(rest), ":")
	if !ok || id == "" || key == "" || len(id) > 64 || len(key) > 128 {
		return "", "", false
	}
	return id, key, true
}

// SerialFrom1284 从 IEEE 1284 设备 ID 中取出序列号（SN / SERN / SERIALNUMBER）。
func SerialFrom1284(id string) string {
	for _, part := range strings.Split(id, ";") {
		k, v, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(k)) {
		case "SN", "SERN", "SERIALNUMBER":
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// ModelFrom1284 从 IEEE 1284 设备 ID 中取出“厂商 型号”。
func ModelFrom1284(id string) (mfg, mdl string) {
	for _, part := range strings.Split(id, ";") {
		k, v, ok := strings.Cut(part, ":")
		if !ok {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(k)) {
		case "MFG", "MANUFACTURER":
			mfg = strings.TrimSpace(v)
		case "MDL", "MODEL":
			mdl = strings.TrimSpace(v)
		}
	}
	return mfg, mdl
}

// ValidLevel 判断耗材余量或容量是否在协议允许的范围内（-3 到 1<<30；负数是 Printer-MIB 的特殊值）。
func ValidLevel(v int) bool { return v >= -3 && v <= 1<<30 }

// levelUnknown 与 model.LevelUnknown 相同（这里不依赖 model 包）。
const levelUnknown = -2

// ClampLevel 把超出范围的余量或容量换成“未知”。客户端上报前使用：
// 某个驱动返回的异常值不能让整份上报被服务器拒绝。
func ClampLevel(v int) int {
	if !ValidLevel(v) {
		return levelUnknown
	}
	return v
}
