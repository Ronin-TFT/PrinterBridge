package server

import (
	"net/http"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

func (a *App) hTargets(w http.ResponseWriter, r *http.Request) error {
	var ts []ScanTarget
	err := a.st.View(func(tx *bolt.Tx) error {
		var err error
		ts, err = listJSON[ScanTarget](tx, bTargets)
		return err
	})
	if ts == nil {
		ts = []ScanTarget{}
	}
	if err == nil {
		writeData(w, 200, ts)
	}
	return err
}

type targetReq struct {
	Name     string   `json:"name"`
	CIDRs    []string `json:"cidrs"`
	Every    Duration `json:"every"`
	Enabled  bool     `json:"enabled"`
	Revision uint64   `json:"revision"`
}

func (req *targetReq) validate() error {
	if strings.TrimSpace(req.Name) == "" {
		return badRequest("name", "请填写名称")
	}
	if err := checkText("name", req.Name, 64); err != nil {
		return err
	}
	cidrs, _, err := ValidateCIDRs(req.CIDRs)
	if err != nil {
		return badRequest("cidrs", "%s", err.Error())
	}
	req.CIDRs = cidrs
	if req.Every != 0 && req.Every.D() < time.Hour {
		return badRequest("every", "定时扫描间隔至少 1 小时（0 表示只手动扫描）")
	}
	return nil
}

func (a *App) hCreateTarget(w http.ResponseWriter, r *http.Request) error {
	var req targetReq
	if err := decode(r, &req); err != nil {
		return err
	}
	if err := req.validate(); err != nil {
		return err
	}
	t := ScanTarget{ID: newID("t"), Name: strings.TrimSpace(req.Name), CIDRs: req.CIDRs, Every: req.Every,
		Enabled: req.Enabled, Revision: 1}
	if t.Enabled && t.Every > 0 {
		t.NextDueAt = a.now() // 保存后马上扫描一次
	}
	if err := a.st.Update(func(tx *bolt.Tx) error { return putJSON(tx, bTargets, t.ID, t) }); err != nil {
		return err
	}
	writeData(w, 201, t)
	return nil
}

func (a *App) hUpdateTarget(w http.ResponseWriter, r *http.Request) error {
	var req targetReq
	if err := decode(r, &req); err != nil {
		return err
	}
	if err := req.validate(); err != nil {
		return err
	}
	var out ScanTarget
	err := a.st.Update(func(tx *bolt.Tx) error {
		var t ScanTarget
		if err := getJSON(tx, bTargets, r.PathValue("id"), &t); err != nil {
			return err
		}
		if t.Revision != req.Revision {
			return ErrConflict
		}
		wasScheduled := t.Enabled && t.Every > 0
		t.Name, t.CIDRs, t.Every, t.Enabled = strings.TrimSpace(req.Name), req.CIDRs, req.Every, req.Enabled
		if t.Enabled && t.Every > 0 && (!wasScheduled || t.NextDueAt.After(a.now().Add(t.Every.D()))) {
			t.NextDueAt = a.now().Add(t.Every.D())
		}
		t.Revision++
		out = t
		return putJSON(tx, bTargets, t.ID, t)
	})
	if err != nil {
		return err
	}
	writeData(w, 200, out)
	return nil
}

func (a *App) hDeleteTarget(w http.ResponseWriter, r *http.Request) error {
	err := a.st.Update(func(tx *bolt.Tx) error {
		var t ScanTarget
		if err := getJSON(tx, bTargets, r.PathValue("id"), &t); err != nil {
			return err
		}
		return del(tx, bTargets, t.ID)
	})
	if err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (a *App) hPreviewTarget(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		CIDRs []string `json:"cidrs"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	cidrs, n, err := ValidateCIDRs(req.CIDRs)
	if err != nil {
		return badRequest("cidrs", "%s", err.Error())
	}
	writeData(w, 200, map[string]any{"cidrs": cidrs, "hosts": n})
	return nil
}
