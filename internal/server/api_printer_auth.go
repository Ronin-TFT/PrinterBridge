package server

import (
	"net/http"
	"net/netip"
	"time"

	bolt "go.etcd.io/bbolt"
)

// hSetInsecureAuth 允许或撤销经明文 HTTP 向共享队列发送账号（仅限 http:// 队列，需要管理员；记录审计）。
// 撤销时，正在进行的明文请求会被取消（策略版本失效）。
func (a *App) hSetInsecureAuth(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	var req struct {
		Allow    bool   `json:"allow"`
		Revision uint64 `json:"revision"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	actor := actorOf(who(r))
	var out PrinterRecord
	pr, err := a.policyWrite(func(tx *bolt.Tx) error {
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, id, &p); err != nil {
			return err
		}
		if p.Archived {
			return ErrNotFound
		}
		if p.Revision != req.Revision {
			return ErrConflict
		}
		ep := endpointOf(&p)
		if ep.Kind != EndpointIPPQueue || ep.Scheme != "http" {
			return badRequest("allow", "只有明文 HTTP（ipp://）共享队列需要这个设置")
		}
		if (p.InsecureAuth != nil) == req.Allow {
			out = p
			return nil
		}
		detail := "撤销明文发送账号"
		p.InsecureAuth = nil
		if req.Allow {
			p.InsecureAuth = &InsecureAuth{By: actor, At: a.now()}
			detail = "允许经明文 HTTP 发送账号"
		}
		p.Revision++
		out = p
		if err := addAudit(tx, a.now(), actor, "printer.insecure_auth", p.ID, detail); err != nil {
			return err
		}
		return putJSON(tx, bPrinters, p.ID, p)
	})
	if err != nil {
		return err
	}
	writeData(w, 200, map[string]any{"insecure_auth": out.InsecureAuth, "revision": out.Revision, "policy": pr})
	return nil
}

func (a *App) hPrinterAuth(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	var out map[string]any
	err := a.st.View(func(tx *bolt.Tx) error {
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, id, &p); err != nil || p.Archived {
			return ErrNotFound
		}
		ai, err := getAuthIdentity(tx, id)
		if err != nil {
			return err
		}
		ep := endpointOf(&p)
		snmpView := map[string]any{"applicable": ep.Kind == EndpointNetwork}
		if ep.Kind == EndpointNetwork {
			ip, _ := netip.ParseAddr(ep.IP)
			res, err := resolveCred(tx, ProtoSNMP, &p, ip)
			if err != nil {
				return err
			}
			if res.Binding != nil {
				snmpView["binding"] = bindingView(tx, *res.Binding)
			}
			if res.Cred != nil {
				snmpView["credential"] = credView(*res.Cred)
				snmpView["needs_identity"] = res.Cred.NeedsIdentity()
			} else {
				snmpView["reason"] = res.Reason
			}
		}
		ippView := map[string]any{"applicable": ep.Kind == EndpointIPPQueue}
		if ep.Kind == EndpointIPPQueue {
			ippView["host_name"] = !bindAddr(ep).IsValid()
			res, err := resolveCred(tx, ProtoIPP, &p, bindAddr(ep))
			if err != nil {
				return err
			}
			if res.Binding != nil {
				ippView["binding"] = bindingView(tx, *res.Binding)
			}
			if res.Cred != nil {
				ippView["credential"] = credView(*res.Cred)
			} else {
				ippView["reason"] = res.Reason
			}
			// 发送账号的连接是否就绪：HTTPS 需要已批准/已校验的证书，明文 HTTP 需要管理员允许
			var fp policyFP
			cryptoID, blk := ippTransportCheck(tx, &p, &fp)
			ippView["scheme"], ippView["transport_ready"], ippView["crypto_identity"] = ep.Scheme, blk == nil, cryptoID
			if blk != nil {
				ippView["transport_reason"] = blk.Msg
			}
		}
		uses, err := loadUses(tx, id)
		if err != nil {
			return err
		}
		var uv []map[string]any
		for i := len(uses) - 1; i >= 0; i-- {
			u := uses[i]
			v := map[string]any{"credential_id": u.CredentialID, "protocol": u.Protocol, "at": u.At, "outcome": u.Outcome}
			var c Credential
			if getJSON(tx, bCreds, u.CredentialID, &c) == nil {
				v["credential_name"] = c.Name
			}
			uv = append(uv, v)
		}
		los, err := listJSON[Lockout](tx, bLockouts)
		if err != nil {
			return err
		}
		canon := canonDevice(tx, id)
		var lv []Lockout
		for _, lo := range los {
			if lo.DeviceID == canon {
				lv = append(lv, lo)
			}
		}
		out = map[string]any{"snmp": snmpView, "ipp": ippView, "printer_insecure": p.InsecureAuth, "printer_revision": p.Revision, "identity": ai, "identity_review": p.IdentityReview,
			"confirmed_serial": confirmedSerial(&p), "uses": uv, "lockouts": lv, "device_id": canon}
		return nil
	})
	if err == nil {
		writeData(w, 200, out)
	}
	return err
}

// hAckIdentity 设置/取消“接受无法匿名确认的身份”（只影响 v1/v2c community 等非 v3 凭据）。
func (a *App) hAckIdentity(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	var req struct {
		Ack      bool   `json:"ack"`
		Revision uint64 `json:"revision"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	actor, now := actorOf(who(r)), a.now()
	var out AuthIdentity
	pr, err := a.policyWrite(func(tx *bolt.Tx) error {
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, id, &p); err != nil || p.Archived {
			return ErrNotFound
		}
		ai, err := getAuthIdentity(tx, id)
		if err != nil {
			return err
		}
		if ai.Revision != req.Revision {
			return ErrConflict
		}
		ai.AckUnverified, ai.AckBy, ai.AckAt = req.Ack, actor, now
		ai.NeedsAck, ai.NeedsAckAt = false, time.Time{}
		if !req.Ack {
			ai.AckBy, ai.AckAt = "", time.Time{}
		}
		ai.Revision++
		out = ai
		if err := putJSON(tx, bAuthID, id, ai); err != nil {
			return err
		}
		action := "identity.ack"
		if !req.Ack {
			action = "identity.unack"
		}
		return addAudit(tx, now, actor, action, id, printerLabel(&p))
	})
	if err != nil {
		return err
	}
	writeData(w, 200, map[string]any{"identity": out, "policy": pr})
	return nil
}

// hApproveEngine 批准（固定）待批准的 SNMPv3 引擎 ID。
func (a *App) hApproveEngine(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	var req struct {
		EngineID string `json:"engine_id"`
		Revision uint64 `json:"revision"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	actor, now := actorOf(who(r)), a.now()
	// 先合并失败锁定域（同一引擎 ID 已属于另一台设备时），再启用认证；合并失败则不批准
	var pending bool
	_ = a.st.View(func(tx *bolt.Tx) error {
		ai, err := getAuthIdentity(tx, id)
		pending = err == nil && ai.PendingEngine != "" && ai.PendingEngine == req.EngineID && ai.Revision == req.Revision
		return nil
	})
	if !pending {
		return &apiError{Status: 409, Code: "stale", Message: "待批准的引擎 ID 已变化，请刷新后核对再批准"}
	}
	if err := a.linkIdentity(r.Context(), "engine:"+req.EngineID, id, actor); err != nil {
		return err
	}
	var out AuthIdentity
	pr, err := a.policyWrite(func(tx *bolt.Tx) error {
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, id, &p); err != nil || p.Archived {
			return ErrNotFound
		}
		ai, err := getAuthIdentity(tx, id)
		if err != nil {
			return err
		}
		if ai.PendingEngine == "" || ai.PendingEngine != req.EngineID || ai.Revision != req.Revision {
			return &apiError{Status: 409, Code: "stale", Message: "待批准的引擎 ID 已变化，请刷新后核对再批准"}
		}
		old := ai.EnginePin
		ai.EnginePin, ai.PendingEngine, ai.PendingAt = ai.PendingEngine, "", time.Time{}
		ai.Revision++
		out = ai
		if err := putJSON(tx, bAuthID, id, ai); err != nil {
			return err
		}
		detail := "固定引擎 ID " + ai.EnginePin
		if old != "" {
			detail += "（原 " + old + "）"
		}
		return addAudit(tx, now, actor, "identity.engine_approve", id, detail)
	})
	if err != nil {
		return err
	}
	writeData(w, 200, map[string]any{"identity": out, "policy": pr})
	return nil
}

// hTrustPending 列出全部待批准项：HTTPS 证书和 SNMPv3 引擎 ID。
func (a *App) hTrustPending(w http.ResponseWriter, r *http.Request) error {
	var out []map[string]any
	err := a.st.View(func(tx *bolt.Tx) error {
		trs, err := listJSON[TrustRecord](tx, bTrust)
		if err != nil {
			return err
		}
		name := func(id string) string {
			var p PrinterRecord
			if getJSON(tx, bPrinters, id, &p) == nil && !p.Archived {
				return printerLabel(&p)
			}
			return ""
		}
		for _, tr := range trs {
			if tr.PendingSPKI != "" {
				if n := name(tr.PrinterID); n != "" {
					out = append(out, map[string]any{"kind": "tls", "printer_id": tr.PrinterID, "printer_name": n,
						"origin": tr.Origin, "value": tr.PendingSPKI, "revision": tr.PendingRev, "at": tr.PendingAt})
				}
			}
		}
		ais, err := listJSON[AuthIdentity](tx, bAuthID)
		if err != nil {
			return err
		}
		for _, ai := range ais {
			if ai.NeedsAck && !ai.AckUnverified {
				if n := name(ai.PrinterID); n != "" {
					out = append(out, map[string]any{"kind": "identity", "printer_id": ai.PrinterID, "printer_name": n,
						"revision": ai.Revision, "at": ai.NeedsAckAt})
				}
			}
			if ai.PendingEngine != "" {
				if n := name(ai.PrinterID); n != "" {
					out = append(out, map[string]any{"kind": "snmp_engine", "printer_id": ai.PrinterID, "printer_name": n,
						"value": ai.PendingEngine, "current": ai.EnginePin, "revision": ai.Revision, "at": ai.PendingAt})
				}
			}
		}
		return nil
	})
	if err == nil {
		writeData(w, 200, out)
	}
	return err
}
