package server

import (
	"net/http"
)

func (a *App) hSystem(w http.ResponseWriter, r *http.Request) error {
	out := map[string]any{"version": Version, "started_at": since(startedAt), "listen": a.cfg.Server.Listen, "tls": a.cfg.TLS()}
	if !a.certEnd.IsZero() {
		out["tls_expires_at"] = a.certEnd.UTC()
	}
	ready, checks := a.readiness(r.Context())
	out["ready"], out["checks"] = ready, checks
	if m := a.maint.get(); m != nil {
		out["maintenance"] = m
	}
	writeData(w, 200, out)
	return nil
}
