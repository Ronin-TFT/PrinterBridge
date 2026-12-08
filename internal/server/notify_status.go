package server

import (
	"cmp"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// 通知配置的检查：引导管理员完成“采集 → 渠道 → 测试 → 规则”的设置，标出没有渠道的规则和没有规则使用的渠道，
// 并对每条正在告警的告警说明通知是否发出、为什么没有发出。

// 统计告警的通知记录时最多检查多少条（发件箱按创建时间倒序，检查到最早的告警开始时为止）
const notifyScan = 100000

// channelUse 是渠道此刻能否发送。
type channelUse struct {
	ch     Channel
	reason string // 不能发送的原因；为空表示能发送
}

func (a *App) channelUses(tx *bolt.Tx) (map[string]channelUse, error) {
	cs, err := listJSON[Channel](tx, bChannels)
	if err != nil {
		return nil, err
	}
	pol, perr := egressTx(tx)
	out := map[string]channelUse{}
	for _, c := range cs {
		u := channelUse{ch: c}
		switch {
		case !c.Enabled:
			u.reason = fmt.Sprintf("渠道“%s”已停用", c.Name)
		case perr == nil:
			if e := a.channelPolicyError(pol, c); e != "" {
				u.reason = fmt.Sprintf("渠道“%s”不符合发送策略", c.Name)
			}
		}
		out[c.ID] = u
	}
	return out, nil
}

// ruleChannels 返回规则能发送的渠道数，以及不能发送的原因。
func ruleChannels(r Rule, uses map[string]channelUse) (int, []string) {
	ok := 0
	var why []string
	for _, id := range r.ChannelIDs {
		u, found := uses[id]
		switch {
		case !found:
			why = append(why, "选择的一个渠道已被删除")
		case u.reason != "":
			why = append(why, u.reason)
		default:
			ok++
		}
	}
	return ok, why
}

// deliveryStats 是一次告警（episode）的通知记录统计。
type deliveryStats struct {
	Sent      int       `json:"sent"`
	Failed    int       `json:"failed"`
	Pending   int       `json:"pending"`
	Cancelled int       `json:"cancelled"`
	LastError string    `json:"last_error,omitempty"`
	LastSent  time.Time `json:"last_sent_at,omitzero"`
}

// add 累加一条通知。调用者按创建时间从新到旧传入（LastError 取最新的一条）。
func (s *deliveryStats) add(d Delivery) {
	switch d.State {
	case DeliverySent:
		s.Sent++
		if d.SentAt.After(s.LastSent) {
			s.LastSent = d.SentAt
		}
	case DeliveryFailed:
		s.Failed++
		if s.LastError == "" {
			s.LastError = d.LastError
		}
	case DeliveryPending:
		s.Pending++
		if s.LastError == "" {
			s.LastError = d.LastError
		}
	case DeliveryCancelled:
		s.Cancelled++
	}
}

// episodeStats 统计这些告警（episode）的通知记录：从最新的通知往前，检查到 since（最早的告警开始时间）为止。
// 一次告警的通知都在它开始之后创建，所以检查到 since 就是完整的；超过 limit 条还没检查到 since 时停止，
// complete 为 false，cutoff 是检查到的最早时间（早于它的记录没有统计）。
func episodeStats(tx *bolt.Tx, episodes map[string]bool, since time.Time, limit int) (out map[string]*deliveryStats, complete bool, cutoff time.Time) {
	out = map[string]*deliveryStats{}
	c := tx.Bucket(bOutboxTime).Cursor()
	n := 0
	for k, v := c.Last(); k != nil; k, v = c.Prev() {
		at := keyTime(k)
		if at.Before(since) {
			return out, true, at
		}
		if n >= limit {
			return out, false, at
		}
		n++
		var d Delivery
		if getJSON(tx, bOutbox, string(v), &d) != nil || !episodes[d.EpisodeID] {
			continue
		}
		if out[d.EpisodeID] == nil {
			out[d.EpisodeID] = &deliveryStats{}
		}
		out[d.EpisodeID].add(d)
	}
	return out, true, time.Time{}
}

// alertNotify 说明一条正在告警的告警的通知情况。
type alertNotify struct {
	Level   string        `json:"level"` // ok：已发出；warn：还在发送或部分失败；bad：没有发出
	Summary string        `json:"summary"`
	Reasons []string      `json:"reasons,omitempty"`
	Stats   deliveryStats `json:"stats"`
}

// partial 为 true 表示这次告警的通知记录可能没有统计全（记录太多，没有检查到告警开始时）。
func explainAlert(s AlertState, ru *Rule, inMaint bool, uses map[string]channelUse, st *deliveryStats, partial bool, now time.Time) alertNotify {
	n := alertNotify{}
	if st != nil {
		n.Stats = *st
	}
	var why []string
	usable := 0
	switch {
	case ru == nil:
		why = append(why, "规则已被删除")
	case len(ru.ChannelIDs) == 0:
		why = append(why, fmt.Sprintf("规则“%s”没有选择通知渠道，告警只显示在这里", ru.Name))
	default:
		var bad []string
		usable, bad = ruleChannels(*ru, uses)
		why = append(why, bad...)
	}
	if n.Stats.Failed > 0 {
		why = append(why, fmt.Sprintf("%d 条通知发送失败：%s", n.Stats.Failed, truncate(n.Stats.LastError, 200)))
	}
	if n.Stats.Pending > 0 && n.Stats.LastError != "" && n.Stats.Failed == 0 {
		why = append(why, "正在重试："+truncate(n.Stats.LastError, 200))
	}
	if !s.AckedAt.IsZero() {
		if ru != nil && ru.Recovery {
			why = append(why, "已确认，不再重复提醒（恢复时仍会通知）")
		} else {
			why = append(why, "已确认，不再重复提醒")
		}
	} else if now.Before(s.SnoozeUntil) {
		why = append(why, "暂停提醒到 "+s.SnoozeUntil.Local().Format("01-02 15:04"))
	}
	if inMaint && ru != nil && ru.Kind == RuleOffline {
		why = append(why, "处于维护时段：不发离线提醒")
	}
	n.Reasons = why
	total := n.Stats.Sent + n.Stats.Failed + n.Stats.Pending + n.Stats.Cancelled
	sent, failed, pending := n.Stats.Sent, n.Stats.Failed, n.Stats.Pending
	const older = "通知记录太多，只统计了最近的一部分；更早的记录到“通知”页的“最近发送”里查看"
	if partial {
		n.Reasons = append(n.Reasons, older)
	}
	switch {
	case partial && sent == 0:
		// 记录不全时，没找到已发出的记录不代表没有发出：不下“没有发出”的结论（渠道现在的问题仍列在原因里）
		n.Level, n.Summary = "warn", "无法确定是否发出"
	case sent > 0 && failed == 0 && pending == 0:
		n.Level, n.Summary = "ok", fmt.Sprintf("已发出 %d 条通知", sent)
	case sent > 0 || pending > 0:
		parts := []string{}
		if sent > 0 {
			parts = append(parts, fmt.Sprintf("已发出 %d 条", sent))
		}
		if pending > 0 {
			parts = append(parts, fmt.Sprintf("%d 条正在发送", pending))
		}
		if failed > 0 {
			parts = append(parts, fmt.Sprintf("%d 条失败", failed))
		}
		n.Level, n.Summary = "warn", strings.Join(parts, "，")
	case usable == 0:
		n.Level, n.Summary = "bad", "没有发出通知：没有可用的通知渠道"
	case total == 0:
		n.Level, n.Summary = "bad", "没有发出通知"
		n.Reasons = append(n.Reasons, "没有找到这次告警的通知记录：可能是告警触发时规则还没有选择渠道（之后选择的渠道只收到后续的提醒），或记录已被清理")
	default:
		n.Level, n.Summary = "bad", "通知没有发出"
	}
	return n
}

// ---------- 设置检查 ----------

type namedRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type setupCheck struct {
	Printers          int        `json:"printers"`
	PrintersCollected int        `json:"printers_collected"` // 至少成功采集过一次
	PrintersPending   int        `json:"printers_pending"`   // 待批准的客户端队列：批准前不告警，不算在覆盖范围内
	Channels          int        `json:"channels"`
	ChannelsUsable    int        `json:"channels_usable"`
	ChannelsVerified  int        `json:"channels_verified"` // 当前配置下测试成功或发出过通知
	RulesEnabled      int        `json:"rules_enabled"`
	RulesNotifying    int        `json:"rules_notifying"` // 启用且至少有一个可用渠道
	RulesNoChannel    []namedRef `json:"rules_no_channel"`
	RulesDeadChannel  []namedRef `json:"rules_dead_channel"` // 选了渠道，但都不能发送
	ChannelsUnused    []namedRef `json:"channels_unused"`    // 启用的渠道，没有启用的规则使用
	ChannelsFailing   []namedRef `json:"channels_failing"`   // 最近一次发送（测试或通知）失败的渠道
	ChannelsUntested  []namedRef `json:"channels_untested"`
	// Uncovered：有的告警类型（离线、耗材不足）没有会发通知的启用规则适用的打印机；
	// UncoveredKinds 按类型计数（键是规则类型）
	Uncovered       int            `json:"uncovered"`
	UncoveredKinds  map[string]int `json:"uncovered_kinds"`
	UncoveredSample []namedRef     `json:"uncovered_sample"`
}

func (a *App) setupCheck() (setupCheck, error) {
	c := setupCheck{UncoveredKinds: map[string]int{}}
	err := a.st.View(func(tx *bolt.Tx) error {
		uses, err := a.channelUses(tx)
		if err != nil {
			return err
		}
		rules, err := listJSON[Rule](tx, bRules)
		if err != nil {
			return err
		}
		printers, err := listJSON[PrinterRecord](tx, bPrinters)
		if err != nil {
			return err
		}

		used := map[string]bool{}
		var notifying []Rule
		for _, r := range rules {
			if !r.Enabled {
				continue
			}
			c.RulesEnabled++
			for _, id := range r.ChannelIDs {
				used[id] = true
			}
			ok, _ := ruleChannels(r, uses)
			switch {
			case len(r.ChannelIDs) == 0:
				c.RulesNoChannel = append(c.RulesNoChannel, namedRef{r.ID, r.Name})
			case ok == 0:
				c.RulesDeadChannel = append(c.RulesDeadChannel, namedRef{r.ID, r.Name})
			default:
				c.RulesNotifying++
				notifying = append(notifying, r)
			}
		}
		for _, u := range uses {
			ch := u.ch
			c.Channels++
			if u.reason == "" {
				c.ChannelsUsable++
			}
			// 只看当前配置下的发送结果（测试和真实通知），改过地址或密钥后要重新确认
			verified := !ch.LastOKAt.IsZero()
			if verified {
				c.ChannelsVerified++
			}
			if !ch.Enabled {
				continue
			}
			ref := namedRef{ch.ID, ch.Name}
			if !used[ch.ID] {
				c.ChannelsUnused = append(c.ChannelsUnused, ref)
			}
			if !verified {
				c.ChannelsUntested = append(c.ChannelsUntested, ref)
			}
			// 最近一次发送（测试或真实通知）失败了
			if ch.LastFailAt.After(ch.LastOKAt) {
				c.ChannelsFailing = append(c.ChannelsFailing, ref)
			}
		}
		for i := range printers {
			p := &printers[i]
			if p.Archived {
				continue
			}
			c.Printers++
			if !p.LastSuccessAt.IsZero() {
				c.PrintersCollected++
			}
			if p.Pending {
				c.PrintersPending++
				continue // 客户端队列批准前不参与告警
			}
			covered := map[string]bool{}
			for _, r := range notifying {
				if r.AppliesTo(p) {
					covered[r.Kind] = true
				}
			}
			missing := false
			for _, k := range []string{RuleOffline, RuleSupplyLow, RuleFault} {
				if !covered[k] {
					c.UncoveredKinds[k]++
					missing = true
				}
			}
			if missing {
				c.Uncovered++
				if len(c.UncoveredSample) < 10 {
					c.UncoveredSample = append(c.UncoveredSample, namedRef{p.ID, p.Name()})
				}
			}
		}
		return nil
	})
	sortRefs(c.ChannelsUnused, c.ChannelsUntested, c.ChannelsFailing)
	return c, err
}

func sortRefs(lists ...[]namedRef) {
	for _, l := range lists {
		slices.SortFunc(l, func(x, y namedRef) int { return cmp.Compare(x.Name, y.Name) })
	}
}

func (a *App) hSetupCheck(w http.ResponseWriter, r *http.Request) error {
	c, err := a.setupCheck()
	if err != nil {
		return err
	}
	for _, l := range []*[]namedRef{&c.RulesNoChannel, &c.RulesDeadChannel, &c.ChannelsUnused, &c.ChannelsFailing, &c.ChannelsUntested, &c.UncoveredSample} {
		if *l == nil {
			*l = []namedRef{}
		}
	}
	writeData(w, 200, c)
	return nil
}
