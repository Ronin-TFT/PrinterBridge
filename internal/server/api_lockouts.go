package server

import (
	"net/http"

	bolt "go.etcd.io/bbolt"
)

func (a *App) hLockouts(w http.ResponseWriter, r *http.Request) error {
	var out []map[string]any
	err := a.st.View(func(tx *bolt.Tx) error {
		los, err := listJSON[Lockout](tx, bLockouts)
		for _, lo := range los {
			v := map[string]any{"device_id": lo.DeviceID, "account_key": lo.AccountKey, "failures": lo.Failures,
				"cooldown_until": lo.CooldownUntil, "last_failure_at": lo.LastFailureAt,
				"cooling": a.now().Before(lo.CooldownUntil)}
			var p PrinterRecord
			if getJSON(tx, bPrinters, lo.DeviceID, &p) == nil {
				v["printer_name"] = printerLabel(&p)
			}
			out = append(out, v)
		}
		return err
	})
	if err == nil {
		writeData(w, 200, out)
	}
	return err
}

func (a *App) hResetLockout(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		DeviceID   string `json:"device_id"`
		AccountKey string `json:"account_key"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.DeviceID == "" || req.AccountKey == "" {
		return badRequest("device_id", "缺少设备或账号")
	}
	if err := a.resetLockout(r.Context(), req.DeviceID, req.AccountKey, actorOf(who(r))); err != nil {
		return err
	}
	writeData(w, 200, map[string]any{"ok": true})
	return nil
}
