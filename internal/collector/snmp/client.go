package snmp

import (
	"context"
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/gosnmp/gosnmp"
)

// Config 是 SNMP 连接参数。
type Config struct {
	Version   string // "1"、"2c"、"3"
	Community string
	Port      uint16
	Timeout   time.Duration
	Retries   int

	// SNMPv3
	User         string
	AuthProtocol string // MD5、SHA、SHA256、SHA512 或空
	AuthPass     string
	PrivProtocol string // DES、AES、AES256 或空
	PrivPass     string
	// EngineID 是管理员批准（固定）的 SNMPv3 引擎 ID（十六进制）。非空时不做引擎发现，
	// 且只要连接的引擎 ID 变成别的值，就拒绝再发出任何报文（不会把凭据发给别的设备）。
	EngineID string
	// ContextName 是 SNMPv3 上下文名称，打印机通常为空（模拟器按它选择数据文件）。
	ContextName string
}

// DefaultConfig 返回 v2c/public 的默认配置。
func DefaultConfig() Config {
	return Config{Version: "2c", Community: "public", Port: 161, Timeout: 2 * time.Second, Retries: 1}
}

// MaxWalkRows 限制单次遍历返回的行数，防止异常或恶意设备无限返回数据。
const MaxWalkRows = 20000

// MaxValueBytes 是保留的单个字符串值的最大字节数（Printer-MIB 的文本最长 255 字节，留出余量）；
// MaxWalkBytes 是一次遍历保留的字符串总字节数。异常或恶意的设备不能让一次采集占用大量内存。
const (
	MaxValueBytes = 1024
	MaxWalkBytes  = 4 << 20
)

// ErrTooManyRows 表示遍历超过了 MaxWalkRows 或 MaxWalkBytes。
var ErrTooManyRows = errors.New("返回的数据行数超过上限")

// Client 封装一个到单台设备的 SNMP 会话。
type Client struct {
	g    *gosnmp.GoSNMP
	v3   *v3Conn
	stop func() bool
}

// Dial 建立到 target 的 SNMP 会话（UDP 无连接，这里只是初始化 socket）。
// ctx 取消时会立即关闭 socket，正在等待的读写随之返回。
func Dial(ctx context.Context, target string, c Config) (*Client, error) {
	if c.Version == "3" {
		// 每个带账号的请求都是一次凭据提交：不让 gosnmp 自动重发（重发的报文在设备上会各计一次失败，
		// 却只经过一次认证闸门）。超时就让本次采集失败，下次轮询再试。
		c.Retries = 0
	}
	g := &gosnmp.GoSNMP{
		Context:            ctx,
		Target:             target,
		Port:               c.Port,
		Community:          c.Community,
		Timeout:            c.Timeout,
		Retries:            c.Retries,
		MaxOids:            gosnmp.MaxOids,
		MaxRepetitions:     20,
		ExponentialTimeout: false,
	}
	if g.Port == 0 {
		g.Port = 161
	}
	switch c.Version {
	case "1":
		g.Version = gosnmp.Version1
	case "", "2c", "2":
		g.Version = gosnmp.Version2c
	case "3":
		g.Version = gosnmp.Version3
		g.SecurityModel = gosnmp.UserSecurityModel
		usm := &gosnmp.UsmSecurityParameters{UserName: c.User}
		flags := gosnmp.NoAuthNoPriv
		if c.AuthProtocol != "" {
			p, err := authProto(c.AuthProtocol)
			if err != nil {
				return nil, err
			}
			usm.AuthenticationProtocol, usm.AuthenticationPassphrase = p, c.AuthPass
			flags = gosnmp.AuthNoPriv
		}
		if c.PrivProtocol != "" {
			p, err := privProto(c.PrivProtocol)
			if err != nil {
				return nil, err
			}
			usm.PrivacyProtocol, usm.PrivacyPassphrase = p, c.PrivPass
			flags = gosnmp.AuthPriv
		}
		if c.EngineID != "" {
			// 先不带凭据做引擎发现：引擎 ID 与批准的不一致时，一个带凭据的报文都不发
			raw, err := hex.DecodeString(c.EngineID)
			if err != nil || len(raw) < 5 || len(raw) > 32 {
				return nil, fmt.Errorf("固定的 SNMPv3 引擎 ID 无效")
			}
			id, boots, etime, err := discoverEngine(ctx, target, g.Port, c.Timeout)
			if err != nil {
				return nil, err
			}
			if id != string(raw) {
				return nil, ErrEngineChanged
			}
			usm.AuthoritativeEngineID, usm.AuthoritativeEngineBoots, usm.AuthoritativeEngineTime = id, boots, etime
			g.ContextEngineID = id // gosnmp 自己发现引擎时也会这样设置
			// 没有经过 gosnmp 自己的引擎发现时，需要手动按引擎 ID 计算本地化密钥，否则无法校验响应
			if flags != gosnmp.NoAuthNoPriv {
				if err := usm.InitSecurityKeys(); err != nil {
					return nil, err
				}
			}
		}
		g.MsgFlags = flags
		g.SecurityParameters = usm
		g.ContextName = c.ContextName
	default:
		return nil, fmt.Errorf("不支持的 SNMP 版本：%q", c.Version)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := g.Connect(); err != nil {
		return nil, err
	}
	var vc *v3Conn
	if usm, ok := g.SecurityParameters.(*gosnmp.UsmSecurityParameters); ok && c.Version == "3" {
		vc = &v3Conn{Conn: g.Conn, usm: usm}
		if c.EngineID != "" {
			vc.want = usm.AuthoritativeEngineID
		}
		g.Conn = vc
	}
	conn := g.Conn
	return &Client{g: g, v3: vc, stop: context.AfterFunc(ctx, func() { _ = conn.Close() })}, nil
}

// ErrEngineChanged 表示 SNMPv3 引擎 ID 与批准的不一致，已停止发送。
var ErrEngineChanged = errors.New("SNMPv3 引擎 ID 与批准的不一致，已停止发送凭据")

// v3Conn 包装 SNMPv3 连接：
//   - 发送前检查引擎 ID：gosnmp 收到别的引擎发来的报告时会自动改用新的引擎 ID 并重发，
//     want 非空时阻止这种情况（发送都在调用方的协程里进行，读取字段不会与写入并发）；
//   - 记录收到的未认证报告（usmStatsWrongDigests 等）：引擎 ID 已知时 gosnmp 只会报
//     “报文未通过认证”，无法区分密码错误，这里据此识别明确的认证失败。
type v3Conn struct {
	net.Conn
	usm    *gosnmp.UsmSecurityParameters
	want   string
	report string // 最近一次收到的认证失败类报告
}

func (e *v3Conn) Write(b []byte) (int, error) {
	if e.want != "" && e.usm.AuthoritativeEngineID != e.want {
		return 0, ErrEngineChanged
	}
	if e.report != "" {
		// 已收到认证失败报告：这个连接不再发送任何带账号的报文
		return 0, errAuthStopped
	}
	return e.Conn.Write(b)
}

var errAuthStopped = errors.New("SNMPv3 认证已失败，停止发送")

func (e *v3Conn) Read(b []byte) (int, error) {
	n, err := e.Conn.Read(b)
	if n > 0 {
		if r := authReport(b[:n]); r != "" {
			e.report = r
		}
	}
	return n, err
}

// 认证失败类报告的 OID。
var authReportOIDs = map[string]string{
	"1.3.6.1.6.3.15.1.1.3.0": "usmStatsUnknownUserNames",
	"1.3.6.1.6.3.15.1.1.5.0": "usmStatsWrongDigests",
	"1.3.6.1.6.3.15.1.1.6.0": "usmStatsDecryptionErrors",
}

// authReport 解析一个 SNMPv3 报文：是 Report PDU（无论是否带认证）且变量为用户名不存在、
// 摘要错误或解密失败计数器时，返回报告名称。加密的 scopedPDU 无法查看，返回空。
// 不依赖 gosnmp 的错误值：gosnmp 在时间窗口、引擎重新发现等恢复流程中会把这些错误替换掉。
func authReport(pkt []byte) string {
	var msg struct {
		Version int
		Global  struct {
			ID    int64
			Max   int64
			Flags []byte
			Model int
		}
		SecParams []byte
		Scoped    asn1.RawValue
	}
	if _, err := asn1.Unmarshal(pkt, &msg); err != nil || msg.Version != 3 {
		return ""
	}
	if msg.Scoped.Class != asn1.ClassUniversal || msg.Scoped.Tag != asn1.TagSequence {
		return "" // 加密的 scopedPDU
	}
	var scoped struct {
		EngineID []byte
		Context  []byte
		PDU      asn1.RawValue
	}
	if _, err := asn1.Unmarshal(msg.Scoped.FullBytes, &scoped); err != nil {
		return ""
	}
	if scoped.PDU.Class != asn1.ClassContextSpecific || scoped.PDU.Tag != 8 { // Report-PDU
		return ""
	}
	var pdu struct {
		RequestID   int64
		ErrorStatus int
		ErrorIndex  int
		VarBinds    []struct {
			Name  asn1.ObjectIdentifier
			Value asn1.RawValue
		}
	}
	if _, err := asn1.UnmarshalWithParams(scoped.PDU.FullBytes, &pdu, "tag:8"); err != nil {
		return ""
	}
	for _, vb := range pdu.VarBinds {
		if name := authReportOIDs[vb.Name.String()]; name != "" {
			return name
		}
	}
	return ""
}

// AuthFailure 是明确的 SNMPv3 认证失败（代理报告用户名不存在、摘要错误或解密失败）。
type AuthFailure struct {
	Report string
	Err    error
}

func (e *AuthFailure) Error() string { return "SNMPv3 认证失败（" + e.Report + "）" }
func (e *AuthFailure) Unwrap() error { return e.Err }

// classify 把请求错误标记为明确的认证失败（若收到过认证失败类报告）。
// authFailed 表示这个连接已收到 SNMPv3 认证失败报告。
func (c *Client) authFailed() bool { return c.v3 != nil && c.v3.report != "" }

// classify 把错误归类为认证失败（收到未认证的 usmStats 报告，或 gosnmp 识别出的带认证的同类报告），
// 并记住它：之后这个连接不再发送任何请求（v3Conn.Write 拒绝）。
func (c *Client) classify(err error) error {
	if err == nil || c.v3 == nil {
		return err
	}
	if c.v3.report == "" {
		switch {
		case errors.Is(err, gosnmp.ErrWrongDigest):
			c.v3.report = "usmStatsWrongDigests"
		case errors.Is(err, gosnmp.ErrUnknownUsername):
			c.v3.report = "usmStatsUnknownUserNames"
		case errors.Is(err, gosnmp.ErrDecryption):
			c.v3.report = "usmStatsDecryptionErrors"
		default:
			return err
		}
	}
	return &AuthFailure{Report: c.v3.report, Err: err}
}

// IsAuthFailure 判断是否为明确的 SNMPv3 认证失败（摘要错误、用户不存在、解密失败）。
// 超时和网络错误不算。
func IsAuthFailure(err error) bool {
	var af *AuthFailure
	return errors.As(err, &af) || errors.Is(err, gosnmp.ErrWrongDigest) || errors.Is(err, gosnmp.ErrUnknownUsername) ||
		errors.Is(err, gosnmp.ErrDecryption)
}

// DiscoverEngineID 不使用任何凭据，读取 SNMPv3 代理的引擎 ID（十六进制）。
func DiscoverEngineID(ctx context.Context, target string, port uint16, timeout time.Duration) (string, error) {
	id, _, _, err := discoverEngine(ctx, target, port, timeout)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString([]byte(id)), nil
}

// discoverEngine 用不带凭据的报文读取引擎 ID、启动次数和时间。
func discoverEngine(ctx context.Context, target string, port uint16, timeout time.Duration) (string, uint32, uint32, error) {
	// gosnmp 要求用户名；这里用一个不存在的公开用户名，只为触发引擎发现，不携带任何凭据
	usm := &gosnmp.UsmSecurityParameters{UserName: "printerbridge-discovery"}
	g := &gosnmp.GoSNMP{
		Context: ctx, Target: target, Port: port, Timeout: timeout, Retries: 1,
		Version: gosnmp.Version3, SecurityModel: gosnmp.UserSecurityModel,
		MsgFlags: gosnmp.NoAuthNoPriv, SecurityParameters: usm, MaxOids: 1,
	}
	if g.Port == 0 {
		g.Port = 161
	}
	if err := g.Connect(); err != nil {
		return "", 0, 0, err
	}
	conn := g.Conn
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer func() { stop(); _ = conn.Close() }()
	_, err := g.Get([]string{OIDSysObjectID})
	if id := usm.AuthoritativeEngineID; len(id) >= 5 && len(id) <= 32 {
		return id, usm.AuthoritativeEngineBoots, usm.AuthoritativeEngineTime, nil
	}
	if err == nil {
		err = errors.New("没有返回引擎 ID")
	}
	return "", 0, 0, err
}

// Close 关闭会话。
func (c *Client) Close() {
	c.stop()
	_ = c.g.Conn.Close()
}

// Get 读取若干标量 OID，不存在的 OID 会被跳过。
// 代理返回错误状态（genErr、noAccess 等）时返回错误，该响应中的值不使用。
func (c *Client) Get(oids ...string) (Vars, error) {
	v := Vars{}
	var errs []error
	for start := 0; start < len(oids); start += gosnmp.MaxOids {
		end := min(start+gosnmp.MaxOids, len(oids))
		if err := c.getBatch(oids[start:end], v); err != nil {
			if isTransport(err) {
				return v, err // 超时、连接错误：后面的批次也会失败
			}
			errs = append(errs, err)
		}
	}
	return v, errors.Join(errs...)
}

// agentError 是 SNMP 代理在响应中返回的错误状态。
type agentError struct {
	status gosnmp.SNMPError
	index  uint8
	oid    string
}

func (e *agentError) Error() string {
	if e.oid != "" {
		return fmt.Sprintf("SNMP 代理返回错误 %s（%s）", e.status, e.oid)
	}
	return fmt.Sprintf("SNMP 代理返回错误 %s", e.status)
}

func isTransport(err error) bool {
	var ae *agentError
	return !errors.As(err, &ae)
}

func (c *Client) getBatch(oids []string, v Vars) error {
	pkt, err := c.g.Get(oids)
	if err != nil {
		return err
	}
	if pkt.Error == gosnmp.NoError {
		for _, pdu := range pkt.Variables {
			addPDU(v, pdu)
		}
		return nil
	}
	// SNMPv1 中一个 OID 不存在会让整批失败（noSuchName）：逐个重试，不存在的跳过，
	// 与 v2c 的 noSuchObject 行为一致
	if pkt.Error == gosnmp.NoSuchName {
		if len(oids) == 1 {
			return nil
		}
		var errs []error
		for _, oid := range oids {
			if err := c.getBatch([]string{oid}, v); err != nil {
				if isTransport(err) {
					return err
				}
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}
	ae := &agentError{status: pkt.Error, index: pkt.ErrorIndex}
	if i := int(pkt.ErrorIndex) - 1; i >= 0 && i < len(oids) {
		ae.oid = oids[i]
	}
	return ae
}

// Walk 遍历一个子树，结果合并进 v。
func (c *Client) Walk(root string, v Vars) error {
	return c.WalkTyped(root, v, nil)
}

// Types 记录 dump 时需要保留的原始类型（Counter、TimeTicks 等），供 WriteSnmprec 使用。
type Types map[string]string

// WalkTyped 与 Walk 相同，t 不为 nil 时同时记录 snmprec 类型标记。最多返回 MaxWalkRows 行。
//
// 自己实现遍历而不用 gosnmp 的 Walk/BulkWalk：后者在代理返回错误状态（genErr、noAccess 等）时
// 直接停止并返回 nil，会把“读了一半”误当成“读完了”。这里遇到错误状态会返回错误，
// 已读到的行保留，出错响应里的值不使用。
func (c *Client) WalkTyped(root string, v Vars, t Types) error {
	root = strings.TrimPrefix(root, ".")
	cur := root
	rows, size := 0, 0
	bulk := c.g.Version != gosnmp.Version1
	for {
		var (
			pkt *gosnmp.SnmpPacket
			err error
		)
		if bulk {
			pkt, err = c.g.GetBulk([]string{cur}, 0, c.g.MaxRepetitions)
		} else {
			pkt, err = c.g.GetNext([]string{cur})
		}
		if err != nil {
			return err
		}
		switch {
		case pkt.Error == gosnmp.NoError:
		case !bulk && pkt.Error == gosnmp.NoSuchName:
			return nil // SNMPv1 用 noSuchName 表示已到 MIB 末尾
		case bulk && pkt.Error == gosnmp.TooBig:
			bulk = false // 响应太大：这次遍历改用逐条 GETNEXT
			continue
		default:
			return &agentError{status: pkt.Error, oid: cur}
		}
		if len(pkt.Variables) == 0 {
			return nil
		}
		for _, pdu := range pkt.Variables {
			name := strings.TrimPrefix(pdu.Name, ".")
			switch pdu.Type {
			case gosnmp.EndOfMibView, gosnmp.NoSuchObject, gosnmp.NoSuchInstance:
				return nil
			}
			if !strings.HasPrefix(name, root+".") {
				return nil // 已离开这棵子树
			}
			if CompareOID(name, cur) <= 0 {
				return fmt.Errorf("SNMP 代理返回的 OID 没有递增（%s 之后是 %s）", cur, name)
			}
			rows++
			size += addPDU(v, pdu)
			if rows > MaxWalkRows || size > MaxWalkBytes {
				return ErrTooManyRows
			}
			if t != nil {
				if tag := snmprecTag(pdu.Type); tag != "" {
					t[name] = tag
				}
			}
			cur = name
		}
	}
}

func snmprecTag(t gosnmp.Asn1BER) string {
	switch t {
	case gosnmp.IPAddress:
		return "64"
	case gosnmp.Counter32:
		return "65"
	case gosnmp.Gauge32:
		return "66"
	case gosnmp.TimeTicks:
		return "67"
	case gosnmp.Counter64:
		return "70"
	}
	return ""
}

// addPDU 把一个值加入 v，返回保留的字节数（大约）。过长的字符串截断到 MaxValueBytes。
func addPDU(v Vars, pdu gosnmp.SnmpPDU) int {
	name := strings.TrimPrefix(pdu.Name, ".")
	switch pdu.Type {
	case gosnmp.NoSuchObject, gosnmp.NoSuchInstance, gosnmp.EndOfMibView, gosnmp.Null:
		return 0
	case gosnmp.OctetString, gosnmp.Opaque, gosnmp.BitString:
		if b, ok := pdu.Value.([]byte); ok {
			if len(b) > MaxValueBytes {
				b = b[:MaxValueBytes]
			}
			v[name] = append([]byte(nil), b...)
			return len(name) + len(b)
		}
	case gosnmp.ObjectIdentifier, gosnmp.IPAddress:
		if s, ok := pdu.Value.(string); ok {
			if len(s) > MaxValueBytes {
				s = s[:MaxValueBytes]
			}
			v[name] = strings.TrimPrefix(s, ".")
			return len(name) + len(s)
		}
	default:
		v[name] = gosnmp.ToBigInt(pdu.Value).Int64()
		return len(name) + 8
	}
	return 0
}

func authProto(s string) (gosnmp.SnmpV3AuthProtocol, error) {
	switch strings.ToUpper(s) {
	case "MD5":
		return gosnmp.MD5, nil
	case "SHA", "SHA1":
		return gosnmp.SHA, nil
	case "SHA224":
		return gosnmp.SHA224, nil
	case "SHA256":
		return gosnmp.SHA256, nil
	case "SHA384":
		return gosnmp.SHA384, nil
	case "SHA512":
		return gosnmp.SHA512, nil
	}
	return 0, fmt.Errorf("不支持的认证协议：%q", s)
}

func privProto(s string) (gosnmp.SnmpV3PrivProtocol, error) {
	switch strings.ToUpper(s) {
	case "DES":
		return gosnmp.DES, nil
	case "AES", "AES128":
		return gosnmp.AES, nil
	case "AES192":
		return gosnmp.AES192, nil
	case "AES256":
		return gosnmp.AES256, nil
	}
	return 0, fmt.Errorf("不支持的加密协议：%q", s)
}

// scalarOIDs 是采集时读取的标量（system 组）。
var scalarOIDs = []string{OIDSysDescr, OIDSysObjectID, OIDSysName, OIDSysLocation}

// tableRoots 是采集时遍历的表或列。打印机在 hrDeviceTable 中的索引不一定是 1，
// 所以这些列都整列读取，由 Parse 找出打印机所在的行。
var tableRoots = []string{
	OIDHrPrinterTable,
	OIDHrDeviceDescrCol, OIDHrDeviceStatusCol,
	OIDPrtGeneralSerialCol, OIDPrtMarkerLifeCountCol,
	OIDSuppliesTable, OIDColorantValue, OIDAlertDescription,
}

// Probe 快速判断目标是否是响应 SNMP 的打印机：读 sysDescr，再看 Printer-MIB 是否存在。
func Probe(ctx context.Context, target string, c Config) (Vars, bool, error) {
	cl, err := Dial(ctx, target, c)
	if err != nil {
		return nil, false, err
	}
	defer cl.Close()
	v, err := cl.Get(OIDSysDescr, OIDSysObjectID)
	if err != nil {
		return nil, false, cl.classify(err)
	}
	pkt, err := cl.g.GetNext([]string{OIDPrinterMIB})
	if err != nil {
		if err = cl.classify(err); cl.authFailed() {
			return v, false, err
		}
	}
	if err == nil && len(pkt.Variables) > 0 &&
		strings.HasPrefix(strings.TrimPrefix(pkt.Variables[0].Name, "."), OIDPrinterMIB+".") {
		return v, true, nil
	}
	return v, false, nil
}

// Collect 读取一台打印机的全部数据。某个表读取失败时继续读其他表，
// 返回已读到的数据和合并后的错误；调用方应在数据可用时照常使用。
func Collect(ctx context.Context, target string, c Config) (Vars, error) {
	cl, err := Dial(ctx, target, c)
	if err != nil {
		return nil, err
	}
	defer cl.Close()
	v, err := cl.Get(scalarOIDs...)
	if err != nil {
		return nil, cl.classify(err) // 连 system 组都读不到，视为不可达
	}
	var errs []error
	for _, root := range tableRoots {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		if err := cl.Walk(root, v); err != nil {
			errs = append(errs, cl.classify(fmt.Errorf("遍历 %s 失败：%w", root, err)))
			if cl.authFailed() {
				break // 认证失败后不再发送
			}
		}
	}
	return v, errors.Join(errs...)
}

// Dump 导出用于社区提交和模拟器的原始数据。
func Dump(ctx context.Context, target string, c Config) (Vars, Types, error) {
	cl, err := Dial(ctx, target, c)
	if err != nil {
		return nil, nil, err
	}
	defer cl.Close()
	v, t := Vars{}, Types{}
	var errs []error
	for _, root := range DumpRoots {
		if err := cl.WalkTyped(root, v, t); err != nil {
			errs = append(errs, cl.classify(fmt.Errorf("遍历 %s 失败：%w", root, err)))
			if cl.authFailed() {
				break // 认证失败后不再发送
			}
		}
	}
	return v, t, errors.Join(errs...)
}

// GetScalars 读取若干标量 OID（用于品牌规则中的厂商私有 OID）。
func GetScalars(ctx context.Context, target string, c Config, oids ...string) (Vars, error) {
	cl, err := Dial(ctx, target, c)
	if err != nil {
		return nil, err
	}
	defer cl.Close()
	v, err := cl.Get(oids...)
	return v, cl.classify(err)
}
