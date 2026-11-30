package server

import (
	"net/http"
	"sort"

	bolt "go.etcd.io/bbolt"
)

type maintView struct {
	MaintWindow
	Active bool `json:"active"` // 此刻是否生效（已启用且在时间范围内）
}

func (a *App) hMaintWindows(w http.ResponseWriter, r *http.Request) error {
	var ws []MaintWindow
	err := a.st.View(func(tx *bolt.Tx) error {
		var err error
		ws, err = listJSON[MaintWindow](tx, bMaint)
		return err
	})
	if err != nil {
		return err
	}
	now := a.now()
	out := []maintView{}
	for _, m := range ws {
		out = append(out, maintView{m, m.Enabled && m.ActiveAt(now)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeData(w, 200, out)
	return nil
}

type maintReq struct {
	MaintWindow
}

func (a *App) hCreateMaint(w http.ResponseWriter, r *http.Request) error {
	var req maintReq
	if err := decode(r, &req); err != nil {
		return err
	}
	m := req.MaintWindow
	m.ID, m.Revision = newID("mw"), 1
	if err := m.Validate(); err != nil {
		return err
	}
	actor := actorOf(who(r))
	err := a.st.Update(func(tx *bolt.Tx) error {
		if tx.Bucket(bMaint).Stats().KeyN >= maxMaintWindows {
			return badRequest("name", "维护时段最多 %d 个", maxMaintWindows)
		}
		if err := addAudit(tx, a.now(), actor, "maintenance.create", m.ID, m.Name); err != nil {
			return err
		}
		return putJSON(tx, bMaint, m.ID, m)
	})
	if err != nil {
		return err
	}
	a.kickDispatcher() // 新时段可能立即生效：让发件箱重新检查待发的离线通知
	writeData(w, 201, maintView{m, m.Enabled && m.ActiveAt(a.now())})
	return nil
}

func (a *App) hUpdateMaint(w http.ResponseWriter, r *http.Request) error {
	var req maintReq
	if err := decode(r, &req); err != nil {
		return err
	}
	id := r.PathValue("id")
	actor := actorOf(who(r))
	var out MaintWindow
	err := a.st.Update(func(tx *bolt.Tx) error {
		var cur MaintWindow
		if err := getJSON(tx, bMaint, id, &cur); err != nil {
			return err
		}
		if cur.Revision != req.Revision {
			return ErrConflict
		}
		m := req.MaintWindow
		m.ID, m.Revision = id, cur.Revision+1
		if err := m.Validate(); err != nil {
			return err
		}
		out = m
		if err := addAudit(tx, a.now(), actor, "maintenance.update", m.ID, m.Name); err != nil {
			return err
		}
		return putJSON(tx, bMaint, m.ID, m)
	})
	if err != nil {
		return err
	}
	a.kickDispatcher()
	writeData(w, 200, maintView{out, out.Enabled && out.ActiveAt(a.now())})
	return nil
}

func (a *App) hDeleteMaint(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	actor := actorOf(who(r))
	err := a.st.Update(func(tx *bolt.Tx) error {
		var cur MaintWindow
		if err := getJSON(tx, bMaint, id, &cur); err != nil {
			return err
		}
		if err := addAudit(tx, a.now(), actor, "maintenance.delete", id, cur.Name); err != nil {
			return err
		}
		return del(tx, bMaint, id)
	})
	if err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}
