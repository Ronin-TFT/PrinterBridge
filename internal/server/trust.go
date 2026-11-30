package server

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/netpolicy"
)

// TLS 信任方式（见 docs/phase2-design.md §0.4），互斥：
const (
	TrustNone   = "none"   // 只做匿名读取，不发送任何凭据
	TrustPinned = "pinned" // 只接受管理员批准的证书公钥（不看证书链）
	TrustCA     = "ca"     // 证书链必须由管理员提供的 CA 签发，且证书里的主机名/IP 与地址一致
	TrustSystem = "system" // 系统根证书 + 主机名校验（仅限主机名地址）
)

// TrustRecord 是某台打印机某个 HTTPS 地址（origin）的证书信任设置。
type TrustRecord struct {
	PrinterID string `json:"printer_id"`
	Origin    string `json:"origin"` // https://主机:端口
	Mode      string `json:"mode"`
	PinSPKI   string `json:"pin_spki,omitempty"` // pinned：批准的证书公钥 SHA-256
	CAPEM     string `json:"ca_pem,omitempty"`   // ca：管理员提供的 CA 证书（PEM）
	// Revision 是信任设置的版本，每次修改加一；发送凭据前必须与当时读取的版本一致
	Revision uint64 `json:"revision"`
	// 待批准的证书：匿名访问时看到、尚未被批准的公钥。批准时必须带上看到它时的版本号
	PendingSPKI string    `json:"pending_spki,omitempty"`
	PendingAt   time.Time `json:"pending_at,omitzero"`
	PendingRev  uint64    `json:"pending_rev,omitempty"`
	LastSPKI    string    `json:"last_spki,omitempty"`
	LastSeenAt  time.Time `json:"last_seen_at,omitzero"`
}

func trustKey(printerID, origin string) string { return printerID + "\x00" + origin }

// recordTLSObservations 记录本次匿名访问时看到的证书公钥：
//   - 没有设置信任（none）时，新的公钥成为“待批准”；
//   - 已固定（pinned）但公钥变了：成为待批准的替换，在批准之前不会发送凭据（传输层只认已批准的公钥）；
//   - 与已批准的公钥一致：清除待批准。
func recordTLSObservations(tx *bolt.Tx, printerID string, stages []model.StageOutcome, now time.Time) error {
	for _, stage := range stages {
		for _, st := range stage.TLS {
			if err := recordTLSSeen(tx, printerID, st, now); err != nil {
				return err
			}
		}
	}
	return nil
}

func recordTLSSeen(tx *bolt.Tx, printerID string, st model.TLSSeen, now time.Time) error {
	if st.Origin == "" || st.SPKI == "" {
		return nil
	}
	key := trustKey(printerID, st.Origin)
	var tr TrustRecord
	if err := getJSON(tx, bTrust, key, &tr); errors.Is(err, ErrNotFound) {
		tr = TrustRecord{PrinterID: printerID, Origin: st.Origin, Mode: TrustNone, Revision: 1}
	} else if err != nil {
		return err
	}
	tr.LastSPKI, tr.LastSeenAt = st.SPKI, now
	switch {
	case tr.Mode == TrustPinned && st.SPKI == tr.PinSPKI:
		tr.PendingSPKI, tr.PendingAt, tr.PendingRev = "", time.Time{}, 0
	case (tr.Mode == TrustNone || tr.Mode == TrustPinned) && st.SPKI != tr.PendingSPKI:
		tr.PendingSPKI, tr.PendingAt, tr.PendingRev = st.SPKI, now, tr.Revision
	}
	return putJSON(tx, bTrust, key, tr)
}

// trustRecords 返回一台打印机的全部信任记录。
func trustRecords(tx *bolt.Tx, printerID string) ([]TrustRecord, error) {
	prefix := []byte(printerID + "\x00")
	var out []TrustRecord
	c := tx.Bucket(bTrust).Cursor()
	for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
		var tr TrustRecord
		if err := jsonUnmarshal(v, &tr); err != nil {
			return nil, err
		}
		out = append(out, tr)
	}
	return out, nil
}

// deleteTrust 删除一台打印机的全部信任记录（移除打印机时）。
func deleteTrust(tx *bolt.Tx, printerID string) error {
	recs, err := trustRecords(tx, printerID)
	if err != nil {
		return err
	}
	for _, tr := range recs {
		if err := del(tx, bTrust, trustKey(printerID, tr.Origin)); err != nil {
			return err
		}
	}
	return nil
}

// ---- 发送凭据用的传输层 ----

// authTransports 登记正在使用的、发送凭据用的传输层。信任设置变化时，
// 对应（打印机、origin）下所有旧版本的传输层被停用：不再发出新请求，并关闭空闲连接。
// 每次采集新建传输层（主机名每次采集重新解析一次），用完后注销。
type authTransports struct {
	mu   sync.Mutex
	live map[string]map[*retirableTransport]struct{}
	// minRev 记录每个（打印机、origin）当前有效的最低信任版本：低于它的传输层即使在停用之后
	// 才完成创建，登记时也会被拒绝。gone 记录已移除的打印机。
	minRev map[string]uint64
	gone   map[string]bool
}

type retirableTransport struct {
	mu      sync.Mutex
	retired bool
	rev     uint64
	tr      *http.Transport
}

// ErrTransportRetired 表示信任设置已变化，旧的传输层不能再使用。
var ErrTransportRetired = errors.New("证书信任设置已变化，请求已停止")

func (t *retirableTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.mu.Lock()
	retired := t.retired
	t.mu.Unlock()
	if retired {
		return nil, ErrTransportRetired
	}
	return t.tr.RoundTrip(r)
}

func (t *retirableTransport) retire() {
	t.mu.Lock()
	t.retired = true
	t.mu.Unlock()
	t.tr.CloseIdleConnections()
}

// client 按信任记录创建发送凭据用的 HTTP 客户端：经过目标地址策略（固定连接解析出的 IP、
// 限制跳转），TLS 按信任方式校验。返回的 release 必须在用完后调用。
//
// ip 是本次采集已解析并通过策略检查的地址，连接固定到它（不重新解析主机名）。
func (at *authTransports) client(tr TrustRecord, pol *netpolicy.Policy, ip netip.Addr, timeout time.Duration) (*http.Client, func(), error) {
	o, err := parseOrigin(tr.Origin)
	if err != nil {
		return nil, nil, err
	}
	cfg, err := authTLSConfig(tr, o)
	if err != nil {
		return nil, nil, err
	}
	sess, err := pol.PinnedSession(o, ip, timeout, &http.Transport{TLSClientConfig: cfg})
	if err != nil {
		return nil, nil, err
	}
	rt := &retirableTransport{rev: tr.Revision, tr: sess.Transport}
	key := trustKey(tr.PrinterID, tr.Origin)
	at.mu.Lock()
	// 创建期间（如解析主机名时）信任设置可能已经变化并完成了停用：旧版本不能再登记使用
	if at.gone[tr.PrinterID] || tr.Revision < at.minRev[key] {
		at.mu.Unlock()
		sess.Transport.CloseIdleConnections()
		return nil, nil, ErrTransportRetired
	}
	if at.live == nil {
		at.live = map[string]map[*retirableTransport]struct{}{}
	}
	if at.live[key] == nil {
		at.live[key] = map[*retirableTransport]struct{}{}
	}
	at.live[key][rt] = struct{}{}
	at.mu.Unlock()
	release := func() {
		at.mu.Lock()
		delete(at.live[key], rt)
		if len(at.live[key]) == 0 {
			delete(at.live, key)
		}
		at.mu.Unlock()
		rt.tr.CloseIdleConnections()
	}
	c := &http.Client{Timeout: timeout, Transport: rt, CheckRedirect: sess.Client.CheckRedirect}
	return c, release, nil
}

// retire 停用某个（打印机、origin）下信任版本低于 newRev 的传输层，并拒绝之后再登记这些旧版本。
// 调用前新的信任设置必须已经提交。
func (at *authTransports) retire(printerID, origin string, newRev uint64) {
	at.mu.Lock()
	defer at.mu.Unlock()
	key := trustKey(printerID, origin)
	if at.minRev == nil {
		at.minRev = map[string]uint64{}
	}
	at.minRev[key] = max(at.minRev[key], newRev)
	for t := range at.live[key] {
		if t.rev < newRev {
			t.retire()
			delete(at.live[key], t)
		}
	}
	if len(at.live[key]) == 0 {
		delete(at.live, key)
	}
}

// retirePrinter 停用一台打印机（移除时）的全部传输层，之后不再允许登记。
func (at *authTransports) retirePrinter(printerID string) {
	at.mu.Lock()
	defer at.mu.Unlock()
	if at.gone == nil {
		at.gone = map[string]bool{}
	}
	at.gone[printerID] = true
	for k, set := range at.live {
		pid, _, _ := strings.Cut(k, "\x00")
		if pid == printerID {
			for t := range set {
				t.retire()
			}
			delete(at.live, k)
		}
	}
}

func parseOrigin(s string) (netpolicy.Origin, error) {
	u, err := url.Parse(s)
	if err != nil {
		return netpolicy.Origin{}, err
	}
	return netpolicy.OriginOf(u)
}

// authTLSConfig 按信任方式生成发送凭据时使用的 TLS 配置：
//   - pinned：在 VerifyConnection 中比较叶子证书公钥，与证书链无关；完整握手和会话恢复都会执行；
//   - ca：只用管理员提供的 CA 校验证书链，并校验证书中的主机名/IP；
//   - system：系统根证书 + 主机名；
//   - none 或其他：拒绝（不发送凭据）。
//
// 不设置 ClientSessionCache，客户端不会恢复会话。
func authTLSConfig(tr TrustRecord, o netpolicy.Origin) (*tls.Config, error) {
	if o.Scheme != "https" {
		return nil, fmt.Errorf("只能通过 HTTPS 发送凭据")
	}
	switch tr.Mode {
	case TrustPinned:
		if tr.PinSPKI == "" {
			return nil, fmt.Errorf("尚未批准证书")
		}
		want, err := hex.DecodeString(tr.PinSPKI)
		if err != nil || len(want) != 32 {
			return nil, fmt.Errorf("批准的证书指纹无效")
		}
		return &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true, //nolint:gosec // 由 VerifyConnection 按固定公钥校验
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return errors.New("对方没有提供证书")
				}
				if ipp.SPKIHash(cs.PeerCertificates[0].RawSubjectPublicKeyInfo) != tr.PinSPKI {
					return errors.New("证书与已批准的不一致")
				}
				return nil
			},
		}, nil
	case TrustCA:
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(tr.CAPEM)) {
			return nil, fmt.Errorf("CA 证书无效")
		}
		host := o.Host
		return &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true, //nolint:gosec // 由 VerifyConnection 只用管理员 CA 校验
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return errors.New("对方没有提供证书")
				}
				inter := x509.NewCertPool()
				for _, c := range cs.PeerCertificates[1:] {
					inter.AddCert(c)
				}
				leaf := cs.PeerCertificates[0]
				if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: inter,
					KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
					return fmt.Errorf("证书不是由指定的 CA 签发：%w", err)
				}
				return leaf.VerifyHostname(host)
			},
		}, nil
	case TrustSystem:
		if _, err := netip.ParseAddr(o.Host); err == nil {
			return nil, fmt.Errorf("IP 地址不能使用系统证书校验，请改用固定证书或 CA")
		}
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: o.Host}, nil
	}
	return nil, fmt.Errorf("未设置证书信任，不能发送凭据")
}

// ---- 接口 ----

type trustView struct {
	Origin      string `json:"origin"`
	Mode        string `json:"mode"`
	PinSPKI     string `json:"pin_spki,omitempty"`
	HasCA       bool   `json:"has_ca"`
	Revision    uint64 `json:"revision"`
	PendingSPKI string `json:"pending_spki,omitempty"`
	PendingAt   string `json:"pending_at,omitempty"`
	PendingRev  uint64 `json:"pending_rev,omitempty"`
	LastSPKI    string `json:"last_spki,omitempty"`
	LastSeenAt  string `json:"last_seen_at,omitempty"`
}

func viewTrust(tr TrustRecord) trustView {
	v := trustView{Origin: tr.Origin, Mode: tr.Mode, PinSPKI: tr.PinSPKI, HasCA: tr.CAPEM != "", Revision: tr.Revision,
		PendingSPKI: tr.PendingSPKI, PendingRev: tr.PendingRev, LastSPKI: tr.LastSPKI}
	if !tr.PendingAt.IsZero() {
		v.PendingAt = tr.PendingAt.Format(time.RFC3339)
	}
	if !tr.LastSeenAt.IsZero() {
		v.LastSeenAt = tr.LastSeenAt.Format(time.RFC3339)
	}
	return v
}

func (a *App) hTrust(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	var out []trustView
	err := a.st.View(func(tx *bolt.Tx) error {
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, id, &p); err != nil {
			return err
		}
		if p.Archived {
			return ErrNotFound
		}
		recs, err := trustRecords(tx, id)
		for _, tr := range recs {
			out = append(out, viewTrust(tr))
		}
		return err
	})
	if err != nil {
		return err
	}
	if out == nil {
		out = []trustView{}
	}
	writeData(w, 200, out)
	return nil
}

// hApproveTrust 批准待批准的证书：请求必须带上界面上显示的公钥和版本号，
// 期间证书或设置有任何变化都返回 409，不会批准管理员没看到的证书。
func (a *App) hApproveTrust(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	var req struct {
		Origin     string `json:"origin"`
		SPKI       string `json:"spki"`
		PendingRev uint64 `json:"pending_rev"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	var out TrustRecord
	actor := actorOf(who(r))
	// 先合并失败锁定域，再启用认证；合并失败则不批准
	var pending bool
	_ = a.st.View(func(tx *bolt.Tx) error {
		var tr TrustRecord
		pending = getJSON(tx, bTrust, trustKey(id, req.Origin), &tr) == nil && tr.PendingSPKI != "" && tr.PendingSPKI == req.SPKI
		return nil
	})
	if !pending {
		return &apiError{Status: 409, Code: "stale", Message: "证书或设置已变化，请刷新后核对再批准"}
	}
	if err := a.linkIdentity(r.Context(), "spki:"+req.SPKI, id, actor); err != nil {
		return err
	}
	_, err := a.policyWrite(func(tx *bolt.Tx) error {
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, id, &p); err != nil {
			return err
		}
		if p.Archived {
			return ErrNotFound
		}
		key := trustKey(id, req.Origin)
		var tr TrustRecord
		if err := getJSON(tx, bTrust, key, &tr); err != nil {
			return err
		}
		if tr.PendingSPKI == "" || tr.PendingSPKI != req.SPKI || tr.PendingRev != req.PendingRev || tr.Revision != req.PendingRev {
			return &apiError{Status: 409, Code: "stale", Message: "证书或设置已变化，请刷新后核对再批准"}
		}
		tr.Mode, tr.PinSPKI, tr.CAPEM = TrustPinned, tr.PendingSPKI, ""
		tr.PendingSPKI, tr.PendingAt, tr.PendingRev = "", time.Time{}, 0
		tr.Revision++
		out = tr
		if err := addAudit(tx, a.now(), actor, "trust.approve", id, tr.Origin+" "+tr.PinSPKI); err != nil {
			return err
		}
		return putJSON(tx, bTrust, key, tr)
	})
	if err != nil {
		return err
	}
	a.authTr.retire(id, req.Origin, out.Revision)
	writeData(w, 200, viewTrust(out))
	return nil
}

// hSetTrust 修改信任方式（none / ca / system）。固定证书只能通过批准设置。
func (a *App) hSetTrust(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	var req struct {
		Origin   string `json:"origin"`
		Mode     string `json:"mode"`
		CAPEM    string `json:"ca_pem"`
		Revision uint64 `json:"revision"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	o, err := parseOrigin(req.Origin)
	if err != nil || o.Scheme != "https" {
		return badRequest("origin", "地址无效")
	}
	switch req.Mode {
	case TrustNone:
	case TrustCA:
		if len(req.CAPEM) > 64<<10 || !x509.NewCertPool().AppendCertsFromPEM([]byte(req.CAPEM)) {
			return badRequest("ca_pem", "请粘贴 PEM 格式的 CA 证书")
		}
	case TrustSystem:
		if _, err := netip.ParseAddr(o.Host); err == nil {
			return badRequest("mode", "IP 地址不能使用系统证书校验，请改用固定证书或 CA")
		}
	default:
		return badRequest("mode", "信任方式应为 none、ca 或 system（固定证书请使用“批准”）")
	}
	var out TrustRecord
	actor := actorOf(who(r))
	_, err = a.policyWrite(func(tx *bolt.Tx) error {
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, id, &p); err != nil {
			return err
		}
		if p.Archived {
			return ErrNotFound
		}
		key := trustKey(id, req.Origin)
		var tr TrustRecord
		if err := getJSON(tx, bTrust, key, &tr); err != nil {
			return err
		}
		if tr.Revision != req.Revision {
			return ErrConflict
		}
		tr.Mode, tr.PinSPKI, tr.CAPEM = req.Mode, "", ""
		if req.Mode == TrustCA {
			tr.CAPEM = req.CAPEM
		}
		tr.Revision++
		// 设置变化后，之前看到的待批准证书需要重新确认
		if tr.PendingSPKI != "" {
			tr.PendingRev = tr.Revision
		}
		out = tr
		if err := addAudit(tx, a.now(), actor, "trust.set", id, tr.Origin+" "+tr.Mode); err != nil {
			return err
		}
		return putJSON(tx, bTrust, key, tr)
	})
	if err != nil {
		return err
	}
	a.authTr.retire(id, req.Origin, out.Revision)
	writeData(w, 200, viewTrust(out))
	return nil
}
