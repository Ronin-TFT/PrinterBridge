package server

import (
	"net/http"
	"strconv"

	bolt "go.etcd.io/bbolt"
)

func (a *App) hAudit(w http.ResponseWriter, r *http.Request) error {
	limit := 200
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n <= MaxAudit {
		limit = n
	}
	var out []AuditEntry
	err := a.st.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bAudit).Cursor()
		for k, v := c.Last(); k != nil && len(out) < limit; k, v = c.Prev() {
			var e AuditEntry
			if err := jsonUnmarshal(v, &e); err != nil {
				return err
			}
			out = append(out, e)
		}
		return nil
	})
	if err == nil {
		writeData(w, 200, out)
	}
	return err
}
