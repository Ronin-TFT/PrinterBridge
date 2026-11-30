package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"strings"

	bolt "go.etcd.io/bbolt"
)

// 批量操作：在打印机列表中选中多台后，设置分组、暂停/恢复定时轮询、批准客户端队列。
//
// 先用 dry_run 预览：返回每台打印机会怎样变化（以及分组变化后会关闭的告警数）和它当前的 revision。
// 确认后带上预览返回的 revisions 再提交：只修改与预览时一致的打印机，期间被别人改过的标为 conflict、不修改，
// 这样实际修改的范围不会超出用户在预览中看到的。

const (
	maxBulk = 500

	BulkSetGroup = "set_group"
	BulkEnable   = "enable"
	BulkDisable  = "disable"
	BulkApprove  = "approve"
)

// 每台打印机的结果
const (
	BulkChange    = "change"    // 会修改（预览）/ 已修改
	BulkUnchanged = "unchanged" // 已经是目标状态
	BulkSkipped   = "skipped"   // 不适用（见 reason）
	BulkConflict  = "conflict"  // 预览之后被修改过，没有修改
	BulkNotFound  = "not_found" // 不存在或已移出清单
)

type bulkItem struct {
	ID           string `json:"id"`
	Name         string `json:"name,omitempty"`
	Result       string `json:"result"`
	From         string `json:"from,omitempty"`
	To           string `json:"to,omitempty"`
	Reason       string `json:"reason,omitempty"`
	AlertsClosed int    `json:"alerts_closed,omitempty"` // 分组变化后不再适用的规则的告警数
	Revision     uint64 `json:"revision,omitempty"`      // 预览时的 revision；执行后为新的 revision
	// Effect 是预览时的影响（设置分组时为会关闭的告警）的指纹：提交时影响变了（例如规则的分组被别人改了）就不修改
	Effect string `json:"effect,omitempty"`
}

type bulkResult struct {
	DryRun  bool           `json:"dry_run"`
	Action  string         `json:"action"`
	Items   []bulkItem     `json:"items"`
	Summary map[string]int `json:"summary"`
}

type bulkRequest struct {
	IDs       []string          `json:"ids"`
	Action    string            `json:"action"`
	Group     string            `json:"group"`
	DryRun    bool              `json:"dry_run"`
	Revisions map[string]uint64 `json:"revisions"`
	Effects   map[string]string `json:"effects"` // 预览返回的 effect（设置分组时必须带上）
}

func (req *bulkRequest) validate() error {
	switch req.Action {
	case BulkSetGroup:
		if err := checkText("group", req.Group, 32); err != nil {
			return err
		}
		req.Group = strings.TrimSpace(req.Group)
	case BulkEnable, BulkDisable, BulkApprove:
	default:
		return badRequest("action", "不支持的批量操作：%s", truncate(req.Action, 32))
	}
	if len(req.IDs) == 0 {
		return badRequest("ids", "请至少选择一台打印机")
	}
	if len(req.IDs) > maxBulk {
		return badRequest("ids", "一次最多操作 %d 台打印机", maxBulk)
	}
	seen := map[string]bool{}
	ids := req.IDs[:0:0]
	for _, id := range req.IDs {
		if id == "" || len(id) > 64 {
			return badRequest("ids", "打印机 ID 无效")
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	req.IDs = ids
	if !req.DryRun && req.Revisions == nil {
		return badRequest("revisions", "请先预览，再按预览结果提交")
	}
	return nil
}

// plan 计算一台打印机会怎样变化（不修改 p）。alerts 是按打印机分组的告警状态（只在设置分组时需要）。
func (req *bulkRequest) plan(p *PrinterRecord, rules []Rule, alerts map[string][]AlertState) bulkItem {
	it := bulkItem{ID: p.ID, Name: p.Name(), Revision: p.Revision}
	agent := endpointOf(p).Kind == EndpointAgentQueue
	switch req.Action {
	case BulkSetGroup:
		it.From, it.To = p.Group, req.Group
		if p.Group == req.Group {
			it.Result = BulkUnchanged
			return it
		}
		it.Result = BulkChange
		stale := staleStates(p, req.Group, rules, alerts[p.ID])
		for _, s := range stale {
			if s.State != AlertNormal {
				it.AlertsClosed++
			}
		}
		it.Effect = effectOf(stale)
	case BulkEnable, BulkDisable:
		want := req.Action == BulkEnable
		it.From, it.To = onOff(p.Enabled), onOff(want)
		switch {
		case agent:
			it.Result, it.Reason = BulkSkipped, "由客户端定时上报，没有服务器轮询"
		case p.Enabled == want:
			it.Result = BulkUnchanged
		default:
			it.Result = BulkChange
		}
	case BulkApprove:
		switch {
		case !agent:
			it.Result, it.Reason = BulkSkipped, "不是客户端上报的队列，不需要批准"
		case !p.Pending:
			it.Result = BulkUnchanged
		default:
			it.Result = BulkChange
		}
	}
	return it
}

func onOff(b bool) string {
	if b {
		return "定时轮询"
	}
	return "已暂停"
}

// effectOf 是要关闭的告警（按告警键和这次告警的 ID）的指纹。
func effectOf(states []AlertState) string {
	keys := make([]string, 0, len(states))
	for _, s := range states {
		keys = append(keys, s.Key+"\x00"+s.EpisodeID)
	}
	slices.Sort(keys)
	sum := sha256.Sum256([]byte(strings.Join(keys, "\x01")))
	return hex.EncodeToString(sum[:8])
}

// alertsByPrinter 读取一次全部告警状态，按打印机分组。
func alertsByPrinter(tx *bolt.Tx) (map[string][]AlertState, error) {
	states, err := listJSON[AlertState](tx, bAlerts)
	if err != nil {
		return nil, err
	}
	out := map[string][]AlertState{}
	for _, s := range states {
		out[s.PrinterID] = append(out[s.PrinterID], s)
	}
	return out, nil
}

// staleStates 返回打印机换到 group 后，不再适用的规则下它的告警状态。
func staleStates(p *PrinterRecord, group string, rules []Rule, states []AlertState) []AlertState {
	if len(states) == 0 {
		return nil
	}
	moved := *p
	moved.Group = group
	stale := map[string]bool{}
	for _, ru := range rules {
		if !ru.AppliesTo(&moved) {
			stale[ru.ID] = true
		}
	}
	var out []AlertState
	for _, s := range states {
		if stale[s.RuleID] {
			out = append(out, s)
		}
	}
	return out
}

// closeStates 删除告警状态（不算恢复），并一次取消它们尚未发出的通知。
func closeStates(tx *bolt.Tx, states []AlertState) error {
	eps := map[string]bool{}
	for _, s := range states {
		if err := del(tx, bAlerts, s.Key); err != nil {
			return err
		}
		if s.EpisodeID != "" {
			eps[s.EpisodeID] = true
		}
	}
	return cancelEpisodes(tx, eps)
}

// regroup 修改一台打印机的分组，并关闭不再适用的分组规则的告警（不算恢复）。
func regroup(tx *bolt.Tx, p *PrinterRecord, group string, rules []Rule) error {
	if group == p.Group {
		return nil
	}
	alerts, err := alertsByPrinter(tx)
	if err != nil {
		return err
	}
	stale := staleStates(p, group, rules, alerts[p.ID])
	p.Group = group
	return closeStates(tx, stale)
}

func (a *App) hBulkPrinters(w http.ResponseWriter, r *http.Request) error {
	var req bulkRequest
	if err := decode(r, &req); err != nil {
		return err
	}
	if err := req.validate(); err != nil {
		return err
	}
	res := bulkResult{DryRun: req.DryRun, Action: req.Action, Summary: map[string]int{}}
	actor := actorOf(who(r))
	run := a.st.Update
	if req.DryRun {
		run = a.st.View
	}
	err := run(func(tx *bolt.Tx) error {
		res.Items = res.Items[:0]
		rules, err := listJSON[Rule](tx, bRules)
		if err != nil {
			return err
		}
		var alerts map[string][]AlertState
		if req.Action == BulkSetGroup {
			if alerts, err = alertsByPrinter(tx); err != nil {
				return err
			}
		}
		var changed []string
		var closing []AlertState // 分组变化后要关闭的告警，最后一起关闭
		for _, id := range req.IDs {
			var p PrinterRecord
			if err := getJSON(tx, bPrinters, id, &p); err != nil || p.Archived {
				res.Items = append(res.Items, bulkItem{ID: id, Result: BulkNotFound})
				continue
			}
			it := req.plan(&p, rules, alerts)
			if !req.DryRun && it.Result == BulkChange {
				if rev, ok := req.Revisions[id]; !ok || rev != p.Revision {
					it.Result, it.Reason = BulkConflict, "预览之后被修改过，没有修改；请重新预览"
				} else if req.Action == BulkSetGroup && req.Effects[id] != it.Effect {
					it.Result, it.Reason = BulkConflict, "预览之后告警规则或告警变了，影响范围不同，没有修改；请重新预览"
				} else {
					switch req.Action {
					case BulkSetGroup:
						closing = append(closing, staleStates(&p, req.Group, rules, alerts[id])...)
						p.Group = req.Group
					case BulkEnable, BulkDisable:
						p.Enabled = req.Action == BulkEnable
					case BulkApprove:
						p.Pending = false
						if err := addAudit(tx, a.now(), actor, "printer.approve", id, "批准客户端队列 "+p.Name()+"（批量）"); err != nil {
							return err
						}
					}
					p.Revision++
					it.Revision = p.Revision
					if err := putJSON(tx, bPrinters, id, p); err != nil {
						return err
					}
					changed = append(changed, p.Name())
				}
			}
			res.Items = append(res.Items, it)
		}
		if err := closeStates(tx, closing); err != nil {
			return err
		}
		if len(changed) > 0 && req.Action != BulkApprove {
			return addAudit(tx, a.now(), actor, "printer.bulk", "", bulkDetail(req, changed))
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, it := range res.Items {
		res.Summary[it.Result]++
	}
	writeData(w, 200, res)
	return nil
}

func bulkDetail(req bulkRequest, names []string) string {
	var what string
	switch req.Action {
	case BulkSetGroup:
		if req.Group == "" {
			what = "清除分组"
		} else {
			what = "分组设为 " + req.Group
		}
	case BulkEnable:
		what = "恢复定时轮询"
	case BulkDisable:
		what = "暂停定时轮询"
	}
	list := strings.Join(names[:min(len(names), 10)], "、")
	if len(names) > 10 {
		list += " 等"
	}
	return fmt.Sprintf("批量%s：%d 台（%s）", what, len(names), list)
}

// pollKey 是轮询指定打印机的去重键：同一组打印机的轮询只排队一次。
func pollKey(ids []string) string {
	if len(ids) == 1 {
		return "poll:" + ids[0]
	}
	s := slices.Clone(ids)
	slices.Sort(s)
	sum := sha256.Sum256([]byte(strings.Join(s, "\x00")))
	return "poll:sel:" + hex.EncodeToString(sum[:8])
}

// selectedPollIDs 检查要轮询的打印机：去掉重复的、不存在的和客户端上报的队列（服务器不能主动读取）。
func (a *App) selectedPollIDs(ids []string) ([]string, int, error) {
	if len(ids) > maxBulk {
		return nil, 0, badRequest("printer_ids", "一次最多轮询 %d 台打印机", maxBulk)
	}
	var out []string
	skipped := 0
	seen := map[string]bool{}
	err := a.st.View(func(tx *bolt.Tx) error {
		for _, id := range ids {
			if seen[id] {
				continue
			}
			seen[id] = true
			var p PrinterRecord
			if getJSON(tx, bPrinters, id, &p) != nil || p.Archived || endpointOf(&p).Kind == EndpointAgentQueue {
				skipped++
				continue
			}
			out = append(out, id)
		}
		return nil
	})
	return out, skipped, err
}
