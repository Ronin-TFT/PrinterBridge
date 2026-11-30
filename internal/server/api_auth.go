package server

import (
	"crypto/subtle"
	"errors"
	"net/http"
)

func (a *App) hSetupStatus(w http.ResponseWriter, r *http.Request) error {
	tok, path := a.SetupInfo()
	writeData(w, 200, map[string]any{"required": tok != "", "token_file": path})
	return nil
}

func (a *App) hSetup(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		SetupToken string `json:"setup_token"`
		Username   string `json:"username"`
		Password   string `json:"password"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	ip := clientIP(r)
	if !a.logins.Allowed(a.now(), "setup:"+ip) {
		return &apiError{Status: 429, Code: "locked", Message: "尝试次数过多，请 5 分钟后再试"}
	}
	u, err := a.Setup(req.SetupToken, req.Username, req.Password)
	if err != nil {
		a.logins.Fail(a.now(), "setup:"+ip)
		return badRequest("", "%s", err.Error())
	}
	tok, csrf, err := a.newSession(u.ID, u.Hash)
	if err != nil {
		return err
	}
	a.setCookie(w, tok, int(sessionMax.Seconds()))
	a.log.Info("已创建管理员", "user", u.Username)
	writeData(w, 201, map[string]any{"user": userView(u), "csrf": csrf})
	return nil
}

func (a *App) hLogin(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	now := a.now()
	keys := []string{"ip:" + clientIP(r), "user:" + normUsername(req.Username)}
	if !a.logins.Allowed(now, keys...) {
		return &apiError{Status: 429, Code: "locked", Message: "登录失败次数过多，请 5 分钟后再试"}
	}
	u, tok, csrf, err := a.Login(req.Username, req.Password)
	if err != nil {
		a.logins.Fail(now, keys...)
		if errors.Is(err, errBadLogin) {
			return &apiError{Status: 401, Code: "bad_login", Message: err.Error()}
		}
		return err
	}
	a.logins.Success(keys[1])
	a.setCookie(w, tok, int(sessionMax.Seconds()))
	writeData(w, 200, map[string]any{"user": userView(u), "csrf": csrf})
	return nil
}

func (a *App) hLogout(w http.ResponseWriter, r *http.Request) error {
	if c, err := r.Cookie(sessionCookie); err == nil {
		// 只有带着正确 CSRF 令牌才注销，防止其他网站强制注销
		if _, s, err := a.Session(c.Value); err == nil &&
			subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(s.CSRF)) == 1 {
			a.Logout(c.Value)
		}
	}
	a.setCookie(w, "", -1)
	w.WriteHeader(204)
	return nil
}

func userView(u User) map[string]any {
	return map[string]any{"id": u.ID, "username": u.Username, "role": u.Role}
}

func (a *App) hMe(w http.ResponseWriter, r *http.Request) error {
	p := who(r)
	if p.user == nil {
		writeData(w, 200, map[string]any{"token": p.api.Name, "scope": p.api.Scope})
		return nil
	}
	writeData(w, 200, map[string]any{"user": userView(*p.user), "csrf": p.session.CSRF})
	return nil
}

func (a *App) hPassword(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Current string `json:"current_password"`
		New     string `json:"new_password"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	p := who(r)
	if err := a.ChangePassword(p.user.ID, req.Current, req.New, p.tok); err != nil {
		if errors.Is(err, ErrNotFound) {
			return err
		}
		return badRequest("", "%s", err.Error())
	}
	w.WriteHeader(204)
	return nil
}
