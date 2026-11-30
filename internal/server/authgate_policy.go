package server

import (
	"errors"
	"net/netip"
	"time"

	bolt "go.etcd.io/bbolt"
)

// 认证闸门的策略判断：一次提交能否发送凭据、依据哪个策略版本。只读事务中调用，不获取锁（见 authgate.go）。

// scanDevicePrefx 是扫描到、尚未加入清单的地址所用的设备 ID 前缀。
const scanDevicePrefx = "scan:"

// ---- 提交 ----

// subReq 描述一次凭据使用。
type subReq struct {
	Proto     string
	PrinterID string     // 轮询、测试：打印机 ID；扫描为空
	IP        netip.Addr // 扫描：地址（按网段解析，不使用指定打印机的绑定，不做身份确认）
	CredID    string     // 测试按钮：直接指定凭据
	// PublicProbe：用公开只读 community 匿名读取序列号（身份探测）。闸门每次都核对该凭据仍是
	// 已启用的公开只读 v1/v2c community，否则拒绝
	PublicProbe bool
	Probe       idProbe
}

// policyFP 记录一次提交依据的策略版本；任何一项变化，提交即被取消，结果作废。
type policyFP struct {
	Protocol    string `json:"protocol"`
	PrinterID   string `json:"printer_id,omitempty"`
	Explicit    bool   `json:"explicit,omitempty"` // 测试按钮：直接指定凭据，不经过绑定
	BindingID   string `json:"binding_id,omitempty"`
	BindingsRev uint64 `json:"bindings_rev"`
	CredID      string `json:"cred_id"`
	CredRev     uint64 `json:"cred_rev"`
	IdentityRev uint64 `json:"identity_rev"`
	ReviewID    string `json:"review_id,omitempty"`
	EnginePin   string `json:"engine_pin,omitempty"`
	// IPP 队列账号：经 HTTPS 发送时为信任设置的 origin 和版本；经明文 HTTP 发送时 InsecureAuth 为 true
	TrustOrigin  string `json:"trust_origin,omitempty"`
	TrustRev     uint64 `json:"trust_rev,omitempty"`
	InsecureAuth bool   `json:"insecure_auth,omitempty"`
}

// gateBlock 表示这次不能发送凭据。Action 非空时需要记录状态（进入身份待确认、记录待批准的引擎 ID）。
type gateBlock struct {
	Code   string
	Msg    string
	Action string // "review"、"engine"
	Value  string
}

func (b *gateBlock) Error() string { return b.Msg }

// ErrSuperseded 表示策略在提交开始前变化。
var ErrSuperseded = errors.New("凭据设置已变化，本次未发送")

// rawDevice 返回提交所属的设备 ID：轮询、测试为打印机 ID；扫描到已在清单中的地址时用该打印机的 ID
// （与轮询共用失败锁定），否则为 scan:<地址>（加入清单时并入新记录，见 Ingest）。
func rawDevice(tx *bolt.Tx, r subReq) string {
	if r.PrinterID != "" {
		return r.PrinterID
	}
	if v := tx.Bucket(bAddr).Get([]byte(r.IP.String())); v != nil {
		var p PrinterRecord
		if getJSON(tx, bPrinters, string(v), &p) == nil && !p.Archived {
			return p.ID
		}
	}
	return scanDevicePrefx + r.IP.String()
}

// checkSubmission 在 P.RLock 与只读事务中解析凭据并做全部检查，返回凭据、策略版本和设备规范 ID。
func (a *App) checkSubmission(tx *bolt.Tx, req subReq, now time.Time) (*Credential, policyFP, string, error) {
	fp := policyFP{Protocol: req.Proto, PrinterID: req.PrinterID}
	var rec *PrinterRecord
	ip := req.IP
	if req.PrinterID != "" {
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, req.PrinterID, &p); err != nil || p.Archived {
			return nil, fp, "", &gateBlock{Code: "gone", Msg: "打印机已移除"}
		}
		rec = &p
		if a, err := netip.ParseAddr(endpointOf(rec).IP); err == nil {
			ip = a
		}
	}
	var cred *Credential
	if req.CredID != "" {
		var c Credential
		if err := getJSON(tx, bCreds, req.CredID, &c); err != nil {
			return nil, fp, "", err
		}
		if kindProto(c.Kind) != req.Proto {
			return nil, fp, "", badRequest("credential_id", "凭据类型与协议不符")
		}
		cred, fp.Explicit = &c, true
	} else {
		res, err := resolveCred(tx, req.Proto, rec, ip)
		if err != nil {
			return nil, fp, "", err
		}
		fp.BindingsRev = res.BindingsRev
		if res.Binding != nil {
			fp.BindingID = res.Binding.ID
		}
		if res.Cred == nil {
			return nil, fp, "", &gateBlock{Code: "no_credential", Msg: res.Reason}
		}
		cred = res.Cred
	}
	if !cred.Enabled && !fp.Explicit {
		return nil, fp, "", &gateBlock{Code: "no_credential", Msg: "凭据已停用"}
	}
	if req.PublicProbe && !(cred.Kind == CredSNMPv2c && cred.PublicRead && cred.Enabled) {
		return nil, fp, "", &gateBlock{Code: "probe_ineligible", Msg: "身份探测只能使用已启用的公开只读 community"}
	}
	fp.CredID, fp.CredRev = cred.ID, cred.Revision
	dev := canonDevice(tx, rawDevice(tx, req))
	if cred.Lockable() {
		if blk := lockoutBlock(tx, dev, cred.AccountKey(), now); blk != nil {
			return nil, fp, "", blk
		}
	}
	if rec == nil && cred.NeedsIdentity() {
		// 扫描发现的新地址还没有经过身份确认，也没有固定的引擎 ID
		return nil, fp, "", &gateBlock{Code: "scan_unapproved",
			Msg: "新发现的设备只使用公开只读 community；加入清单并确认身份后才会使用其他凭据"}
	}
	if rec != nil {
		ai, err := getAuthIdentity(tx, rec.ID)
		if err != nil {
			return nil, fp, "", err
		}
		fp.IdentityRev, fp.ReviewID = ai.Revision, rec.ReviewID
		cryptoID := false
		if cred.Kind == CredIPPBasic {
			var blk *gateBlock
			if cryptoID, blk = ippTransportCheck(tx, rec, &fp); blk != nil {
				return nil, fp, "", blk
			}
		}
		if cred.NeedsIdentity() {
			pin, blk := evalIdentity(rec, ai, cred, req.Probe, cryptoID)
			if blk != nil {
				return nil, fp, "", blk
			}
			fp.EnginePin = pin
		}
	}
	return cred, fp, dev, nil
}

// fpValid 判断策略版本是否仍然有效（只读事务中调用）。
func fpValid(tx *bolt.Tx, fp policyFP) bool {
	var c Credential
	if err := getJSON(tx, bCreds, fp.CredID, &c); err != nil || c.Revision != fp.CredRev {
		return false
	}
	if !fp.Explicit {
		if !c.Enabled || bindingsRev(tx) != fp.BindingsRev {
			return false
		}
	}
	if fp.PrinterID != "" {
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, fp.PrinterID, &p); err != nil || p.Archived || p.ReviewID != fp.ReviewID {
			return false
		}
		ai, err := getAuthIdentity(tx, fp.PrinterID)
		if err != nil || ai.Revision != fp.IdentityRev {
			return false
		}
		if fp.InsecureAuth && p.InsecureAuth == nil {
			return false
		}
	}
	if fp.TrustOrigin != "" {
		var tr TrustRecord
		if err := getJSON(tx, bTrust, trustKey(fp.PrinterID, fp.TrustOrigin), &tr); err != nil || tr.Revision != fp.TrustRev {
			return false
		}
	}
	return true
}

// ippTransportCheck 决定 IPP 队列账号能否发送、经由什么连接（见 docs/phase2-design.md §0.3、§0.4）：
//   - 只用于共享队列；
//   - HTTPS：该地址必须已设置信任方式（固定证书已批准、管理员 CA 或系统证书），连接本身可证明身份；
//   - 明文 HTTP：必须由管理员对这台打印机明确允许，且仍需确认设备身份。
func ippTransportCheck(tx *bolt.Tx, rec *PrinterRecord, fp *policyFP) (cryptoID bool, blk *gateBlock) {
	ep := endpointOf(rec)
	if ep.Kind != EndpointIPPQueue {
		return false, &gateBlock{Code: "unsupported", Msg: "IPP 账号只用于共享打印队列"}
	}
	if ep.Scheme != "https" {
		if rec.InsecureAuth == nil {
			return false, &gateBlock{Code: "insecure_auth_required",
				Msg: "队列使用明文 HTTP，账号会以明文传输；管理员在打印机详情页允许后才会发送"}
		}
		fp.InsecureAuth = true
		return false, nil
	}
	origin := queueOrigin(ep).String()
	var tr TrustRecord
	if err := getJSON(tx, bTrust, trustKey(rec.ID, origin), &tr); err != nil {
		return false, &gateBlock{Code: "tls_untrusted", Msg: "尚未看到队列的证书，请先完成一次匿名读取"}
	}
	switch {
	case tr.Mode == TrustPinned && tr.PinSPKI != "", tr.Mode == TrustCA, tr.Mode == TrustSystem:
	default:
		return false, &gateBlock{Code: "tls_untrusted", Msg: "队列的证书尚未批准，请在打印机详情页核对后批准，或设置信任方式"}
	}
	fp.TrustOrigin, fp.TrustRev = origin, tr.Revision
	return true, nil
}
