package server

import (
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

func (a *App) hRules(w http.ResponseWriter, r *http.Request) error {
	var rules []Rule
	err := a.st.View(func(tx *bolt.Tx) error {
		var err error
		rules, err = listJSON[Rule](tx, bRules)
		return err
	})
	sort.Slice(rules, func(i, j int) bool { return rules[i].Kind > rules[j].Kind })
	if err == nil {
		writeData(w, 200, rules)
	}
	return err
}

// ruleReq 是创建和修改规则的请求。
type ruleReq struct {
	Kind        string   `json:"kind"` // 只在创建时使用
	Name        string   `json:"name"`
	Enabled     bool     `json:"enabled"`
	Threshold   int      `json:"threshold"`
	Clear       int      `json:"clear"`
	ForSamples  int      `json:"for_samples"`
	RepeatEvery Duration `json:"repeat_every"`
	Recovery    bool     `json:"recovery"`
	ChannelIDs  []string `json:"channel_ids"`
	Groups      []string `json:"groups"`
	Faults      []string `json:"faults"` // 只用于 fault 规则；为空表示全部
	Revision    uint64   `json:"revision"`
}

const maxRules = 50

// applyRule 检查请求并写入规则（不含 ID、类型、版本）。
func applyRule(tx *bolt.Tx, ru *Rule, req ruleReq) error {
	if strings.TrimSpace(req.Name) == "" {
		return badRequest("name", "请填写名称")
	}
	if err := checkText("name", req.Name, 64); err != nil {
		return err
	}
	if req.ForSamples < 1 || req.ForSamples > 20 {
		return badRequest("for_samples", "连续次数应在 1-20 之间")
	}
	if req.RepeatEvery != 0 && req.RepeatEvery.D() < 10*time.Minute {
		return badRequest("repeat_every", "提醒间隔至少 10 分钟（0 表示不重复提醒）")
	}
	if ru.Kind == RuleSupplyLow && (req.Threshold < 0 || req.Threshold >= req.Clear || req.Clear > 100) {
		return badRequest("threshold", "告警线应小于恢复线，且都在 0-100 之间")
	}
	groups, err := normGroups(req.Groups)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	var chs []string
	for _, id := range req.ChannelIDs {
		var ch Channel
		if getJSON(tx, bChannels, id, &ch) != nil {
			return badRequest("channel_ids", "通知渠道不存在")
		}
		if !seen[id] {
			seen[id] = true
			chs = append(chs, id)
		}
	}
	ru.Name, ru.Enabled, ru.ForSamples, ru.RepeatEvery, ru.Recovery, ru.ChannelIDs, ru.Groups =
		strings.TrimSpace(req.Name), req.Enabled, req.ForSamples, req.RepeatEvery, req.Recovery, chs, groups
	if ru.Kind == RuleSupplyLow {
		ru.Threshold, ru.Clear = req.Threshold, req.Clear
	} else {
		ru.Threshold, ru.Clear = 0, 0
	}
	ru.Faults = nil
	if ru.Kind == RuleFault {
		for _, f := range model.AllFaults { // 按固定顺序保存，去重
			if slices.Contains(req.Faults, f) {
				ru.Faults = append(ru.Faults, f)
			}
		}
		for _, f := range req.Faults {
			if !model.ValidFault(f) {
				return badRequest("faults", "未知的故障类型 %q", f)
			}
		}
	}
	return nil
}

// reconcileRule 在规则修改后清理告警状态：规则停用时关闭它的所有告警（不算“恢复”）；
// 不再适用的打印机（分组不匹配、已删除）上的告警关闭；其余尚未触发的计数清零。
func reconcileRule(tx *bolt.Tx, ru Rule) error {
	printers := map[string]*PrinterRecord{}
	ps, err := listJSON[PrinterRecord](tx, bPrinters)
	if err != nil {
		return err
	}
	for i := range ps {
		printers[ps[i].ID] = &ps[i]
	}
	return deleteAlertStates(tx, func(s AlertState) bool {
		if s.RuleID != ru.ID {
			return false
		}
		p := printers[s.PrinterID]
		return !ru.Enabled || p == nil || !ru.AppliesTo(p) || s.State != AlertFiring ||
			(ru.Kind == RuleFault && !ru.WatchesFault(s.Subject)) // 不再关注的故障：关闭（不算恢复）
	})
}

func (a *App) hCreateRule(w http.ResponseWriter, r *http.Request) error {
	var req ruleReq
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Kind != RuleSupplyLow && req.Kind != RuleOffline && req.Kind != RuleFault {
		return badRequest("kind", "规则类型应为 supply_low、offline 或 fault")
	}
	ru := Rule{ID: newID("r"), Kind: req.Kind, Revision: 1}
	actor := actorOf(who(r))
	err := a.st.Update(func(tx *bolt.Tx) error {
		if tx.Bucket(bRules).Stats().KeyN >= maxRules {
			return badRequest("name", "规则最多 %d 条", maxRules)
		}
		if err := applyRule(tx, &ru, req); err != nil {
			return err
		}
		if err := addAudit(tx, a.now(), actor, "rule.create", ru.ID, ru.Name); err != nil {
			return err
		}
		return putJSON(tx, bRules, ru.ID, ru)
	})
	if err != nil {
		return err
	}
	writeData(w, 201, ru)
	return nil
}

func (a *App) hUpdateRule(w http.ResponseWriter, r *http.Request) error {
	var req ruleReq
	if err := decode(r, &req); err != nil {
		return err
	}
	var out Rule
	actor := actorOf(who(r))
	err := a.st.Update(func(tx *bolt.Tx) error {
		var ru Rule
		if err := getJSON(tx, bRules, r.PathValue("id"), &ru); err != nil {
			return err
		}
		if ru.Revision != req.Revision {
			return ErrConflict
		}
		if err := applyRule(tx, &ru, req); err != nil {
			return err
		}
		ru.Revision++
		out = ru
		if err := putJSON(tx, bRules, ru.ID, ru); err != nil {
			return err
		}
		if err := addAudit(tx, a.now(), actor, "rule.update", ru.ID, ru.Name); err != nil {
			return err
		}
		return reconcileRule(tx, ru)
	})
	if err != nil {
		return err
	}
	writeData(w, 200, out)
	return nil
}

// hDeleteRule 删除规则：关闭它的告警，取消它所有尚未发出的通知（包括恢复通知）。
func (a *App) hDeleteRule(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	actor := actorOf(who(r))
	err := a.st.Update(func(tx *bolt.Tx) error {
		var ru Rule
		if err := getJSON(tx, bRules, id, &ru); err != nil {
			return err
		}
		if err := deleteAlertStates(tx, func(s AlertState) bool { return s.RuleID == id }); err != nil {
			return err
		}
		if err := updatePending(tx, func(d *Delivery) bool {
			rid := d.RuleID
			if rid == "" {
				var ev AlertEvent
				if findEvent(tx, d.EventID, &ev) == nil {
					rid = ev.RuleID
				}
			}
			if rid != id {
				return false
			}
			d.State, d.LastError = DeliveryCancelled, "告警规则已删除"
			return true
		}); err != nil {
			return err
		}
		if err := addAudit(tx, a.now(), actor, "rule.delete", id, ru.Name); err != nil {
			return err
		}
		return del(tx, bRules, id)
	})
	if err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

type alertView struct {
	AlertState
	RuleName      string `json:"rule_name"`
	RuleKind      string `json:"rule_kind"`
	PrinterName   string `json:"printer_name"`
	PrinterIP     string `json:"printer_ip"`
	PrinterGroup  string `json:"printer_group,omitempty"`
	InMaintenance bool   `json:"in_maintenance"`
	// Notify 说明通知是否发出、为什么没有发出（只给管理员）
	Notify *alertNotify `json:"notify,omitempty"`
}

func (a *App) activeAlerts() ([]alertView, error) { return a.alertViews(false) }

func (a *App) alertViews(explain bool) ([]alertView, error) {
	out := []alertView{}
	err := a.st.View(func(tx *bolt.Tx) error {
		states, err := listJSON[AlertState](tx, bAlerts)
		if err != nil {
			return err
		}
		maint, err := loadMaint(tx)
		if err != nil {
			return err
		}
		now := a.now()
		var uses map[string]channelUse
		var byEp map[string]*deliveryStats
		var complete = true
		var cutoff time.Time
		if explain {
			if uses, err = a.channelUses(tx); err != nil {
				return err
			}
			eps := map[string]bool{}
			var since time.Time
			for _, s := range states {
				if s.State == AlertFiring && s.EpisodeID != "" {
					eps[s.EpisodeID] = true
					if since.IsZero() || s.FiredAt.Before(since) {
						since = s.FiredAt
					}
				}
			}
			if len(eps) > 0 {
				// 留一点余量：通知在告警开始的同一事务中创建，时间可能略早于记录的开始时间
				byEp, complete, cutoff = episodeStats(tx, eps, since.Add(-time.Minute), notifyScan)
			}
		}
		for _, s := range states {
			if s.State != AlertFiring {
				continue
			}
			v := alertView{AlertState: s}
			var ru Rule
			found := getJSON(tx, bRules, s.RuleID, &ru) == nil
			if found {
				v.RuleName, v.RuleKind = ru.Name, ru.Kind
			}
			var p PrinterRecord
			if getJSON(tx, bPrinters, s.PrinterID, &p) == nil {
				v.PrinterName, v.PrinterIP, v.PrinterGroup = p.Name(), p.Address, p.Group
				v.InMaintenance = maint.covers(&p, now)
			}
			if explain {
				rp := &ru
				if !found {
					rp = nil
				}
				partial := !complete && s.FiredAt.Add(-time.Minute).Before(cutoff)
				n := explainAlert(s, rp, v.InMaintenance, uses, byEp[s.EpisodeID], partial, now)
				v.Notify = &n
			}
			out = append(out, v)
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].FiredAt.After(out[j].FiredAt) })
	return out, err
}

func (a *App) hAlerts(w http.ResponseWriter, r *http.Request) error {
	p := who(r)
	al, err := a.alertViews(p != nil && p.user != nil) // 通知说明里有渠道名称和发送错误，只给登录的管理员
	if err == nil {
		writeData(w, 200, al)
	}
	return err
}

func (a *App) recentEvents(limit int) ([]AlertEvent, error) {
	out := []AlertEvent{}
	err := a.st.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bEvents).Cursor()
		for k, v := c.Last(); k != nil && len(out) < limit; k, v = c.Prev() {
			var ev AlertEvent
			if jsonUnmarshal(v, &ev) == nil {
				out = append(out, ev)
			}
		}
		return nil
	})
	return out, err
}

func (a *App) hAlertEvents(w http.ResponseWriter, r *http.Request) error {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	evs, err := a.recentEvents(limit)
	if err == nil {
		writeData(w, 200, evs)
	}
	return err
}
