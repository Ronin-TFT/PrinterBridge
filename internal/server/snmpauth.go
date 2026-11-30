package server

import (
	"context"
	"errors"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/snmp"
)

// snmpConfig 用凭据构造 SNMP 参数（解密密钥字段）。
func (a *App) snmpConfig(c *Credential, base snmp.Config, pin string) (snmp.Config, error) {
	cfg := base
	cfg.Community, cfg.User, cfg.AuthProtocol, cfg.AuthPass, cfg.PrivProtocol, cfg.PrivPass, cfg.EngineID =
		"", "", "", "", "", "", ""
	var err error
	switch c.Kind {
	case CredSNMPv2c:
		cfg.Version = c.SNMPVersion
		cfg.Community, err = a.openSecret(c, "community")
	case CredSNMPv3:
		cfg.Version, cfg.User, cfg.AuthProtocol, cfg.PrivProtocol, cfg.EngineID = "3", c.Username, c.AuthProto, c.PrivProto, pin
		if cfg.AuthPass, err = a.openSecret(c, "auth_pass"); err != nil {
			return cfg, err
		}
		cfg.PrivPass, err = a.openSecret(c, "priv_pass")
	default:
		err = errors.New("不是 SNMP 凭据")
	}
	return cfg, err
}

// useOutcome 把 SNMP 结果分类为凭据使用结果。
func useOutcome(err error) string {
	switch {
	case err == nil:
		return UseOK
	case snmp.IsAuthFailure(err):
		return UseAuthFailed
	}
	return UseError
}

// fpRecorder 按地址收集一次采集（或一次扫描）中各次凭据使用的策略版本，入库前核对是否仍然有效。
type fpRecorder struct {
	mu   sync.Mutex
	byIP map[string][]policyFP
}

func (r *fpRecorder) add(ip string, fp policyFP) {
	r.mu.Lock()
	if r.byIP == nil {
		r.byIP = map[string][]policyFP{}
	}
	r.byIP[ip] = append(r.byIP[ip], fp)
	r.mu.Unlock()
}

// forIP 返回某个地址的策略版本。
func (r *fpRecorder) forIP(ip string) []policyFP {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]policyFP(nil), r.byIP[ip]...)
}

// list 返回全部地址的策略版本（轮询一台打印机时只有一个地址）。
func (r *fpRecorder) list() []policyFP {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []policyFP
	for _, fps := range r.byIP {
		out = append(out, fps...)
	}
	return out
}

// snmpHook 返回采集用的 SNMP 凭据钩子。printerID 为空表示扫描：已在清单中的地址按该打印机处理；
// 新地址按网段/默认绑定解析，但只使用不需要确认身份的凭据（公开只读 community）。
// 需要确认身份的凭据会先做匿名探测（IPP 序列号；SNMPv3 引擎 ID）。
func (a *App) snmpHook(printerID string, base collector.Options, rec *fpRecorder) func(context.Context, string) (collector.SNMPGrant, error) {
	return func(ctx context.Context, ip string) (collector.SNMPGrant, error) {
		addr, err := netip.ParseAddr(ip)
		if err != nil {
			return collector.SNMPGrant{}, &collector.SkipError{Code: "bad_address", Msg: "地址无效"}
		}
		req := subReq{Proto: ProtoSNMP, PrinterID: printerID, IP: addr}
		if printerID == "" {
			// 扫描到已在清单中的地址：与轮询完全相同（该打印机的绑定、身份确认、引擎 ID 固定）
			req.PrinterID = a.knownPrinter(addr)
		}
		if req.PrinterID != "" {
			probe, err := a.identityProbe(ctx, req, base)
			if err != nil {
				return collector.SNMPGrant{}, skipOf(err)
			}
			req.Probe = probe
		}
		gr, err := a.beginSubmission(ctx, req)
		if err != nil {
			a.applyBlock(req, err)
			return collector.SNMPGrant{}, skipOf(err)
		}
		cfg, err := a.snmpConfig(gr.Cred, base.SNMP, gr.Pin)
		if err != nil {
			a.finishSubmission(gr, UseError)
			return collector.SNMPGrant{}, err
		}
		if rec != nil {
			rec.add(ip, gr.FP)
		}
		var once sync.Once
		return collector.SNMPGrant{Ctx: gr.Ctx, Config: cfg, Done: func(err error) {
			once.Do(func() { a.finishSubmission(gr, useOutcome(err)) })
		}}, nil
	}
}

// identityProbeTimeout 是每一种匿名身份探测的时限。
const identityProbeTimeout = 5 * time.Second

// identityProbe 在发送需要确认身份的凭据前做匿名探测。先只读解析一次凭据，决定探测什么；
// 真正的检查在 beginSubmission 中重新进行。
func (a *App) identityProbe(ctx context.Context, req subReq, base collector.Options) (idProbe, error) {
	var (
		cred    *Credential
		ip      string
		network bool
	)
	err := a.st.View(func(tx *bolt.Tx) error {
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, req.PrinterID, &p); err != nil {
			return err
		}
		ip, network = endpointOf(&p).IP, endpointOf(&p).Kind == EndpointNetwork
		addr, _ := netip.ParseAddr(ip)
		if req.CredID != "" {
			var c Credential
			if err := getJSON(tx, bCreds, req.CredID, &c); err != nil {
				return err
			}
			cred = &c
			return nil
		}
		res, err := resolveCred(tx, req.Proto, &p, addr)
		cred = res.Cred
		return err
	})
	if err != nil || cred == nil || !cred.NeedsIdentity() {
		return idProbe{}, err
	}
	// 每种探测各有独立的时限：IPP 不响应时不能耗尽后面 SNMP 序列号和引擎 ID 探测的时间
	probe := func(f func(context.Context)) {
		pctx, cancel := context.WithTimeout(ctx, identityProbeTimeout)
		defer cancel()
		f(pctx)
	}
	var pr idProbe
	probe(func(c context.Context) { pr.Serial = collector.AnonSerial(c, ip, base) })
	if pr.Serial == "" && network {
		// 读不到匿名 IPP 时，用管理员声明为公开只读的 community 读取 SNMP 序列号
		probe(func(c context.Context) { pr.Serial = a.publicSNMPSerial(c, req.PrinterID, ip, base) })
	}
	if cred.Kind == CredSNMPv3 {
		probe(func(c context.Context) {
			pr.EngineID, _ = snmp.DiscoverEngineID(c, ip, base.SNMP.Port, base.SNMP.Timeout)
		})
	}
	return pr, nil
}

// applyBlock 记录闸门要求的状态：进入身份待确认，或记录待批准的引擎 ID。
func (a *App) applyBlock(req subReq, err error) {
	var blk *gateBlock
	if !errors.As(err, &blk) || blk.Action == "" || req.PrinterID == "" {
		return
	}
	now := a.now()
	_, werr := a.policyWrite(func(tx *bolt.Tx) error {
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, req.PrinterID, &p); err != nil || p.Archived {
			return nil
		}
		switch blk.Action {
		case "review":
			if p.IdentityReview {
				return nil
			}
			p.IdentityReview, p.PendingSerial, p.ReviewID = true, blk.Value, newID("rv")
			p.Revision++
			if err := putJSON(tx, bPrinters, p.ID, p); err != nil {
				return err
			}
			if err := bumpIdentityRev(tx, p.ID); err != nil {
				return err
			}
			return addAudit(tx, now, "system", "identity.review", p.ID, "匿名序列号与记录不符："+blk.Value)
		case "engine":
			ai, err := getAuthIdentity(tx, p.ID)
			if err != nil || ai.PendingEngine == blk.Value {
				return err
			}
			ai.PendingEngine, ai.PendingAt = blk.Value, now
			return putJSON(tx, bAuthID, p.ID, ai)
		case "ack":
			ai, err := getAuthIdentity(tx, p.ID)
			if err != nil || ai.NeedsAck || ai.AckUnverified {
				return err
			}
			ai.NeedsAck, ai.NeedsAckAt = true, now
			return putJSON(tx, bAuthID, p.ID, ai)
		}
		return nil
	})
	if werr != nil {
		a.log.Error("记录身份状态失败", "printer", req.PrinterID, "err", werr)
	}
}

// publicSNMPSerial 用公开只读 community（凭据中标记为 public_read 的 v1/v2c 凭据，按名称取第一个已启用的）
// 匿名读取打印机序列号，用于发送其他凭据前的身份核对。这次读取同样经过认证闸门。
func (a *App) publicSNMPSerial(ctx context.Context, printerID, ip string, base collector.Options) string {
	if base.DisableSNMP {
		return ""
	}
	var pub *Credential
	_ = a.st.View(func(tx *bolt.Tx) error {
		cs, err := listJSON[Credential](tx, bCreds)
		sort.Slice(cs, func(i, j int) bool { return cs[i].Name < cs[j].Name || cs[i].Name == cs[j].Name && cs[i].ID < cs[j].ID })
		for i := range cs {
			if cs[i].Kind == CredSNMPv2c && cs[i].PublicRead && cs[i].Enabled {
				pub = &cs[i]
				break
			}
		}
		return err
	})
	if pub == nil {
		return ""
	}
	addr, _ := netip.ParseAddr(ip)
	gr, err := a.beginSubmission(ctx, subReq{Proto: ProtoSNMP, PrinterID: printerID, IP: addr, CredID: pub.ID, PublicProbe: true})
	if err != nil {
		return ""
	}
	cfg, err := a.snmpConfig(gr.Cred, base.SNMP, "")
	if err != nil {
		a.finishSubmission(gr, UseError)
		return ""
	}
	v, err := snmp.GetScalars(gr.Ctx, ip, cfg, snmp.OIDPrtGeneralSerialNumber)
	a.finishSubmission(gr, useOutcome(err))
	if v == nil {
		return ""
	}
	return strings.TrimSpace(v.Str(snmp.OIDPrtGeneralSerialNumber))
}

// knownPrinter 返回清单中使用该地址的网络打印机 ID（没有则为空）。
func (a *App) knownPrinter(addr netip.Addr) string {
	var id string
	_ = a.st.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(bAddr).Get([]byte(addr.String()))
		if v == nil {
			return nil
		}
		var p PrinterRecord
		if getJSON(tx, bPrinters, string(v), &p) == nil && !p.Archived && endpointOf(&p).Kind == EndpointNetwork {
			id = p.ID
		}
		return nil
	})
	return id
}

// skipOf 把闸门错误转换为采集阶段的“跳过”。
func skipOf(err error) error {
	var blk *gateBlock
	if errors.As(err, &blk) {
		return &collector.SkipError{Code: blk.Code, Msg: blk.Msg}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return &collector.SkipError{Code: "timeout", Msg: "等待凭据使用许可超时"}
	}
	return &collector.SkipError{Code: "error", Msg: err.Error()}
}
