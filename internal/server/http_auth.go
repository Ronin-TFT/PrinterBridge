package server

import (
	"context"
	"crypto/subtle"
	"net"
	"net/http"
	"strings"
)

// 访问级别
type level int

const (
	levelRead    level = iota // 会话或任意 API 令牌
	levelOperate              // 会话或 operate 令牌：手动扫描、轮询、取消任务
	levelAdmin                // 只能用登录会话：修改配置
)

type principal struct {
	user    *User
	session *Session
	tok     string // 会话令牌（修改密码时保留当前会话）
	api     *APIToken
}

type ctxKey struct{}

func who(r *http.Request) *principal {
	p, _ := r.Context().Value(ctxKey{}).(*principal)
	return p
}

// sameOrigin：带有 Origin 头的请求必须来自本站（防止其他网站借用户浏览器发请求）。
func sameOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return o == scheme+"://"+r.Host
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (a *App) public(h func(http.ResponseWriter, *http.Request) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && !sameOrigin(r) {
			writeErr(w, &apiError{Status: 403, Code: "origin", Message: "请求来源不被允许"})
			return
		}
		if err := h(w, r); err != nil {
			a.handlerErr(w, r, err)
		}
	})
}

// authed 校验身份和权限；用会话（Cookie）发起的修改请求还要校验 CSRF 令牌。
func (a *App) authed(lv level, h func(http.ResponseWriter, *http.Request) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer, hasBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		cookie, cerr := r.Cookie(sessionCookie)
		hasCookie := cerr == nil && cookie.Value != ""
		var p principal
		switch {
		case hasBearer && hasCookie:
			writeErr(w, &apiError{Status: 400, Code: "ambiguous_auth", Message: "请求同时带有 Cookie 和 API 令牌，请只用一种"})
			return
		case hasBearer:
			t, err := a.CheckToken(strings.TrimSpace(bearer))
			if err != nil {
				writeErr(w, &apiError{Status: 401, Code: "unauthorized", Message: "API 令牌无效"})
				return
			}
			if lv == levelAdmin || (lv == levelOperate && t.Scope != ScopeOperate) {
				writeErr(w, &apiError{Status: 403, Code: "forbidden", Message: "该令牌没有执行此操作的权限"})
				return
			}
			p.api = &t
		case hasCookie:
			u, s, err := a.Session(cookie.Value)
			if err != nil {
				writeErr(w, &apiError{Status: 401, Code: "unauthorized", Message: "请先登录"})
				return
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				if !sameOrigin(r) || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(s.CSRF)) != 1 {
					writeErr(w, &apiError{Status: 403, Code: "csrf", Message: "页面已过期，请刷新后重试"})
					return
				}
			}
			p.user, p.session, p.tok = &u, &s, cookie.Value
		default:
			writeErr(w, &apiError{Status: 401, Code: "unauthorized", Message: "请先登录"})
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, &p))
		if err := h(w, r); err != nil {
			a.handlerErr(w, r, err)
		}
	})
}

func (a *App) setCookie(w http.ResponseWriter, tok string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: tok, Path: "/", HttpOnly: true, Secure: a.cfg.TLS(),
		SameSite: http.SameSiteStrictMode, MaxAge: maxAge,
	})
}
