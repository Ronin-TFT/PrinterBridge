package server

import (
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// Sample 是一次评估的结论。
type Sample int

const (
	// SampleUnknown：没有可用数据（余量未知、数据过期）。不触发也不解除告警，并清零连续计数。
	SampleUnknown Sample = iota
	// SampleBad：满足告警条件。
	SampleBad
	// SampleGood：明确恢复正常。
	SampleGood
	// SampleNeutral：介于告警线和恢复线之间（防抖区），不触发也不解除。
	SampleNeutral
)

// EvaluateRule 是纯函数：根据规则、上一状态和本次评估结论，返回新状态和要产生的事件类型。
//
//	NORMAL --不良--> PENDING --连续 N 次不良--> FIRING --(提醒间隔)--> 提醒
//	   ^                |                         |
//	   +----- 正常 -----+                         +-- 连续 M 次正常 --> 恢复
func EvaluateRule(rule Rule, prev AlertState, s Sample, value int, now time.Time) (AlertState, []string) {
	st := prev
	if st.State == "" {
		st.State = AlertNormal
	}
	st.UpdatedAt = now
	need := max(1, rule.ForSamples)
	var events []string

	switch s {
	case SampleUnknown, SampleNeutral:
		st.Bad, st.Good = 0, 0
		if st.State == AlertPending {
			st.State = AlertNormal
			st.FirstBadAt = time.Time{}
		}
		return st, nil

	case SampleBad:
		st.Value = value
		st.Good = 0
		st.Bad++
		switch st.State {
		case AlertNormal:
			st.FirstBadAt = now
			st.State = AlertPending
			if st.Bad >= need {
				st, events = fire(rule, st, now)
			}
		case AlertPending:
			if st.Bad >= need {
				st, events = fire(rule, st, now)
			}
		case AlertFiring:
			if rule.RepeatEvery > 0 && !now.Before(st.NextRepeatAt) {
				st.NextRepeatAt = now.Add(rule.RepeatEvery.D())
				events = []string{EventReminder}
			}
		}

	case SampleGood:
		st.Value = value
		st.Bad = 0
		switch st.State {
		case AlertPending:
			st.State = AlertNormal
			st.FirstBadAt = time.Time{}
		case AlertFiring:
			st.Good++
			if st.Good >= recoverSamples(rule) {
				if rule.Recovery {
					events = []string{EventRecovered}
				}
				st.State = AlertNormal
				st.Good = 0
				st.FirstBadAt, st.NextRepeatAt = time.Time{}, time.Time{}
				// EpisodeID 保留到调用方生成恢复事件后再清除
			}
		}
	}
	return st, events
}

func fire(rule Rule, st AlertState, now time.Time) (AlertState, []string) {
	st.State = AlertFiring
	st.EpisodeID = newID("ep")
	st.FiredAt = now
	if rule.RepeatEvery > 0 {
		st.NextRepeatAt = now.Add(rule.RepeatEvery.D())
	}
	return st, []string{EventFiring}
}

// recoverSamples：余量规则需要和告警相同次数的正常读数才算恢复（避免抖动）；
// 离线规则只要成功读取一次就算恢复，故障规则读到一次故障已消失就算恢复（卡纸处理好了就是好了）。
func recoverSamples(rule Rule) int {
	if rule.Kind == RuleOffline || rule.Kind == RuleFault {
		return 1
	}
	return max(1, rule.ForSamples)
}

// SupplySample 根据余量判断耗材规则的结论。
func SupplySample(rule Rule, percent int) Sample {
	switch {
	case percent < 0:
		return SampleUnknown
	case percent <= rule.Threshold:
		return SampleBad
	case percent >= rule.Clear:
		return SampleGood
	default:
		return SampleNeutral
	}
}

// DefaultRules 是首次启动时创建的规则（没有通知渠道，告警只在界面上显示）。
func DefaultRules() []Rule {
	return []Rule{
		{ID: newID("r"), Name: "耗材余量不足", Kind: RuleSupplyLow, Enabled: true,
			Threshold: 15, Clear: 20, ForSamples: 2, RepeatEvery: Duration(24 * time.Hour), Recovery: true},
		{ID: newID("r"), Name: "打印机无法连接", Kind: RuleOffline, Enabled: true,
			ForSamples: OfflineAfter, RepeatEvery: Duration(24 * time.Hour), Recovery: true},
		DefaultFaultRule(),
	}
}

// DefaultFaultRule 是默认的设备故障规则：连续 2 次读到故障才告警（一次轮询内就处理好的卡纸不打扰），
// 故障没处理时每 4 小时提醒一次。
func DefaultFaultRule() Rule {
	return Rule{ID: newID("r"), Name: "打印机故障（卡纸、缺纸等）", Kind: RuleFault, Enabled: true,
		ForSamples: 2, RepeatEvery: Duration(4 * time.Hour), Recovery: true,
		Faults: []string{model.FaultJam, model.FaultPaperEmpty, model.FaultDoorOpen, model.FaultService}}
}
