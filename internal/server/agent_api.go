package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
)

// 客户端接口限流（每个客户端）
const (
	reportBurst, reportEvery   = 2, 30 * time.Second // 上报：平均每 30 秒 1 次
	gapBurst, gapEvery         = 30, time.Second     // 空缺：状态丢失后可能需要连续发送多段
	historyBurst, historyEvery = 20, 3 * time.Second // 补传
	nonceBurst, nonceEvery     = 4, 10 * time.Second
	stateBurst, stateEvery     = 4, 10 * time.Second
)

// agentEnabled 判断客户端接口是否可用：只在服务器自己提供 HTTPS（并且这次请求确实经过 TLS）时启用。
// 没有“允许明文”的选项：客户端密钥和上报内容不能经过明文传输。
// （经反向代理接入的模式尚未实现。）
func (a *App) agentEnabled(r *http.Request) bool {
	return a.cfg.TLS() && r.TLS != nil
}

func writeAgentErr(w http.ResponseWriter, status int, code, msg string, expected uint64) {
	var e agentproto.ErrorResponse
	e.Error.Code, e.Error.Message, e.Expected = code, msg, expected
	writeJSON(w, status, e)
}

// agentErr 把错误转换为客户端接口的错误响应。
func agentErr(w http.ResponseWriter, err error) {
	var se *seqError
	var ae *apiError
	switch {
	case errors.As(err, &se):
		writeAgentErr(w, 409, se.Code, se.Error(), se.Expected)
	case errors.Is(err, errAgentAuth):
		writeAgentErr(w, 401, agentproto.CodeAuth, err.Error(), 0)
	case errors.As(err, &ae):
		code := ae.Code
		if code == "invalid" {
			code = agentproto.CodeInvalid
		}
		writeAgentErr(w, ae.Status, code, ae.Message, 0)
	default:
		writeAgentErr(w, 500, "internal", "服务器内部错误", 0)
	}
}

// agentPre 做所有客户端接口共用的检查：启用条件、浏览器请求、协议版本。
func (a *App) agentPre(w http.ResponseWriter, r *http.Request) bool {
	if !a.agentEnabled(r) {
		writeAgentErr(w, 404, "agent_disabled", "客户端接口只在服务器直接提供 HTTPS 时启用（请配置 tls_cert/tls_key）", 0)
		return false
	}
	if r.Header.Get("Origin") != "" || r.Header.Get("Cookie") != "" {
		// 客户端不会带这些头：拒绝浏览器发起的请求
		writeAgentErr(w, 403, "origin", "不接受浏览器请求", 0)
		return false
	}
	if r.Header.Get(agentproto.HeaderProtocol) != agentproto.ProtocolVersion {
		writeAgentErr(w, 400, agentproto.CodeProtocol, "客户端协议版本不一致，请把客户端和服务器升级到同一版本", 0)
		return false
	}
	return true
}

// agentRoute 包装需要客户端密钥的接口。
func (a *App) agentRoute(kind string, h func(w http.ResponseWriter, r *http.Request, ag Agent) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.agentPre(w, r) {
			return
		}
		ag, err := a.authAgent(r.Header.Get("Authorization"))
		if err != nil {
			agentErr(w, err)
			return
		}
		burst, every := 0, time.Duration(0)
		switch kind {
		case "report":
			burst, every = reportBurst, reportEvery
		case "gap":
			burst, every = gapBurst, gapEvery
		case "history":
			burst, every = historyBurst, historyEvery
		case "nonce":
			burst, every = nonceBurst, nonceEvery
		default:
			burst, every = stateBurst, stateEvery
		}
		if !a.agentLim.allow(kind+":"+ag.ID, a.now(), burst, every) {
			w.Header().Set("Retry-After", "30")
			writeAgentErr(w, 429, agentproto.CodeRateLimit, "请求过于频繁", 0)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, agentproto.MaxReportBytes)
		if err := h(w, r, ag); err != nil {
			agentErr(w, err)
		}
	})
}

// decodeAgent 严格解析客户端请求体（不认识的字段报错）。
func decodeAgent(r *http.Request, v any) error {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return &apiError{Status: 415, Code: agentproto.CodeInvalid, Message: "请求体必须是 JSON"}
	}
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return &apiError{Status: 413, Code: agentproto.CodeInvalid, Message: "请求体过大"}
		}
		return badRequest("", "请求格式错误：%v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return badRequest("", "请求体只能包含一个 JSON 对象")
	}
	return nil
}

func (a *App) hAgentEnroll(w http.ResponseWriter, r *http.Request) {
	if !a.agentPre(w, r) {
		return
	}
	now := a.now()
	key := "enroll:" + clientIP(r)
	if !a.logins.Allowed(now, key) {
		writeAgentErr(w, 429, agentproto.CodeRateLimit, "注册尝试次数过多，请 5 分钟后再试", 0)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	var req agentproto.EnrollRequest
	if err := decodeAgent(r, &req); err != nil {
		agentErr(w, err)
		return
	}
	resp, err := a.Enroll(req)
	if errors.Is(err, errBadEnroll) {
		a.logins.Fail(now, key)
		writeAgentErr(w, 403, "bad_code", err.Error(), 0)
		return
	}
	if err != nil {
		agentErr(w, err)
		return
	}
	a.log.Info("客户端已注册", "agent", resp.AgentID, "host", req.Hostname)
	writeJSON(w, 201, resp)
}

func (a *App) hAgentState(w http.ResponseWriter, r *http.Request, ag Agent) error {
	writeJSON(w, 200, agentproto.StateResponse{AgentID: ag.ID, LastSeq: ag.LastSeq, IntervalS: int(a.agentInterval() / time.Second)})
	return nil
}

func (a *App) hAgentNonce(w http.ResponseWriter, r *http.Request, ag Agent) error {
	n, err := a.IssueNonce(ag.ID)
	if err != nil {
		return err
	}
	writeJSON(w, 200, agentproto.NonceResponse{Nonce: n, TTLS: int(agentproto.NonceTTL / time.Second)})
	return nil
}

func (a *App) hAgentReport(w http.ResponseWriter, r *http.Request, ag Agent) error {
	var rep agentproto.Report
	if err := decodeAgent(r, &rep); err != nil {
		return err
	}
	if err := rep.Validate(); err != nil {
		return badRequest("", "%s", err.Error())
	}
	ack, err := a.AgentReport(ag.ID, &rep)
	if err != nil {
		return err
	}
	writeJSON(w, 200, ack)
	return nil
}

func (a *App) hAgentGap(w http.ResponseWriter, r *http.Request, ag Agent) error {
	var g agentproto.Gap
	if err := decodeAgent(r, &g); err != nil {
		return err
	}
	ack, err := a.AgentGap(ag.ID, g)
	if err != nil {
		return err
	}
	writeJSON(w, 200, ack)
	return nil
}

func (a *App) hAgentHistory(w http.ResponseWriter, r *http.Request, ag Agent) error {
	var h agentproto.History
	if err := decodeAgent(r, &h); err != nil {
		return err
	}
	if err := h.Validate(); err != nil {
		return badRequest("", "%s", err.Error())
	}
	ack, err := a.AgentHistory(ag.ID, &h)
	if err != nil {
		return err
	}
	writeJSON(w, 200, ack)
	return nil
}

// ---- 管理接口 ----

func (a *App) hAgents(w http.ResponseWriter, r *http.Request) error {
	var (
		agents []agentView
		counts map[string]int
	)
	err := a.st.View(func(tx *bolt.Tx) error {
		all, err := listJSON[Agent](tx, bAgents)
		if err != nil {
			return err
		}
		counts = agentQueueCounts(tx)
		for _, ag := range all {
			agents = append(agents, viewAgent(ag, counts[ag.ID]))
		}
		return nil
	})
	if err != nil {
		return err
	}
	codes, err := a.EnrollCodes()
	if err != nil {
		return err
	}
	cv := []map[string]any{}
	for _, c := range codes {
		cv = append(cv, enrollCodeView(c))
	}
	if agents == nil {
		agents = []agentView{}
	}
	writeData(w, 200, map[string]any{
		"agents": agents, "enroll_codes": cv, "enabled": a.cfg.TLS(), "server_fingerprint": a.serverFP,
		"interval_s": int(a.agentInterval() / time.Second),
	})
	return nil
}

func (a *App) hCreateEnrollCode(w http.ResponseWriter, r *http.Request) error {
	if !a.cfg.TLS() {
		return &apiError{Status: 409, Code: "agent_disabled", Message: "客户端接口只在服务器直接提供 HTTPS 时启用，请先配置 tls_cert/tls_key"}
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	ec, code, err := a.CreateEnrollCode(req.Name, actorOf(who(r)))
	if err != nil {
		return err
	}
	v := enrollCodeView(ec)
	v["code"] = code
	writeData(w, 201, v)
	return nil
}

func (a *App) hDeleteEnrollCode(w http.ResponseWriter, r *http.Request) error {
	if err := a.RevokeEnrollCode(r.PathValue("id"), actorOf(who(r))); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (a *App) hRevokeAgent(w http.ResponseWriter, r *http.Request) error {
	if err := a.RevokeAgent(r.PathValue("id"), actorOf(who(r))); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

// hApprovePrinter 批准客户端上报的队列：之后参与告警。
func (a *App) hApprovePrinter(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Revision uint64 `json:"revision"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	id := r.PathValue("id")
	var out PrinterRecord
	err := a.st.Update(func(tx *bolt.Tx) error {
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, id, &p); err != nil || p.Archived {
			return ErrNotFound
		}
		if p.Revision != req.Revision {
			return ErrConflict
		}
		if !p.Pending {
			out = p
			return nil
		}
		p.Pending = false
		p.Revision++
		out = p
		if err := putJSON(tx, bPrinters, id, p); err != nil {
			return err
		}
		return addAudit(tx, a.now(), actorOf(who(r)), "printer.approve", id, "批准客户端队列 "+p.Name())
	})
	if err != nil {
		return err
	}
	writeData(w, 200, viewPrinter(out, 0, 15, a.now(), time.Hour))
	return nil
}
