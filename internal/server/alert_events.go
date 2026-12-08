package server

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// evaluate 按所有启用的规则评估一台打印机，写入状态、事件和通知，返回产生的事件数。
// faultObs 是一次轮询读到的设备故障状态。
type faultObs struct {
	known   bool                // 本次写入了新的快照（否则故障规则不触发也不解除，并清零连续计数）
	faults  []string            // 读到的故障代码（任何一个来源报告的都算，包括状态读得不完整的来源）
	reports []model.FaultReport // 各来源完整读到的故障状态
}

// evidence 根据本次观测更新某种故障的证据（仍报告这种故障、尚未被确认解除的来源）：
// 本次报告它的来源加入；完整读到状态且没有报告它的来源移除；没读到状态的来源保持原样。
func (f *faultObs) evidence(prev []string, code string) []string {
	var out []string
	for _, src := range prev {
		i := slices.IndexFunc(f.reports, func(r model.FaultReport) bool { return string(r.Source) == src })
		if i >= 0 && !slices.Contains(f.reports[i].Faults, code) {
			continue // 这个来源确认已解除
		}
		out = append(out, src)
	}
	for _, r := range f.reports {
		if slices.Contains(r.Faults, code) && !slices.Contains(out, string(r.Source)) {
			out = append(out, string(r.Source))
		}
	}
	return out
}

// fo 为 nil 表示扫描观测：扫描只做识别，故障规则完全不处理（不清零连续计数）。
func (a *App) evaluate(tx *bolt.Tx, rec *PrinterRecord, failed, evalOffline bool, ups []slotUpdate, fo *faultObs, now time.Time) (int, error) {
	if rec.Pending {
		return 0, nil // 待批准的客户端队列：只记录数据，不告警
	}
	rules, err := listJSON[Rule](tx, bRules)
	if err != nil {
		return 0, err
	}
	maint, err := loadMaint(tx)
	if err != nil {
		return 0, err
	}
	inMaint := maint.covers(rec, now)
	events := 0
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		if !r.AppliesTo(rec) {
			// 打印机已不属于规则的分组（例如刚改了分组）：关闭它在这台打印机上的告警（不算恢复）
			if err := deleteAlertStatesPrefix(tx, alertKey(r.ID, rec.ID, "")); err != nil {
				return events, err
			}
			continue
		}
		switch r.Kind {
		case RuleOffline:
			if !evalOffline {
				continue
			}
			s, v := SampleGood, 0
			if failed {
				s, v = SampleBad, rec.FailureCount
				if inMaint {
					// 维护时段：连不上是预期的，不计入连续失败（连通状态本身照常记录）
					s = SampleUnknown
				}
			}
			n, err := a.step(tx, r, rec, "", "", s, v, now, inMaint)
			if err != nil {
				return events, err
			}
			events += n
		case RuleSupplyLow:
			seen := map[string]bool{}
			for _, u := range ups {
				if !AlertEligible(u.Supply.Type, u.Supply.Color) {
					continue
				}
				seen[u.SlotID] = true
				n, err := a.step(tx, r, rec, u.SlotID, u.Name, SupplySample(r, u.Supply.Percent), u.Supply.Percent, now, false)
				if err != nil {
					return events, err
				}
				events += n
			}
			n, err := a.unobserved(tx, r, rec, seen, now)
			if err != nil {
				return events, err
			}
			events += n
		case RuleFault:
			if fo == nil {
				continue
			}
			for _, code := range model.AllFaults {
				if !r.WatchesFault(code) {
					continue
				}
				key := alertKey(r.ID, rec.ID, code)
				var prev AlertState
				hasPrev := getJSON(tx, bAlerts, key, &prev) == nil
				ev := prev.Evidence
				s := SampleUnknown
				if fo.known && !inMaint { // 维护时段（如正在换纸、检修）：不计入，已在告警的保持
					ev = fo.evidence(prev.Evidence, code)
					switch {
					case slices.Contains(fo.faults, code):
						s = SampleBad
					case len(ev) == 0 && len(fo.reports) > 0:
						// 之前报告过这种故障的来源都完整读到、且都不再报告：确实已解除
						s = SampleGood
					}
				}
				if s != SampleBad && !hasPrev {
					continue // 没有这种故障、也没有进行中的告警：不建记录
				}
				n, err := a.step(tx, r, rec, code, model.FaultNames[code], s, 0, now, inMaint)
				if err != nil {
					return events, err
				}
				events += n
				if !slices.Equal(ev, prev.Evidence) {
					var st AlertState
					if getJSON(tx, bAlerts, key, &st) == nil {
						st.Evidence = ev
						if err := putJSON(tx, bAlerts, key, st); err != nil {
							return events, err
						}
					}
				}
			}
		}
	}
	return events, nil
}

// unobserved 处理本次没有读数的告警对象（采集失败、只识别到设备、耗材没出现）：
// 连续计数清零（“连续 N 次”必须真的连续），已在告警的保持不变；
// 耗材位置已被替换或删除时关闭告警，并取消还没发出的通知。
func (a *App) unobserved(tx *bolt.Tx, r Rule, rec *PrinterRecord, seen map[string]bool, now time.Time) (int, error) {
	prefix := []byte(alertKey(r.ID, rec.ID, ""))
	var states []AlertState
	c := tx.Bucket(bAlerts).Cursor()
	for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
		var st AlertState
		if jsonUnmarshal(v, &st) == nil && !seen[st.Subject] {
			states = append(states, st)
		}
	}
	events := 0
	for _, st := range states {
		var slot *SupplySlot
		for i := range rec.Slots {
			if rec.Slots[i].ID == st.Subject {
				slot = &rec.Slots[i]
			}
		}
		if slot == nil || slot.Missing >= SlotRetireAfter {
			if err := cancelEpisode(tx, st.EpisodeID); err != nil {
				return events, err
			}
			if err := del(tx, bAlerts, st.Key); err != nil {
				return events, err
			}
			continue
		}
		n, err := a.step(tx, r, rec, st.Subject, "", SampleUnknown, st.Value, now, false)
		if err != nil {
			return events, err
		}
		events += n
	}
	return events, nil
}

func alertKey(ruleID, printerID, subject string) string {
	return ruleID + "/" + printerID + "/" + subject
}

// step 对一个告警对象执行一次状态转换。muteReminders 为 true 时（维护时段内的离线规则）不发提醒。
func (a *App) step(tx *bolt.Tx, r Rule, rec *PrinterRecord, subject, subjectName string, s Sample, v int, now time.Time, muteReminders bool) (int, error) {
	key := alertKey(r.ID, rec.ID, subject)
	var prev AlertState
	if err := getJSON(tx, bAlerts, key, &prev); err != nil && !errors.Is(err, ErrNotFound) {
		return 0, err
	}
	prev.Key, prev.RuleID, prev.PrinterID, prev.Subject = key, r.ID, rec.ID, subject
	if subjectName != "" {
		prev.SubjectName = subjectName
	}
	next, kinds := EvaluateRule(r, prev, s, v, now)
	var unsent map[string]bool // 告警通知还没发出就被取消的渠道：这些渠道也不发恢复通知
	if prev.State == AlertFiring && next.State != AlertFiring {
		// 告警结束：还没发出去的告警和提醒不必再发（不论是否发送恢复通知）
		var err error
		if unsent, err = cancelEpisodeUnsent(tx, prev.EpisodeID); err != nil {
			return 0, err
		}
		for _, ch := range prev.Unsent {
			unsent[ch] = true
		}
	}
	kinds = damp(&prev, &next, kinds, now)
	if next.State != AlertFiring {
		next.clearHandling()
	}
	// 已确认、暂停中或维护时段内：不发提醒（提醒时间照常后移，到期后不会补发积压的提醒）
	kept := kinds[:0]
	for _, k := range kinds {
		if k == EventReminder && (muteReminders || next.remindersMuted(now)) {
			continue
		}
		kept = append(kept, k)
	}
	kinds = kept
	for _, k := range kinds {
		skip := map[string]bool(nil)
		if k == EventRecovered {
			skip = unsent
		}
		if err := a.emitSkip(tx, r, rec, next, k, now, skip); err != nil {
			return 0, err
		}
	}
	if next.State == AlertNormal {
		next.EpisodeID = ""
		if next.Bad == 0 && next.Good == 0 && now.Sub(next.FlapStart) > flapWindow && len(next.Evidence) == 0 {
			// 正常且没有计数（也不在抖动统计期内，也没有等待某个来源确认解除的故障）：不必保存
			return len(kinds), del(tx, bAlerts, key)
		}
	}
	return len(kinds), putJSON(tx, bAlerts, key, next)
}

// emit 记录一个告警事件，并为规则配置的每个启用渠道创建待发通知。
func (a *App) emit(tx *bolt.Tx, r Rule, rec *PrinterRecord, st AlertState, kind string, now time.Time) error {
	return a.emitSkip(tx, r, rec, st, kind, now, nil)
}

// emitSkip 同 emit，但不为 skip 中的渠道创建通知。
func (a *App) emitSkip(tx *bolt.Tx, r Rule, rec *PrinterRecord, st AlertState, kind string, now time.Time, skip map[string]bool) error {
	ev := AlertEvent{
		ID: newID("evt"), EpisodeID: st.EpisodeID, Kind: kind, RuleID: r.ID, RuleKind: r.Kind,
		PrinterID: rec.ID, PrinterIP: rec.Address, PrinterName: rec.Name(),
		Subject: st.Subject, SubjectName: st.SubjectName, Value: st.Value, FiredAt: st.FiredAt, At: now,
	}
	ev.Message = eventMessage(r, ev, rec)
	if err := putEvent(tx, ev); err != nil {
		return err
	}
	for _, chID := range r.ChannelIDs {
		if skip[chID] {
			continue
		}
		var ch Channel
		if err := getJSON(tx, bChannels, chID, &ch); err != nil || !ch.Enabled {
			continue
		}
		d := Delivery{
			ID: newID("dl"), EventID: ev.ID, EpisodeID: ev.EpisodeID, EventKind: kind, RuleID: r.ID, ChannelID: chID,
			State: DeliveryPending, NextAt: now, CreatedAt: now,
		}
		if err := saveDelivery(tx, d); err != nil {
			return err
		}
	}
	return nil
}

// cancelEpisodeUnsent 同 cancelEpisode，并返回告警通知（firing）被取消、从未发出的渠道。
func cancelEpisodeUnsent(tx *bolt.Tx, episode string) (map[string]bool, error) {
	unsent := map[string]bool{}
	if episode == "" {
		return unsent, nil
	}
	err := updatePending(tx, func(d *Delivery) bool {
		if d.EpisodeID != episode || d.EventKind == EventRecovered {
			return false
		}
		if d.EventKind == EventFiring {
			unsent[d.ChannelID] = true
		}
		d.State, d.LastError = DeliveryCancelled, "告警已恢复，不再发送"
		return true
	})
	return unsent, err
}

func cancelEpisode(tx *bolt.Tx, episode string) error {
	if episode == "" {
		return nil
	}
	return cancelEpisodes(tx, map[string]bool{episode: true})
}

// cancelEpisodes 取消多次告警中尚未发出的通知（恢复通知除外），只遍历一次待发送的通知。
func cancelEpisodes(tx *bolt.Tx, episodes map[string]bool) error {
	if len(episodes) == 0 {
		return nil
	}
	return updatePending(tx, func(d *Delivery) bool {
		if !episodes[d.EpisodeID] || d.EventKind == EventRecovered {
			return false
		}
		d.State, d.LastError = DeliveryCancelled, "告警已恢复，不再发送"
		return true
	})
}

// cancelReminders 取消一次告警中尚未发出的提醒（确认或暂停时调用；告警本身的通知和恢复通知不受影响）。
func cancelReminders(tx *bolt.Tx, episode, reason string) error {
	if episode == "" {
		return nil
	}
	return updatePending(tx, func(d *Delivery) bool {
		if d.EpisodeID != episode || d.EventKind != EventReminder {
			return false
		}
		d.State, d.LastError = DeliveryCancelled, reason
		return true
	})
}

// eventMessage 生成中文通知正文。
func eventMessage(r Rule, ev AlertEvent, rec *PrinterRecord) string {
	who := fmt.Sprintf("%s（%s）", ev.PrinterName, ev.PrinterIP)
	if rec.Latest != nil && rec.Latest.Location != "" {
		who += "，位置：" + rec.Latest.Location
	}
	switch r.Kind {
	case RuleSupplyLow:
		switch ev.Kind {
		case EventFiring:
			return fmt.Sprintf("%s 的%s余量 %d%%，已低于 %d%%，请准备更换。", who, ev.SubjectName, ev.Value, r.Threshold)
		case EventReminder:
			return fmt.Sprintf("仍未处理：%s 的%s余量 %d%%。", who, ev.SubjectName, ev.Value)
		case EventRecovered:
			return fmt.Sprintf("已恢复：%s 的%s余量 %d%%（告警开始于 %s）。", who, ev.SubjectName, ev.Value, ev.FiredAt.Local().Format("01-02 15:04"))
		}
	case RuleFault:
		switch ev.Kind {
		case EventFiring:
			return fmt.Sprintf("%s 出现故障：%s，请到现场处理。", who, ev.SubjectName)
		case EventReminder:
			return fmt.Sprintf("仍未处理：%s %s（开始于 %s）。", who, ev.SubjectName, ev.FiredAt.Local().Format("01-02 15:04"))
		case EventRecovered:
			return fmt.Sprintf("已处理：%s 的%s已解除（开始于 %s）。", who, ev.SubjectName, ev.FiredAt.Local().Format("01-02 15:04"))
		}
	case RuleOffline:
		switch ev.Kind {
		case EventFiring:
			msg := fmt.Sprintf("%s 连续 %d 次无法读取数据（可能已关机、断网，或 SNMP 设置不正确）。", who, ev.Value)
			if rec.LastError != "" {
				msg += "最近的错误：" + rec.LastError
			}
			return msg
		case EventReminder:
			return fmt.Sprintf("仍无法连接：%s。", who)
		case EventRecovered:
			return fmt.Sprintf("已恢复连接：%s（告警开始于 %s）。", who, ev.FiredAt.Local().Format("01-02 15:04"))
		}
	}
	return who
}

func truncate(s string, n int) string {
	s = strings.ToValidUTF8(s, "?")
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	for len(string(r)) > n {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}

// 抖动抑制参数：一小时内第 4 次及以后的告警不发通知。
const (
	flapWindow = time.Hour
	maxFlaps   = 3
)

// damp 统计告警次数，抖动时去掉告警、提醒和对应的恢复通知（状态照常变化，界面照常显示）。
// 例如 Wi-Fi 打印机深度睡眠时反复离线又恢复，不会一天发几十条消息。
func damp(prev, next *AlertState, kinds []string, now time.Time) []string {
	firing := slices.Contains(kinds, EventFiring)
	// 从这次告警开始算满一个抖动期（不是从抖动统计开始算，否则第 59 分钟的告警一分钟后就补发）
	if !firing && next.State == AlertFiring && next.Flapping && now.Sub(next.FlapStart) > flapWindow && now.Sub(next.FiredAt) > flapWindow {
		// 抖动期已过而告警仍在继续（真的坏了）：补发这次告警的通知，之后照常提醒和恢复
		out := slices.DeleteFunc(kinds, func(k string) bool { return k == EventReminder })
		if next.remindersMuted(now) {
			// 已确认或暂停提醒：不补发，且保持抖动标记，之后的恢复通知也不发（渠道没收到过告警）；
			// 暂停到期后再补发
			return out
		}
		next.Flapping = false
		return append(out, EventFiring)
	}
	if firing {
		if now.Sub(next.FlapStart) > flapWindow {
			next.FlapStart, next.FlapCount = now, 0
		}
		next.FlapCount++
		next.Flapping = next.FlapCount > maxFlaps
	}
	if !next.Flapping && !(prev.Flapping && !firing) {
		return kinds
	}
	out := kinds[:0]
	for _, k := range kinds {
		// 抖动中的告警：不发告警、提醒和恢复通知
		if k == EventFiring || k == EventReminder || k == EventRecovered {
			continue
		}
		out = append(out, k)
	}
	if next.State != AlertFiring {
		next.Flapping = false
	}
	return out
}
