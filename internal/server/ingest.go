package server

import (
	"errors"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// Observation 是对一台打印机的一次采集结果。
type Observation struct {
	PrinterID string // 轮询时已知；扫描时按地址查找或新建
	Address   string
	Snapshot  *model.Printer // nil 表示采集失败
	Err       string
	Stages    []model.StageOutcome // 采集失败时各阶段的结果（用于记录 TLS 证书）
	// Policy 是本次采集中各次凭据使用依据的策略版本；入库时任何一项已失效，本次数据作废
	Policy   []policyFP
	FromScan bool
	At       time.Time
	// Stale：客户端队列超过有效期没有新鲜观测，直接标记为无法连接（仍按一次失败计入告警）
	Stale bool
	// Create 不为 nil 时（客户端上报的新队列），找不到记录就按它新建（待管理员批准）
	Create *PrinterRecord
}

// Ingest 在一个事务中写入：打印机记录、耗材历史、告警状态、告警事件和待发通知。
// 返回是否产生了新的通知。
func (a *App) Ingest(obs Observation) (bool, error) {
	notified, review, err := a.ingest(obs)
	if err == nil && review {
		// 采集发现序列号变化、进入身份待确认：这也是身份设置的变化，取消依据旧身份的进行中提交
		// （在 P 之外调用，cancelStale 自己获取 P 写锁）
		a.cancelStale()
	}
	return notified, err
}

func (a *App) ingest(obs Observation) (notified, enteredReview bool, err error) {
	if len(obs.Policy) > 0 {
		// 与策略修改串行：核对版本和写入在同一个读锁内完成
		a.gate.P.RLock()
		defer a.gate.P.RUnlock()
	}
	var events int
	err = a.st.Update(func(tx *bolt.Tx) error {
		var err error
		events, enteredReview, err = a.ingestTx(tx, obs)
		return err
	})
	notified = err == nil && events > 0
	if notified {
		a.kickDispatcher()
	}
	return notified, enteredReview, err
}

// primaryStage 判断这种接入方式的主要阶段是否成功，失败时返回原因。
//   - 网络打印机：SNMP（关闭 SNMP 时改看 IPP）；
//   - 共享队列：IPP；
//   - 没有阶段信息的旧快照：有快照即视为成功。
func primaryStage(kind string, snap *model.Printer) (bool, string) {
	if snap == nil {
		return false, ""
	}
	if len(snap.Stages) == 0 {
		return true, ""
	}
	if kind == EndpointAgentQueue {
		// 客户端上报的队列：有新鲜的观测即可读取；本机报告打印机脱机时按连接失败处理
		st := snap.Stage(model.SourceAgent)
		switch {
		case st == nil || st.Outcome != model.OutcomeOK:
			return false, "客户端没有上报这个队列"
		case snap.Status == model.StatusOffline:
			return false, "客户端报告打印机脱机（可能已关机或数据线已断开）"
		}
		return true, ""
	}
	src := model.SourceIPP
	if kind != EndpointIPPQueue {
		if st := snap.Stage(model.SourceSNMP); st == nil || st.Outcome != model.OutcomeSkipped {
			src = model.SourceSNMP
		}
	}
	st := snap.Stage(src)
	if st == nil {
		return false, string(src) + " 没有结果"
	}
	switch st.Outcome {
	case model.OutcomeOK, model.OutcomePartial:
		return true, ""
	}
	if st.Error != "" {
		return false, strings.ToUpper(string(src)) + "：" + st.Error
	}
	return false, strings.ToUpper(string(src)) + " 读取失败"
}

// lookupOrCreate 找到观测对应的打印机记录；扫描发现的新地址会自动加入。
// 已移除（archived）的打印机返回 nil，不再加入。
func (a *App) lookupOrCreate(tx *bolt.Tx, obs Observation) (*PrinterRecord, error) {
	var rec PrinterRecord
	id := obs.PrinterID
	if id == "" {
		if v := tx.Bucket(bAddr).Get([]byte(obs.Address)); v != nil {
			id = string(v)
		}
	}
	if id != "" {
		err := getJSON(tx, bPrinters, id, &rec)
		if err == nil {
			if rec.Archived {
				return nil, nil
			}
			return &rec, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		if obs.PrinterID != "" {
			return nil, nil // 轮询期间被删除
		}
	}
	if obs.Create != nil {
		r := *obs.Create
		return &r, nil
	}
	if !obs.FromScan {
		return nil, nil
	}
	// 扫描只会发现网络打印机
	return &PrinterRecord{
		ID: newID("p"), Address: obs.Address, Endpoint: Endpoint{Kind: EndpointNetwork, IP: obs.Address},
		Enabled: true, Reachability: ReachUnknown, CreatedAt: obs.At,
	}, nil
}

// expireValues 把超过有效期的余量读数标记为过期，并对相关告警按“没有可用数据”处理一次
// （清零连续计数、取消未成立的告警；已成立的告警保持，直到有新的有效读数）。
// 不依赖新的采集：打印机一直连不上时，旧读数也会按时过期。
func (a *App) expireValues() error {
	now := a.now()
	events := 0
	err := a.st.Update(func(tx *bolt.Tx) error {
		exp := expiryFromTx(tx)
		recs, err := listJSON[PrinterRecord](tx, bPrinters)
		if err != nil {
			return err
		}
		rules, err := listJSON[Rule](tx, bRules)
		if err != nil {
			return err
		}
		for i := range recs {
			rec := &recs[i]
			if rec.Archived {
				continue
			}
			changed := false
			for j := range rec.Slots {
				sl := &rec.Slots[j]
				// 没有读取时间的数值（不应出现；旧数据迁移时已补上）按已过期处理
				if sl.Expired || (!sl.ValueAt.IsZero() && now.Sub(sl.ValueAt) <= exp) {
					continue
				}
				sl.Expired, changed = true, true
				for _, r := range rules {
					if !r.Enabled || r.Kind != RuleSupplyLow {
						continue
					}
					var st AlertState
					if err := getJSON(tx, bAlerts, alertKey(r.ID, rec.ID, sl.ID), &st); errors.Is(err, ErrNotFound) {
						continue
					} else if err != nil {
						return err
					}
					n, err := a.step(tx, r, rec, sl.ID, "", SampleUnknown, st.Value, now, false)
					if err != nil {
						return err
					}
					events += n
				}
			}
			if changed {
				rec.Revision++
				if err := putJSON(tx, bPrinters, rec.ID, rec); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if events > 0 {
		a.kickDispatcher()
	}
	return err
}

// ingestTx 在调用方的事务中写入一次观测，返回产生的告警事件数和是否进入身份待确认。
func (a *App) ingestTx(tx *bolt.Tx, obs Observation) (events int, enteredReview bool, err error) {
	rec, err := a.lookupOrCreate(tx, obs)
	if err != nil || rec == nil {
		return 0, false, err
	}
	wasReview := rec.IdentityReview
	defer func() { enteredReview = !wasReview && rec.IdentityReview }()
	isNew := tx.Bucket(bPrinters).Get([]byte(rec.ID)) == nil
	for _, fp := range obs.Policy {
		if !fpValid(tx, fp) {
			// 采集期间凭据、绑定或身份设置变化：结果作废，不计成功也不计失败
			if isNew {
				return 0, false, nil // 扫描发现的新地址：这次不加入清单
			}
			rec.LastAttemptAt = obs.At
			rec.Revision++
			return 0, false, putJSON(tx, bPrinters, rec.ID, rec)
		}
	}
	snap := obs.Snapshot
	// 在线与否只看这种接入方式的主要阶段（网络打印机看 SNMP，共享队列看 IPP）；
	// 补充阶段（如网络打印机的 IPP）读到数据不代表设备在线，读不到也不代表离线
	primaryOK, primaryErr := primaryStage(endpointOf(rec).Kind, snap)
	failed := !primaryOK
	rec.LastAttemptAt = obs.At
	if obs.Create != nil && snap != nil {
		// 只有客户端的新鲜观测带 Create（见 agentFresh）
		rec.AgentFreshAt = obs.At
	}
	var ups []slotUpdate
	var fo *faultObs
	if !obs.FromScan {
		fo = &faultObs{} // 轮询：默认没有可用的设备状态（离线、等待确认身份等）
	}
	switch {
	case primaryOK:
		rec.FailureCount, rec.LastError = 0, ""
		rec.Reachability = ReachReachable
		rec.LastSuccessAt = obs.At
	case obs.FromScan:
		// 扫描只报告“找到了”，主要阶段没读到时不计入连续失败
	default:
		rec.FailureCount++
		msg := obs.Err
		if msg == "" {
			msg = primaryErr
		}
		rec.LastError = collector.SanitizeError(msg)
		if rec.FailureCount >= OfflineAfter || obs.Stale {
			rec.Reachability = ReachUnreachable
		}
	}
	if snap == nil {
		// 没有任何数据：匿名握手时看到的证书仍要记录（身份待确认时除外）
		if !rec.IdentityReview {
			if err := recordTLSObservations(tx, rec.ID, obs.Stages, obs.At); err != nil {
				return 0, false, err
			}
		}
	} else {
		switch {
		case DataQuality(snap) == QualityDetectedOnly && rec.Latest != nil && DataQuality(rec.Latest) != QualityDetectedOnly:
			// 扫描时只检测到设备在线（没读到数据）：保留之前完整的数据，不覆盖
		case holdForIdentity(rec, snap):
			// 等待管理员确认身份，暂不写入新数据
		default:
			if err := recordTLSObservations(tx, rec.ID, snap.Stages, obs.At); err != nil {
				return 0, false, err
			}
			ups = ApplySnapshot(rec, snap, obs.At)
			if fo != nil && DataQuality(snap) != QualityDetectedOnly {
				fo.known, fo.faults, fo.reports = true, snap.Faults, snap.FaultReports
			}
			for _, u := range ups {
				if err := addHistory(tx, rec.ID, u.SlotID, u.Point); err != nil {
					return 0, false, err
				}
			}
			for _, id := range PruneSlots(rec) {
				if err := deleteSlotHistory(tx, rec.ID, id); err != nil {
					return 0, false, err
				}
			}
		}
	}
	if !wasReview && rec.IdentityReview {
		// 进入身份待确认：身份版本只增不减，之后即使自动解除待确认，之前的提交和采集结果也不会重新有效
		if err := bumpIdentityRev(tx, rec.ID); err != nil {
			return 0, false, err
		}
	}
	rec.Revision++
	if err := putJSON(tx, bPrinters, rec.ID, rec); err != nil {
		return 0, false, err
	}
	if err := tx.Bucket(bAddr).Put([]byte(rec.Address), []byte(rec.ID)); err != nil {
		return 0, false, err
	}
	if isNew && obs.FromScan {
		// 扫描期间按地址记录的失败锁定并入新记录，之后的扫描和轮询共用
		scanDev := scanDevicePrefx + rec.Address
		if err := tx.Bucket(bAliases).Put([]byte(devAliasPrefix+scanDev), []byte(rec.ID)); err != nil {
			return 0, false, err
		}
		if err := mergeLockouts(tx, rec.ID, scanDev); err != nil {
			return 0, false, err
		}
	}
	// 扫描只报告“找到了”，没找到不代表离线，所以离线规则只看轮询结果
	evalOffline := !obs.FromScan
	events, err = a.evaluate(tx, rec, failed, evalOffline, ups, fo, obs.At)
	return events, false, err
}
