package server

import (
	"net/http"
	"sort"
	"time"

	bolt "go.etcd.io/bbolt"
)

func (a *App) hDashboard(w http.ResponseWriter, r *http.Request) error {
	ps, err := a.listPrinters()
	if err != nil {
		return err
	}
	counts := map[string]int{"total": len(ps), ReachReachable: 0, ReachUnreachable: 0, ReachUnknown: 0,
		QualityPartial: 0, QualityDetectedOnly: 0, "review": 0, "pending": 0}
	type lowItem struct {
		PrinterID string `json:"printer_id"`
		Printer   string `json:"printer"`
		Address   string `json:"address"`
		Supply    string `json:"supply"`
		Color     string `json:"color"`
		Percent   int    `json:"percent"`
	}
	low := []lowItem{}
	for _, p := range ps {
		counts[p.Reachability]++
		if p.DataQuality == QualityPartial || p.DataQuality == QualityDetectedOnly {
			counts[p.DataQuality]++
		}
		if p.IdentityReview {
			counts["review"]++
		}
		if p.Pending {
			counts["pending"]++
		}
		for _, s := range p.Supplies {
			if s.Low {
				low = append(low, lowItem{p.ID, p.Name, p.Address, s.Name, s.Color, s.Percent})
			}
		}
	}
	sort.Slice(low, func(i, j int) bool { return low[i].Percent < low[j].Percent })
	alerts, err := a.activeAlerts()
	if err != nil {
		return err
	}
	jobs, _ := a.ListJobs(5, "", "")
	s, _ := a.settings()
	failedDeliveries := 0
	_ = a.st.View(func(tx *bolt.Tx) error {
		// 按创建时间倒序，只读最近 24 小时的通知
		since := a.now().Add(-24 * time.Hour)
		c := tx.Bucket(bOutboxTime).Cursor()
		for k, v := c.Last(); k != nil && keyTime(k).After(since); k, v = c.Prev() {
			var d Delivery
			if getJSON(tx, bOutbox, string(v), &d) == nil && d.State == DeliveryFailed {
				failedDeliveries++
			}
		}
		return nil
	})
	if jobs == nil {
		jobs = []Job{}
	}
	writeData(w, 200, map[string]any{
		"counts": counts, "low_supplies": low, "alerts": alerts, "jobs": jobs,
		"next_poll_at": since(s.NextPollAt), "poll_every": s.PollEvery, "failed_deliveries": failedDeliveries,
	})
	return nil
}
