package server

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"
	"unicode"

	bolt "go.etcd.io/bbolt"
)

// 凭据与绑定（见 docs/phase2-design.md 第 1 阶段）。
//
// 凭据（Credential）保存访问设备所需的账号和密钥，密钥字段用主密钥加密（AAD "cred/<id>/<字段>"），
// 接口只返回 has_<字段> 标记，从不返回解密后的值。
// 绑定（Binding）决定某台打印机的某种协议使用哪个凭据：
// 指定打印机 → 最长前缀匹配的网段 → 显式启用的默认绑定；deny 绑定阻止继承。

// 凭据类型
const (
	CredSNMPv2c   = "snmp_v2c"   // SNMP v1/v2c community
	CredSNMPv3    = "snmp_v3"    // SNMPv3 用户
	CredHTTPBasic = "http_basic" // 打印机网页（EWS）账号
	CredIPPBasic  = "ipp_basic"  // IPP/CUPS 队列账号
)

// 绑定协议
const (
	ProtoSNMP = "snmp"
	ProtoIPP  = "ipp"
	ProtoEWS  = "ews"
)

// 绑定范围
const (
	SelPrinter = "printer"
	SelCIDR    = "cidr"
	SelDefault = "default"
)

// Credential 是一个凭据。Sealed 中是加密后的密钥字段。
type Credential struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
	// snmp_v2c：SNMP 版本（1 或 2c）；PublicRead 表示这是公开的只读 community（如 public），
	// 不视为机密：发送前不要求先确认设备身份，可用于匿名身份核对
	SNMPVersion string `json:"snmp_version,omitempty"`
	PublicRead  bool   `json:"public_read,omitempty"`
	// snmp_v3 / http_basic / ipp_basic：用户名；snmp_v3：认证与加密协议
	Username  string            `json:"username,omitempty"`
	AuthProto string            `json:"auth_proto,omitempty"`
	PrivProto string            `json:"priv_proto,omitempty"`
	Sealed    map[string]string `json:"sealed,omitempty"`
	Enabled   bool              `json:"enabled"`
	Revision  uint64            `json:"revision"`
	CreatedAt time.Time         `json:"created_at"`
	UpdatedAt time.Time         `json:"updated_at"`
}

// Binding 是一条凭据绑定。
type Binding struct {
	ID        string `json:"id"`
	Protocol  string `json:"protocol"`
	Selector  string `json:"selector"`
	PrinterID string `json:"printer_id,omitempty"`
	CIDR      string `json:"cidr,omitempty"`
	// Vendor 只能缩小绑定的适用范围（设备报告的品牌只能让绑定“不适用”，不能让它适用于范围外的设备）
	Vendor       string    `json:"vendor,omitempty"`
	CredentialID string    `json:"credential_id,omitempty"`
	Deny         bool      `json:"deny,omitempty"` // 明确不使用任何凭据，并阻止继承更宽的绑定
	Enabled      bool      `json:"enabled"`
	Revision     uint64    `json:"revision"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// AuditEntry 是一条审计记录（不含任何密钥值）。
type AuditEntry struct {
	ID     string    `json:"id"`
	At     time.Time `json:"at"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	Target string    `json:"target,omitempty"`
	Detail string    `json:"detail,omitempty"`
}

// MaxAudit 是保留的审计记录条数。
const MaxAudit = 2000

// secretFields 返回某类凭据的密钥字段。
func secretFields(kind string) []string {
	switch kind {
	case CredSNMPv2c:
		return []string{"community"}
	case CredSNMPv3:
		return []string{"auth_pass", "priv_pass"}
	case CredHTTPBasic, CredIPPBasic:
		return []string{"password"}
	}
	return nil
}

func credAAD(id, field string) string { return "cred/" + id + "/" + field }

// protoKinds 返回某种协议可以使用的凭据类型。
func protoKinds(proto string) []string {
	switch proto {
	case ProtoSNMP:
		return []string{CredSNMPv2c, CredSNMPv3}
	case ProtoIPP:
		return []string{CredIPPBasic}
	case ProtoEWS:
		return []string{CredHTTPBasic}
	}
	return nil
}

func kindProto(kind string) string {
	switch kind {
	case CredSNMPv2c, CredSNMPv3:
		return ProtoSNMP
	case CredIPPBasic:
		return ProtoIPP
	case CredHTTPBasic:
		return ProtoEWS
	}
	return ""
}

// AccountKey 是失败锁定的账号键：协议 + 小写用户名，与保存它的凭据记录无关。
// v1/v2c 没有用户名，统一为 "snmp:community"（不做失败锁定）。
func (c *Credential) AccountKey() string {
	switch c.Kind {
	case CredSNMPv2c:
		return "snmp:community"
	case CredSNMPv3:
		return "snmp:" + strings.ToLower(c.Username)
	case CredIPPBasic:
		return "ipp:" + strings.ToLower(c.Username)
	case CredHTTPBasic:
		return "ews:" + strings.ToLower(c.Username)
	}
	return c.Kind
}

// Lockable 表示这类凭据的认证失败可以被明确识别，因而参与失败锁定。
// v2c（错误的 community 与超时无法区分）和不认证的 SNMPv3（没有密码可试错）不计失败锁定，
// 它们的成功也不清除计数（只有认证成功才清除）。
func (c *Credential) Lockable() bool {
	return c.Kind != CredSNMPv2c && !(c.Kind == CredSNMPv3 && c.AuthProto == "")
}

// NeedsIdentity 表示发送这个凭据前必须先确认设备身份（公开只读 community 不需要）。
func (c *Credential) NeedsIdentity() bool { return !(c.Kind == CredSNMPv2c && c.PublicRead) }

func validText(s string, max int) bool {
	if len(s) > max {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// validateCredential 检查非敏感字段（密钥字段由调用方按操作处理后再用 checkSecrets 检查）。
func validateCredential(c *Credential) error {
	c.Name = strings.TrimSpace(c.Name)
	if c.Name == "" || !validText(c.Name, 64) {
		return badRequest("name", "请填写名称（最多 64 个字符）")
	}
	c.Username = strings.TrimSpace(c.Username)
	if !validText(c.Username, 64) || strings.ContainsAny(c.Username, " :") && c.Kind != CredSNMPv3 {
		return badRequest("username", "用户名无效")
	}
	switch c.Kind {
	case CredSNMPv2c:
		switch c.SNMPVersion {
		case "1", "2c":
		case "":
			c.SNMPVersion = "2c"
		default:
			return badRequest("snmp_version", "SNMP 版本只能是 1 或 2c")
		}
		c.Username, c.AuthProto, c.PrivProto = "", "", ""
	case CredSNMPv3:
		c.SNMPVersion, c.PublicRead = "", false
		if c.Username == "" {
			return badRequest("username", "SNMPv3 需要填写用户名")
		}
		c.AuthProto, c.PrivProto = strings.ToUpper(c.AuthProto), strings.ToUpper(c.PrivProto)
		switch c.AuthProto {
		case "", "MD5", "SHA", "SHA224", "SHA256", "SHA384", "SHA512":
		default:
			return badRequest("auth_proto", "不支持的认证协议")
		}
		switch c.PrivProto {
		case "", "DES", "AES", "AES192", "AES256":
		default:
			return badRequest("priv_proto", "不支持的加密协议")
		}
		if c.PrivProto != "" && c.AuthProto == "" {
			return badRequest("priv_proto", "启用加密前必须先启用认证")
		}
	case CredHTTPBasic, CredIPPBasic:
		c.SNMPVersion, c.PublicRead, c.AuthProto, c.PrivProto = "", false, "", ""
		if c.Username == "" {
			return badRequest("username", "请填写用户名")
		}
	default:
		return badRequest("kind", "凭据类型应为 snmp_v2c、snmp_v3、http_basic 或 ipp_basic")
	}
	return nil
}

// checkSecrets 检查必填的密钥字段都已设置。
func checkSecrets(c *Credential) error {
	has := func(f string) bool { return c.Sealed[f] != "" }
	switch c.Kind {
	case CredSNMPv2c:
		if !has("community") {
			return badRequest("community", "请填写 community")
		}
	case CredSNMPv3:
		if c.AuthProto != "" && !has("auth_pass") {
			return badRequest("auth_pass", "请填写认证密码")
		}
		if c.AuthProto == "" && has("auth_pass") {
			return badRequest("auth_pass", "未启用认证时不能保存认证密码")
		}
		if c.PrivProto != "" && !has("priv_pass") {
			return badRequest("priv_pass", "请填写加密密码")
		}
		if c.PrivProto == "" && has("priv_pass") {
			return badRequest("priv_pass", "未启用加密时不能保存加密密码")
		}
	case CredHTTPBasic, CredIPPBasic:
		if !has("password") {
			return badRequest("password", "请填写密码")
		}
	}
	return nil
}

// SecretOp 是对一个密钥字段的修改：keep 保持不变，replace 替换为 value，clear 清除。
type SecretOp struct {
	Op    string `json:"op"`
	Value string `json:"value,omitempty"`
}

// applySecretOps 按操作更新密钥字段。只接受该类凭据的字段。
func (a *App) applySecretOps(c *Credential, ops map[string]SecretOp) error {
	allowed := map[string]bool{}
	for _, f := range secretFields(c.Kind) {
		allowed[f] = true
	}
	if c.Sealed == nil {
		c.Sealed = map[string]string{}
	}
	for f, op := range ops {
		if !allowed[f] {
			return badRequest(f, "这类凭据没有字段 %s", f)
		}
		switch op.Op {
		case "", "keep":
			if op.Value != "" {
				return badRequest(f, "keep 操作不能带值")
			}
		case "clear":
			delete(c.Sealed, f)
		case "replace":
			if op.Value == "" || len(op.Value) > 256 {
				return badRequest(f, "请填写 1-256 个字符")
			}
			if (f == "auth_pass" || f == "priv_pass") && len(op.Value) < 8 {
				return badRequest(f, "SNMPv3 密码至少 8 个字符")
			}
			enc, err := a.sec.Seal(op.Value, credAAD(c.ID, f))
			if err != nil {
				return err
			}
			c.Sealed[f] = enc
		default:
			return badRequest(f, "操作应为 keep、replace 或 clear")
		}
	}
	// 去掉该类凭据不再使用的字段（类型不可修改，这里只是防御）
	for f := range c.Sealed {
		if !allowed[f] {
			delete(c.Sealed, f)
		}
	}
	return nil
}

// openSecret 解密一个密钥字段。
func (a *App) openSecret(c *Credential, field string) (string, error) {
	return a.sec.Open(c.Sealed[field], credAAD(c.ID, field))
}

// validateBinding 检查绑定并规范化网段。
func validateBinding(tx *bolt.Tx, b *Binding) error {
	switch b.Protocol {
	case ProtoSNMP, ProtoIPP, ProtoEWS:
	default:
		return badRequest("protocol", "协议应为 snmp、ipp 或 ews")
	}
	b.Vendor = strings.TrimSpace(b.Vendor)
	if !validText(b.Vendor, 64) {
		return badRequest("vendor", "品牌过滤无效")
	}
	switch b.Selector {
	case SelPrinter:
		b.CIDR = ""
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, b.PrinterID, &p); err != nil || p.Archived {
			return badRequest("printer_id", "找不到该打印机")
		}
	case SelCIDR:
		b.PrinterID = ""
		pr, err := netip.ParsePrefix(strings.TrimSpace(b.CIDR))
		if err != nil {
			return badRequest("cidr", "网段格式应为 192.168.1.0/24")
		}
		b.CIDR = pr.Masked().String()
	case SelDefault:
		b.PrinterID, b.CIDR = "", ""
	default:
		return badRequest("selector", "范围应为 printer、cidr 或 default")
	}
	if b.Deny {
		b.CredentialID = ""
	} else {
		var c Credential
		if err := getJSON(tx, bCreds, b.CredentialID, &c); err != nil {
			return badRequest("credential_id", "找不到该凭据")
		}
		ok := false
		for _, k := range protoKinds(b.Protocol) {
			ok = ok || c.Kind == k
		}
		if !ok {
			return badRequest("credential_id", "凭据类型与协议不符")
		}
	}
	// 同一协议、同一范围只能有一条绑定（不论品牌过滤），避免设备通过报告的品牌在两个凭据之间选择
	all, err := listJSON[Binding](tx, bBindings)
	if err != nil {
		return err
	}
	for _, o := range all {
		if o.ID != b.ID && o.Protocol == b.Protocol && o.selectorKey() == b.selectorKey() {
			return &apiError{Status: 409, Code: "duplicate", Message: "同一协议在这个范围内已有一条绑定，请修改那一条", Field: "selector"}
		}
	}
	return nil
}

func (b *Binding) selectorKey() string {
	switch b.Selector {
	case SelPrinter:
		return "printer:" + b.PrinterID
	case SelCIDR:
		return "cidr:" + b.CIDR
	}
	return "default"
}

// ---- 全局绑定版本 ----

var keyBindingsRev = []byte("bindings_rev")

func bindingsRev(tx *bolt.Tx) uint64 {
	if v := tx.Bucket(bMeta).Get(keyBindingsRev); len(v) == 8 {
		return binary.BigEndian.Uint64(v)
	}
	return 0
}

func bumpBindingsRev(tx *bolt.Tx) error {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], bindingsRev(tx)+1)
	return tx.Bucket(bMeta).Put(keyBindingsRev, b[:])
}

// ---- 解析 ----

// Resolution 是某台打印机（或扫描中的某个地址）某种协议的凭据解析结果。
type Resolution struct {
	Binding     *Binding
	Cred        *Credential // nil：没有可用凭据（无绑定、deny 或凭据已停用）
	Reason      string      // Cred 为 nil 时的原因
	BindingsRev uint64
}

// resolveCred 按“指定打印机 → 最长前缀网段 → 默认”的顺序解析凭据。
// rec 为 nil（扫描中的地址）时不使用指定打印机的绑定。找到的绑定是 deny、或其凭据已停用时，
// 不回退到更宽的绑定。
func resolveCred(tx *bolt.Tx, proto string, rec *PrinterRecord, ip netip.Addr) (Resolution, error) {
	res := Resolution{BindingsRev: bindingsRev(tx)}
	all, err := listJSON[Binding](tx, bBindings)
	if err != nil {
		return res, err
	}
	vendor := ""
	if rec != nil && rec.Latest != nil {
		vendor = rec.Latest.Vendor
	}
	applies := func(b *Binding) bool {
		if !b.Enabled || b.Protocol != proto {
			return false
		}
		return b.Vendor == "" || (vendor != "" && strings.EqualFold(b.Vendor, vendor))
	}
	var best *Binding
	bestBits := -1
	for i := range all {
		b := &all[i]
		if !applies(b) {
			continue
		}
		switch b.Selector {
		case SelPrinter:
			if rec != nil && b.PrinterID == rec.ID {
				best, bestBits = b, 1<<10
			}
		case SelCIDR:
			pr, err := netip.ParsePrefix(b.CIDR)
			if err == nil && ip.IsValid() && pr.Contains(ip.Unmap()) && pr.Bits() > bestBits && bestBits < 1<<10 {
				best, bestBits = b, pr.Bits()
			}
		case SelDefault:
			if best == nil {
				best = b
			}
		}
	}
	if best == nil {
		res.Reason = "没有适用的凭据绑定"
		return res, nil
	}
	res.Binding = best
	if best.Deny {
		res.Reason = "绑定设置为不使用凭据"
		return res, nil
	}
	var c Credential
	if err := getJSON(tx, bCreds, best.CredentialID, &c); err != nil {
		if errors.Is(err, ErrNotFound) {
			res.Reason = "绑定的凭据不存在"
			return res, nil
		}
		return res, err
	}
	if !c.Enabled {
		res.Reason = "绑定的凭据已停用"
		return res, nil
	}
	res.Cred = &c
	return res, nil
}

// ---- 审计 ----

func addAudit(tx *bolt.Tx, at time.Time, actor, action, target, detail string) error {
	e := AuditEntry{ID: newID("au"), At: at, Actor: actor, Action: action, Target: target, Detail: truncate(detail, 500)}
	b := tx.Bucket(bAudit)
	k := timeKey(at, e.ID)
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := b.Put(k, raw); err != nil {
		return err
	}
	// 只保留最近 MaxAudit 条（逐条计数：Stats() 不包含本事务中尚未提交的写入）
	n := 0
	_ = b.ForEach(func(_, _ []byte) error { n++; return nil })
	if n > MaxAudit {
		c := b.Cursor()
		extra := n - MaxAudit
		// 每删一条重新取最早的一条（删除后用 Next() 会跳过相邻的记录）
		for k, _ := c.First(); k != nil && extra > 0; k, _ = c.First() {
			if err := c.Delete(); err != nil {
				return err
			}
			extra--
		}
	}
	return nil
}

func actorOf(p *principal) string {
	if p != nil && p.user != nil {
		return p.user.Username
	}
	if p != nil && p.api != nil {
		return "API 令牌：" + p.api.Name
	}
	return "system"
}

func credDetail(c *Credential) string {
	return fmt.Sprintf("%s（%s）", c.Name, c.Kind)
}
