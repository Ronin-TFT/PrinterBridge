package server

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/snmp"
)

// 凭据、绑定、失败锁定与审计的接口。全部只允许管理员登录会话（API 令牌一律 403）。
// 响应只包含非敏感字段和 has_<字段> 标记，从不返回解密后的密钥。

func credView(c Credential) map[string]any {
	v := map[string]any{
		"id": c.ID, "name": c.Name, "kind": c.Kind, "snmp_version": c.SNMPVersion, "public_read": c.PublicRead,
		"username": c.Username, "auth_proto": c.AuthProto, "priv_proto": c.PrivProto, "enabled": c.Enabled,
		"revision": c.Revision, "created_at": c.CreatedAt, "updated_at": c.UpdatedAt,
	}
	for _, f := range secretFields(c.Kind) {
		v["has_"+f] = c.Sealed[f] != ""
	}
	return v
}

type credReq struct {
	Revision    uint64              `json:"revision"`
	Name        string              `json:"name"`
	Kind        string              `json:"kind"`
	SNMPVersion string              `json:"snmp_version"`
	PublicRead  bool                `json:"public_read"`
	Username    string              `json:"username"`
	AuthProto   string              `json:"auth_proto"`
	PrivProto   string              `json:"priv_proto"`
	Enabled     *bool               `json:"enabled"`
	Secrets     map[string]SecretOp `json:"secrets"`
}

func secretSummary(ops map[string]SecretOp) string {
	var parts []string
	for f, op := range ops {
		if op.Op == "replace" || op.Op == "clear" {
			parts = append(parts, f+":"+op.Op)
		}
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func (a *App) hCredentials(w http.ResponseWriter, r *http.Request) error {
	var out []map[string]any
	err := a.st.View(func(tx *bolt.Tx) error {
		cs, err := listJSON[Credential](tx, bCreds)
		sort.Slice(cs, func(i, j int) bool { return cs[i].Name < cs[j].Name })
		for _, c := range cs {
			out = append(out, credView(c))
		}
		return err
	})
	if err == nil {
		writeData(w, 200, out)
	}
	return err
}

func (a *App) hCreateCredential(w http.ResponseWriter, r *http.Request) error {
	var req credReq
	if err := decode(r, &req); err != nil {
		return err
	}
	now := a.now()
	c := Credential{ID: newID("cred"), Name: req.Name, Kind: req.Kind, SNMPVersion: req.SNMPVersion, PublicRead: req.PublicRead,
		Username: req.Username, AuthProto: req.AuthProto, PrivProto: req.PrivProto, Enabled: req.Enabled == nil || *req.Enabled,
		Revision: 1, CreatedAt: now, UpdatedAt: now}
	if err := validateCredential(&c); err != nil {
		return err
	}
	if err := a.applySecretOps(&c, req.Secrets); err != nil {
		return err
	}
	if err := checkSecrets(&c); err != nil {
		return err
	}
	actor := actorOf(who(r))
	pr, err := a.policyWrite(func(tx *bolt.Tx) error {
		if err := putJSON(tx, bCreds, c.ID, c); err != nil {
			return err
		}
		return addAudit(tx, now, actor, "credential.create", c.ID, credDetail(&c))
	})
	if err != nil {
		return err
	}
	writeData(w, 201, map[string]any{"credential": credView(c), "policy": pr})
	return nil
}

func (a *App) hPatchCredential(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	var req credReq
	if err := decode(r, &req); err != nil {
		return err
	}
	actor, now := actorOf(who(r)), a.now()
	var out Credential
	pr, err := a.policyWrite(func(tx *bolt.Tx) error {
		var c Credential
		if err := getJSON(tx, bCreds, id, &c); err != nil {
			return err
		}
		if c.Revision != req.Revision {
			return ErrConflict
		}
		if req.Kind != "" && req.Kind != c.Kind {
			return badRequest("kind", "凭据类型不能修改，请新建一个凭据")
		}
		c.Name, c.SNMPVersion, c.PublicRead, c.Username, c.AuthProto, c.PrivProto =
			req.Name, req.SNMPVersion, req.PublicRead, req.Username, req.AuthProto, req.PrivProto
		if req.Enabled != nil {
			c.Enabled = *req.Enabled
		}
		if err := validateCredential(&c); err != nil {
			return err
		}
		if err := a.applySecretOps(&c, req.Secrets); err != nil {
			return err
		}
		if err := checkSecrets(&c); err != nil {
			return err
		}
		c.Revision++
		c.UpdatedAt = now
		out = c
		if err := putJSON(tx, bCreds, c.ID, c); err != nil {
			return err
		}
		detail := credDetail(&c)
		if s := secretSummary(req.Secrets); s != "" {
			detail += " 密钥字段 " + s
		}
		return addAudit(tx, now, actor, "credential.update", c.ID, detail)
	})
	if err != nil {
		return err
	}
	writeData(w, 200, map[string]any{"credential": credView(out), "policy": pr})
	return nil
}

// credentialUsage 返回直接引用该凭据的绑定，以及当前解析到该凭据的打印机（含继承）。
func credentialUsage(tx *bolt.Tx, id string) (map[string]any, error) {
	var c Credential
	if err := getJSON(tx, bCreds, id, &c); err != nil {
		return nil, err
	}
	bs, err := listJSON[Binding](tx, bBindings)
	if err != nil {
		return nil, err
	}
	var bv []map[string]any
	for _, b := range bs {
		if b.CredentialID == id {
			bv = append(bv, bindingView(tx, b))
		}
	}
	recs, err := listJSON[PrinterRecord](tx, bPrinters)
	if err != nil {
		return nil, err
	}
	var pv []map[string]any
	proto := kindProto(c.Kind)
	for i := range recs {
		p := &recs[i]
		if p.Archived {
			continue
		}
		res, err := resolveCred(tx, proto, p, bindAddr(endpointOf(p)))
		if err != nil {
			return nil, err
		}
		if res.Cred != nil && res.Cred.ID == id {
			pv = append(pv, map[string]any{"id": p.ID, "name": printerLabel(p), "address": p.Address})
		}
	}
	return map[string]any{"credential_revision": c.Revision, "bindings_rev": bindingsRev(tx), "bindings": bv, "printers": pv}, nil
}

func (a *App) hCredentialUsage(w http.ResponseWriter, r *http.Request) error {
	var out map[string]any
	err := a.st.View(func(tx *bolt.Tx) error {
		var err error
		out, err = credentialUsage(tx, r.PathValue("id"))
		return err
	})
	if err == nil {
		writeData(w, 200, out)
	}
	return err
}

func queryUint(r *http.Request, name string) (uint64, error) {
	v, err := strconv.ParseUint(r.URL.Query().Get(name), 10, 64)
	if err != nil {
		return 0, badRequest(name, "缺少 %s", name)
	}
	return v, nil
}

// hDeleteCredential 删除凭据及直接引用它的绑定。必须带上删除预览时的版本（凭据和绑定），
// 在同一事务中核对，预览之后有变化则返回 409。
func (a *App) hDeleteCredential(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	rev, err := queryUint(r, "revision")
	if err != nil {
		return err
	}
	brev, err := queryUint(r, "bindings_rev")
	if err != nil {
		return err
	}
	actor, now := actorOf(who(r)), a.now()
	pr, err := a.policyWrite(func(tx *bolt.Tx) error {
		var c Credential
		if err := getJSON(tx, bCreds, id, &c); err != nil {
			return err
		}
		if c.Revision != rev || bindingsRev(tx) != brev {
			return &apiError{Status: 409, Code: "stale", Message: "凭据或绑定在预览之后有变化，请重新查看影响范围"}
		}
		bs, err := listJSON[Binding](tx, bBindings)
		if err != nil {
			return err
		}
		removed := 0
		for _, b := range bs {
			if b.CredentialID == id {
				if err := del(tx, bBindings, b.ID); err != nil {
					return err
				}
				removed++
			}
		}
		if removed > 0 {
			if err := bumpBindingsRev(tx); err != nil {
				return err
			}
		}
		if err := del(tx, bCreds, id); err != nil {
			return err
		}
		return addAudit(tx, now, actor, "credential.delete", id, credDetail(&c)+"，同时删除 "+strconv.Itoa(removed)+" 条绑定")
	})
	if err != nil {
		return err
	}
	writeData(w, 200, map[string]any{"policy": pr})
	return nil
}

// hTestCredential 用指定凭据读取一台已在清单中的打印机（经过身份确认与失败锁定）。
func (a *App) hTestCredential(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	var req struct {
		PrinterID string `json:"printer_id"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	var (
		c   Credential
		rec PrinterRecord
	)
	err := a.st.View(func(tx *bolt.Tx) error {
		if err := getJSON(tx, bCreds, id, &c); err != nil {
			return err
		}
		if err := getJSON(tx, bPrinters, req.PrinterID, &rec); err != nil || rec.Archived {
			return badRequest("printer_id", "找不到该打印机")
		}
		return nil
	})
	if err != nil {
		return err
	}
	ep := endpointOf(&rec)
	switch kindProto(c.Kind) {
	case ProtoSNMP:
		if ep.Kind != EndpointNetwork {
			return badRequest("printer_id", "只能对网络打印机测试 SNMP 凭据")
		}
	case ProtoIPP:
		if ep.Kind != EndpointIPPQueue {
			return badRequest("printer_id", "只能对共享打印队列测试 IPP 账号")
		}
	default:
		return badRequest("credential_id", "目前只能测试 SNMP 凭据和 IPP 队列账号")
	}
	s, err := a.settings()
	if err != nil {
		return err
	}
	co, err := a.collectOptions(s)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	if kindProto(c.Kind) == ProtoIPP {
		return a.testIPPCredential(ctx, w, rec, id, co)
	}
	addr, _ := netip.ParseAddr(ep.IP)
	sreq := subReq{Proto: ProtoSNMP, PrinterID: rec.ID, IP: addr, CredID: id}
	probe, err := a.identityProbe(ctx, sreq, co)
	if err != nil {
		return err
	}
	sreq.Probe = probe
	gr, err := a.beginSubmission(ctx, sreq)
	if err != nil {
		a.applyBlock(sreq, err)
		var blk *gateBlock
		if errors.As(err, &blk) {
			writeData(w, 200, map[string]any{"outcome": "blocked", "code": blk.Code, "message": blk.Msg})
			return nil
		}
		return err
	}
	cfg, err := a.snmpConfig(gr.Cred, co.SNMP, gr.Pin)
	if err != nil {
		a.finishSubmission(gr, UseError)
		return err
	}
	v, serr := snmp.GetScalars(gr.Ctx, ep.IP, cfg, snmp.OIDSysDescr, snmp.OIDSysName)
	outcome := useOutcome(serr)
	if serr != nil && v != nil && len(v) > 0 {
		outcome = UseOK
	}
	a.finishSubmission(gr, outcome)
	msg := "读取成功"
	switch outcome {
	case UseAuthFailed:
		msg = "认证失败：用户名或密码不正确"
	case UseError:
		msg = "读取失败：" + truncate(serr.Error(), 200)
	default:
		if d := v.Str(snmp.OIDSysDescr); d != "" {
			msg = "读取成功：" + truncate(d, 120)
		}
	}
	writeData(w, 200, map[string]any{"outcome": outcome, "message": msg})
	return nil
}

// testIPPCredential 用指定的 IPP 账号直接读取共享队列（不先做匿名请求），经过与轮询相同的闸门。
func (a *App) testIPPCredential(ctx context.Context, w http.ResponseWriter, rec PrinterRecord, credID string, co collector.Options) error {
	co.IPPAuth = a.ippHook(rec.ID, credID, co, nil)
	attrs, err := collector.AuthQueue(ctx, endpointOf(&rec).Queue(), co)
	var skip *collector.SkipError
	if errors.As(err, &skip) {
		writeData(w, 200, map[string]any{"outcome": "blocked", "code": skip.Code, "message": skip.Msg})
		return nil
	}
	outcome := ippUseOutcome(err)
	msg := "读取成功"
	switch outcome {
	case UseAuthFailed:
		msg = "认证失败：用户名或密码不正确，或该账号无权读取这个队列"
	case UseError:
		msg = "读取失败：" + truncate(err.Error(), 200)
	default:
		if m := attrs.String("printer-make-and-model"); m != "" {
			msg = "读取成功：" + truncate(m, 120)
		}
	}
	writeData(w, 200, map[string]any{"outcome": outcome, "message": msg})
	return nil
}
