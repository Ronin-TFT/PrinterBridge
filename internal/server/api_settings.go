package server

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

func settingsView(s Settings) map[string]any {
	return map[string]any{
		"poll_every": s.PollEvery, "next_poll_at": since(s.NextPollAt), "retention_days": s.RetentionDays,
		"egress": egressView(s.Egress), "revision": s.Revision,
	}
}

func egressView(p EgressPolicy) map[string]any {
	nz := func(l []string) []string {
		if l == nil {
			return []string{}
		}
		return l
	}
	return map[string]any{"https_only": p.HTTPSOnly, "allow_http": nz(p.AllowHTTP), "allow": nz(p.Allow)}
}

// hUpdateEgress 修改通用 Webhook 的发送策略，返回现在不符合策略的渠道（之后发送会失败）。
func (a *App) hUpdateEgress(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		HTTPSOnly bool     `json:"https_only"`
		AllowHTTP []string `json:"allow_http"`
		Allow     []string `json:"allow"`
		Revision  uint64   `json:"revision"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	pol := EgressPolicy{HTTPSOnly: req.HTTPSOnly}
	var err error
	if _, pol.AllowHTTP, err = parseEgressRules("allow_http", req.AllowHTTP); err != nil {
		return err
	}
	if _, pol.Allow, err = parseEgressRules("allow", req.Allow); err != nil {
		return err
	}
	comp, err := compileEgress(pol)
	if err != nil {
		return err
	}
	var out Settings
	var chs []Channel
	err = a.st.Update(func(tx *bolt.Tx) error {
		var s Settings
		if err := getJSON(tx, bSettings, "main", &s); err != nil {
			return err
		}
		if s.Revision != req.Revision {
			return ErrConflict
		}
		s.Egress = pol
		s.Revision++
		out = s
		if err := putJSON(tx, bSettings, "main", s); err != nil {
			return err
		}
		if chs, err = listJSON[Channel](tx, bChannels); err != nil {
			return err
		}
		detail := fmt.Sprintf("仅 HTTPS：%v；允许 http：%s；只允许发送到：%s", pol.HTTPSOnly,
			orNone(strings.Join(pol.AllowHTTP, ", ")), orNone(strings.Join(pol.Allow, ", ")))
		return addAudit(tx, a.now(), actorOf(who(r)), "settings.egress", "", detail)
	})
	if err != nil {
		return err
	}
	// 已建立的连接是按旧策略检查的：关闭空闲连接，之后的发送重新连接、按新策略检查
	a.webhook.CloseIdleConnections()
	blocked := []map[string]string{}
	for _, c := range chs {
		if msg := a.channelPolicyError(comp, c); msg != "" {
			blocked = append(blocked, map[string]string{"id": c.ID, "name": c.Name, "reason": msg})
		}
	}
	v := settingsView(out)
	v["blocked_channels"] = blocked
	writeData(w, 200, v)
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "（无）"
	}
	return s
}

func (a *App) hSettings(w http.ResponseWriter, r *http.Request) error {
	s, err := a.settings()
	if err == nil {
		writeData(w, 200, settingsView(s))
	}
	return err
}

func (a *App) hUpdateSettings(w http.ResponseWriter, r *http.Request) error {
	// SNMP 账号不在这里设置：从第 1 阶段起统一在“凭据”页面管理
	var req struct {
		PollEvery     Duration `json:"poll_every"`
		RetentionDays int      `json:"retention_days"`
		Revision      uint64   `json:"revision"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.PollEvery != 0 && req.PollEvery.D() < time.Minute {
		return badRequest("poll_every", "轮询间隔至少 1 分钟（0 表示不自动轮询）")
	}
	if req.RetentionDays < 1 || req.RetentionDays > 365 {
		return badRequest("retention_days", "历史保留天数应在 1-365 之间")
	}
	var out Settings
	err := a.st.Update(func(tx *bolt.Tx) error {
		var s Settings
		if err := getJSON(tx, bSettings, "main", &s); err != nil {
			return err
		}
		if s.Revision != req.Revision {
			return ErrConflict
		}
		now := a.now()
		if req.PollEvery > 0 && (s.PollEvery == 0 || s.NextPollAt.After(now.Add(req.PollEvery.D()))) {
			s.NextPollAt = now.Add(req.PollEvery.D())
		}
		s.PollEvery, s.RetentionDays = req.PollEvery, req.RetentionDays
		s.Revision++
		out = s
		return putJSON(tx, bSettings, "main", s)
	})
	if err != nil {
		return err
	}
	writeData(w, 200, settingsView(out))
	return nil
}

func (a *App) tokenView(t APIToken) map[string]any {
	now := a.now()
	return map[string]any{"id": t.ID, "name": t.Name, "scope": t.Scope, "created_at": since(t.CreatedAt), "last_used_at": since(t.LastUsedAt),
		"expires_at": since(t.ExpiresAt), "expired": t.expired(now),
		"expiring": !t.ExpiresAt.IsZero() && !t.expired(now) && t.ExpiresAt.Sub(now) < tokenExpiringIn,
		"replaces": t.Replaces, "replaced_by": t.ReplacedBy}
}

func (a *App) hTokens(w http.ResponseWriter, r *http.Request) error {
	var ts []APIToken
	err := a.st.View(func(tx *bolt.Tx) error {
		var err error
		ts, err = listJSON[APIToken](tx, bTokens)
		return err
	})
	out := []map[string]any{}
	for _, t := range ts {
		out = append(out, a.tokenView(t))
	}
	if err == nil {
		writeData(w, 200, out)
	}
	return err
}

func (a *App) hCreateToken(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Name        string `json:"name"`
		Scope       string `json:"scope"`
		ExpiresDays int    `json:"expires_days"` // 0：不过期
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.ExpiresDays < 0 || req.ExpiresDays > MaxTokenDays {
		return badRequest("expires_days", "有效期应在 1-%d 天之间（0 表示不过期）", MaxTokenDays)
	}
	t, full, err := a.CreateToken(req.Name, req.Scope, req.ExpiresDays, actorOf(who(r)))
	if err != nil {
		return badRequest("", "%s", err.Error())
	}
	v := a.tokenView(t)
	v["token"] = full
	writeData(w, 201, v)
	return nil
}

// hRotateToken 更换令牌：返回只显示一次的新令牌；旧令牌在过渡期（overlap_hours，默认 24）后失效。
func (a *App) hRotateToken(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		OverlapHours *int `json:"overlap_hours"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	overlap := DefaultOverlap
	if req.OverlapHours != nil {
		// 先检查范围再换算（避免很大的数相乘溢出）
		if h := *req.OverlapHours; h < 0 || h > int(MaxTokenOverlap/time.Hour) {
			return badRequest("overlap_hours", "过渡期应在 0-%d 小时之间", int(MaxTokenOverlap/time.Hour))
		}
		overlap = time.Duration(*req.OverlapHours) * time.Hour
	}
	old, nt, full, err := a.RotateToken(r.PathValue("id"), overlap, actorOf(who(r)))
	switch {
	case errors.Is(err, ErrTokenRotated):
		return &apiError{Status: 409, Code: "conflict", Message: err.Error()}
	case err != nil:
		return err
	}
	v := a.tokenView(nt)
	v["token"] = full
	v["old"] = a.tokenView(old)
	writeData(w, 201, v)
	return nil
}

func (a *App) hDeleteToken(w http.ResponseWriter, r *http.Request) error {
	err := a.st.Update(func(tx *bolt.Tx) error {
		var t APIToken
		if err := getJSON(tx, bTokens, r.PathValue("id"), &t); err != nil {
			return err
		}
		if err := del(tx, bTokens, t.ID); err != nil {
			return err
		}
		return addAudit(tx, a.now(), actorOf(who(r)), "token.revoke", t.ID, "吊销 API 令牌 "+t.Name)
	})
	if err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}
