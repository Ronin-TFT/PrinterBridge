package server

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// seqError 是序号检查失败：客户端应从 Expected 继续（见 docs/phase2-design.md 第 4 阶段）。
type seqError struct {
	Code     string
	Expected uint64
}

func (e *seqError) Error() string {
	if e.Code == agentproto.CodeConflict {
		return "这个序号已用其他内容提交"
	}
	return "序号不连续"
}

// AgentReport 处理一次上报。序号检查、nonce 消耗和全部写入在同一个事务中完成：
//   - seq == last+1：写入并推进；
//   - seq <= last：内容相同（哈希一致）视为重复，确认但不写入；该序号已用其他内容提交（或被空缺覆盖）返回冲突；
//   - seq > last+1：返回 out_of_order 和期望的序号。
//
// nonce 有问题不会拒绝上报，只会让它只记入历史；这样过期的 nonce 不会卡住序号。
func (a *App) AgentReport(agentID string, rep *agentproto.Report) (agentproto.AckResponse, error) {
	receipt := a.now()
	interval := a.agentInterval()
	hash := rep.Content.Hash()
	var (
		ack    agentproto.AckResponse
		events int
		review bool
	)
	err := a.st.Update(func(tx *bolt.Tx) error {
		var ag Agent
		if err := getJSON(tx, bAgents, agentID, &ag); err != nil || ag.Revoked {
			return errAgentAuth
		}
		last := ag.LastSeq
		if rep.Seq <= last {
			r, from, ok := lookupSeq(tx, agentID, rep.Seq)
			if ok && (r.Kind != "report" || from != rep.Seq || r.Hash != hash) {
				return &seqError{Code: agentproto.CodeConflict, Expected: last + 1}
			}
			// 找不到记录（已超过保留期）时无法核对，按重复确认
			ack = agentproto.AckResponse{Status: "duplicate", LastSeq: last}
			return nil
		}
		if rep.Seq != last+1 {
			return &seqError{Code: agentproto.CodeOutOfOrder, Expected: last + 1}
		}
		issued, nonceOK := consumeNonce(tx, rep.Nonce, agentID)
		nonceOK = nonceOK && !receipt.Before(issued) && receipt.Sub(issued) <= agentproto.NonceTTL
		maxAge := int64(agentproto.FreshFactor * interval / time.Millisecond)
		seen := map[string]bool{}
		quota := -1 // 这个客户端已有的队列记录数（需要时才统计）
		for i := range rep.Queues {
			q := &rep.Queues[i]
			seen[q.Key] = true
			age, known := rep.AgeMS[q.Key]
			at := obsTime(receipt, q.ObservedAt, age, known)
			if nonceOK && known && age <= maxAge {
				if !agentQueueAllowed(tx, agentID, q.Key, &quota) {
					ack.Ignored++
					continue
				}
				n, rv, err := a.agentFresh(tx, agentID, q, at, receipt)
				if err != nil {
					return err
				}
				events += n
				review = review || rv
				ack.Fresh++
				continue
			}
			if err := a.agentHistoryOnly(tx, agentID, q, at); err != nil {
				return err
			}
			ack.HistoryOnly++
		}
		// 队列消失：只依据新鲜、完整的队列清单
		if rep.InventoryComplete && nonceOK && rep.InventoryAgeMS != nil && *rep.InventoryAgeMS <= maxAge {
			n, err := a.agentGone(tx, agentID, seen, receipt)
			if err != nil {
				return err
			}
			events += n
		}
		if err := putJSON(tx, bAgentSeq, string(seqKey(agentID, rep.Seq)), seqRecord{Kind: "report", To: rep.Seq, Hash: hash, At: receipt}); err != nil {
			return err
		}
		ag.LastSeq, ag.LastReportAt, ag.LastSeenAt, ag.BootID = rep.Seq, receipt, receipt, rep.BootID
		ag.Revision++
		ack.Status, ack.LastSeq = "ok", rep.Seq
		return putJSON(tx, bAgents, agentID, ag)
	})
	if err != nil {
		return agentproto.AckResponse{}, err
	}
	if events > 0 {
		a.kickDispatcher()
	}
	if review {
		a.cancelStale()
	}
	return ack, nil
}

// obsTime 返回观测时间：年龄已知时为接收时间 − 年龄；未知时用客户端的系统时间，并限制在 [接收 − 1 小时, 接收] 内。
func obsTime(receipt, observed time.Time, ageMS int64, known bool) time.Time {
	if known {
		return receipt.Add(-time.Duration(min(ageMS, int64(24*time.Hour/time.Millisecond))) * time.Millisecond)
	}
	lo := receipt.Add(-agentproto.MaxHistoryAge)
	switch {
	case observed.Before(lo):
		return lo
	case observed.After(receipt):
		return receipt
	}
	return observed
}

// agentAddress 返回客户端队列的唯一键（Endpoint.Key）。
func agentAddress(agentID, key string) (Endpoint, string) {
	ep := Endpoint{Kind: EndpointAgentQueue, AgentID: agentID, QueueKey: key}
	return ep, ep.Key()
}

// agentFresh 写入一个新鲜的队列观测：与轮询结果相同的入库流程（状态、耗材、历史、告警）。
// 新队列自动加入，等待管理员批准。
func (a *App) agentFresh(tx *bolt.Tx, agentID string, q *agentproto.Queue, at, receipt time.Time) (int, bool, error) {
	ep, addr := agentAddress(agentID, q.Key)
	name := strings.TrimSpace(q.DisplayName)
	if name == "" {
		name = q.Key
	}
	obs := Observation{
		Address: addr, Snapshot: a.queueSnapshot(q, at), At: at,
		Create: &PrinterRecord{ID: newID("p"), Address: addr, Endpoint: ep, DisplayName: truncate(name, 64),
			Enabled: true, Pending: true, Reachability: ReachUnknown, CreatedAt: receipt},
	}
	return a.ingestTx(tx, obs)
}

// maxAgentRecords 是一个客户端最多拥有的队列记录数（包括待批准的，不含管理员已移除的：
// 移除只由管理员操作，不能被客户端放大；否则队列名称经常变化的主机会永久达到上限）。
// 超过后新队列不再自动加入（ack.ignored 计数），防止一个客户端不断制造新记录。
const maxAgentRecords = 2 * agentproto.MaxQueues

// pendingExpiry：一直没有批准、也超过这个时间没有新鲜数据的队列记录会被删除。
const pendingExpiry = 7 * 24 * time.Hour

// agentQueueAllowed 判断能否写入这个队列：已有记录的总是可以；新队列受 maxAgentRecords 限制。
// count 在第一次需要时统计，新建后加一。
func agentQueueAllowed(tx *bolt.Tx, agentID, key string, count *int) bool {
	_, addr := agentAddress(agentID, key)
	if tx.Bucket(bAddr).Get([]byte(addr)) != nil {
		return true
	}
	if *count < 0 {
		*count = 0
		recs, _ := agentRecords(tx, agentID)
		for _, r := range recs {
			if !r.Archived {
				*count++
			}
		}
	}
	if *count >= maxAgentRecords {
		return false
	}
	*count++
	return true
}

// purgeExpiredPending 删除过期的待批准客户端队列（从未批准、没有被移除，超过 pendingExpiry 没有新鲜数据，
// 报告脱机的新鲜数据也算）。
func purgeExpiredPending(tx *bolt.Tx, now time.Time) error {
	recs, err := listJSON[PrinterRecord](tx, bPrinters)
	if err != nil {
		return err
	}
	for _, r := range recs {
		// 已移除的（Archived）保留：它的地址记录阻止同一个队列被重新自动加入
		if !r.Pending || r.Archived || endpointOf(&r).Kind != EndpointAgentQueue {
			continue
		}
		last := r.AgentFreshAt
		if last.IsZero() {
			last = r.CreatedAt
		}
		if now.Sub(last) <= pendingExpiry {
			continue
		}
		if err := del(tx, bPrinters, r.ID); err != nil {
			return err
		}
		if v := tx.Bucket(bAddr).Get([]byte(r.Address)); string(v) == r.ID {
			if err := tx.Bucket(bAddr).Delete([]byte(r.Address)); err != nil {
				return err
			}
		}
		if err := deleteHistory(tx, r.ID); err != nil {
			return err
		}
		if err := deleteTrust(tx, r.ID); err != nil {
			return err
		}
		id := r.ID
		if err := deleteAlertStates(tx, func(s AlertState) bool { return s.PrinterID == id }); err != nil {
			return err
		}
	}
	return nil
}

// agentHistoryOnly 只把读数写入已存在记录的耗材历史，不改变记录的任何状态
// （不新建队列或耗材位置、不改在线状态和告警）。
func (a *App) agentHistoryOnly(tx *bolt.Tx, agentID string, q *agentproto.Queue, at time.Time) error {
	_, addr := agentAddress(agentID, q.Key)
	v := tx.Bucket(bAddr).Get([]byte(addr))
	if v == nil {
		return nil
	}
	var rec PrinterRecord
	if err := getJSON(tx, bPrinters, string(v), &rec); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	if rec.Archived || rec.IdentityReview {
		return nil
	}
	snap := a.queueSnapshot(q, at)
	if IdentityConflict(&rec, snap) {
		return nil // 序列号不同：不是同一台设备的数据
	}
	idx := MatchSlots(rec.Slots, snap.Supplies)
	// 补传的时间由客户端给出：按固定的时间段（最短上报间隔）计数，同一耗材在一个时间段内
	// 已有 maxPointsPerWindow 个点时不再写入。正常补传相邻两次至少相隔最短间隔，
	// 即使管理员改过上报间隔也不受影响；被盗用的客户端密钥不能无限撑大历史
	bucket := at.Truncate(agentproto.MinInterval)
	for i, s := range snap.Supplies {
		if idx[i] < 0 {
			continue
		}
		sl := rec.Slots[idx[i]]
		if crowded(tx, rec.ID, sl.ID, bucket, bucket.Add(agentproto.MinInterval-1)) {
			continue
		}
		pt := HistoryPoint{T: at, Percent: s.Percent, Level: s.Level, Capacity: s.Capacity, Generation: sl.Generation}
		if err := addHistory(tx, rec.ID, sl.ID, pt); err != nil {
			return err
		}
	}
	return nil
}

// agentGone 处理完整队列清单中没有出现的队列：按读取失败处理（计入连续失败，可能触发“无法连接”告警）。
func (a *App) agentGone(tx *bolt.Tx, agentID string, seen map[string]bool, now time.Time) (int, error) {
	recs, err := agentRecords(tx, agentID)
	if err != nil {
		return 0, err
	}
	events := 0
	for _, r := range recs {
		ep := endpointOf(&r)
		if ep.Kind != EndpointAgentQueue || ep.AgentID != agentID || r.Archived || seen[ep.QueueKey] {
			continue
		}
		n, _, err := a.ingestTx(tx, Observation{PrinterID: r.ID, Address: r.Address, At: now,
			Err: "客户端报告本机已没有这个打印队列"})
		if err != nil {
			return events, err
		}
		events += n
	}
	return events, nil
}

// queueSnapshot 把客户端上报的队列转换成快照。
func (a *App) queueSnapshot(q *agentproto.Queue, at time.Time) *model.Printer {
	p := &model.Printer{Status: model.StatusUnknown, CollectedAt: at, Hostname: q.Key, Description: q.DisplayName}
	switch q.Status {
	case agentproto.StatusIdle:
		p.Status = model.StatusIdle
	case agentproto.StatusPrinting:
		p.Status = model.StatusPrinting
	case agentproto.StatusStopped:
		p.Status = model.StatusStopped
	case agentproto.StatusOffline:
		p.Status = model.StatusOffline
	}
	mfg, mdl := agentproto.ModelFrom1284(q.IEEE1284ID)
	p.Vendor = mfg
	p.Model = strings.TrimSpace(mfg + " " + mdl)
	if p.Model == "" {
		p.Model = q.Driver
	}
	p.Serial = agentproto.SerialFrom1284(q.IEEE1284ID)
	for _, r := range q.Reasons {
		if r == agentproto.ReasonsIncomplete {
			continue
		}
		if s := ipp.TranslateReason(r); s != "" {
			p.Alerts = append(p.Alerts, s)
		}
	}
	if slices.Contains(q.Reasons, agentproto.ReasonsIncomplete) || q.Status == agentproto.StatusOffline {
		// 状态原因不完整，或打印机已脱机（只剩“脱机”一个原因）：读到的故障照常告警，但不能据此认定故障已解除
		for _, f := range ipp.FaultsFromReasons(q.Reasons) {
			p.AddFault(f)
		}
	} else {
		p.AddFaultReport(model.SourceAgent, ipp.FaultsFromReasons(q.Reasons))
	}
	scope := model.ScopeAgentPrefix + q.Key
	for _, s := range q.Supplies {
		ms := model.Supply{Name: s.Name, Color: s.Color, Type: s.Type, Level: s.Level, Capacity: s.Capacity, Unit: s.Unit,
			Source: model.SourceAgent, Scope: scope}
		ms.ComputePercent()
		p.Supplies = append(p.Supplies, ms)
	}
	p.AddSource(model.SourceAgent)
	p.Stages = []model.StageOutcome{{Source: model.SourceAgent, Outcome: model.OutcomeOK,
		InventoryComplete: q.SuppliesComplete, InventoryScope: scope}}
	a.reg.Apply(p)
	return p
}

// AgentGap 处理空缺记录：[From, To] 的序号不再上报。必须从 last+1 开始；
// 重发完全相同的已记录空缺视为重复，其他情况返回 409。
func (a *App) AgentGap(agentID string, g agentproto.Gap) (agentproto.AckResponse, error) {
	if g.From < 1 || g.From > g.To || g.To == ^uint64(0) {
		return agentproto.AckResponse{}, badRequest("", "空缺区间无效")
	}
	receipt := a.now()
	var ack agentproto.AckResponse
	err := a.st.Update(func(tx *bolt.Tx) error {
		var ag Agent
		if err := getJSON(tx, bAgents, agentID, &ag); err != nil || ag.Revoked {
			return errAgentAuth
		}
		last := ag.LastSeq
		if g.From <= last {
			if r, from, ok := lookupSeq(tx, agentID, g.From); ok && r.Kind == "gap" && from == g.From && r.To == g.To {
				ack = agentproto.AckResponse{Status: "duplicate", LastSeq: last}
				return nil
			}
			return &seqError{Code: agentproto.CodeOutOfOrder, Expected: last + 1}
		}
		if g.From != last+1 {
			return &seqError{Code: agentproto.CodeOutOfOrder, Expected: last + 1}
		}
		if g.To-g.From >= agentproto.MaxGapSpan {
			return badRequest("", "空缺区间超过 %d 个序号，请分段发送", agentproto.MaxGapSpan)
		}
		if err := putJSON(tx, bAgentSeq, string(seqKey(agentID, g.From)), seqRecord{Kind: "gap", To: g.To, At: receipt}); err != nil {
			return err
		}
		ag.LastSeq, ag.LastSeenAt = g.To, receipt
		ag.Revision++
		ack = agentproto.AckResponse{Status: "ok", LastSeq: g.To}
		return putJSON(tx, bAgents, agentID, ag)
	})
	return ack, err
}

// AgentHistory 处理补传：按 (客户端, 原序号) 幂等，只写入历史；超过 1 小时的读数丢弃。
func (a *App) AgentHistory(agentID string, h *agentproto.History) (agentproto.AckResponse, error) {
	receipt := a.now()
	var ack agentproto.AckResponse
	err := a.st.Update(func(tx *bolt.Tx) error {
		var ag Agent
		if err := getJSON(tx, bAgents, agentID, &ag); err != nil || ag.Revoked {
			return errAgentAuth
		}
		k := seqKey(agentID, h.Seq)
		if tx.Bucket(bAgentHist).Get(k) != nil {
			ack.Status = "duplicate"
			return nil
		}
		for i := range h.Queues {
			q := &h.Queues[i]
			age, known := h.AgeMS[q.Key]
			if known && age > int64(agentproto.MaxHistoryAge/time.Millisecond) {
				continue
			}
			if !known && receipt.Sub(q.ObservedAt) > agentproto.MaxHistoryAge {
				continue
			}
			if err := a.agentHistoryOnly(tx, agentID, q, obsTime(receipt, q.ObservedAt, age, known)); err != nil {
				return err
			}
			ack.HistoryOnly++
		}
		ack.Status = "ok"
		return putJSON(tx, bAgentHist, string(k), receipt)
	})
	return ack, err
}

// agentStaleness 把超过 3 × 上报间隔没有新鲜观测的客户端队列标记为无法连接，
// 并按读取失败计入连续失败（每个上报间隔最多计一次），走与轮询相同的告警流程。
// 只有客户端的心跳（或只记入历史的上报）不会让队列恢复在线。
func (a *App) agentStaleness() error {
	now := a.now()
	interval := a.agentInterval()
	events := 0
	err := a.st.Update(func(tx *bolt.Tx) error {
		if err := pruneAgentData(tx, now); err != nil {
			return err
		}
		if err := purgeExpiredPending(tx, now); err != nil {
			return err
		}
		recs, err := listJSON[PrinterRecord](tx, bPrinters)
		if err != nil {
			return err
		}
		for _, r := range recs {
			if endpointOf(&r).Kind != EndpointAgentQueue || r.Archived {
				continue
			}
			fresh := r.AgentFreshAt
			if fresh.IsZero() {
				fresh = r.CreatedAt
			}
			if now.Sub(fresh) <= agentStaleFactor*interval || now.Sub(r.LastAttemptAt) < interval {
				continue
			}
			n, _, err := a.ingestTx(tx, Observation{PrinterID: r.ID, Address: r.Address, At: now, Stale: true,
				Err: "超过 " + fmtInterval(agentStaleFactor*interval) + "没有收到客户端的新数据"})
			if err != nil {
				return err
			}
			events += n
		}
		return nil
	})
	if events > 0 {
		a.kickDispatcher()
	}
	return err
}

// maxPointsPerWindow 是补传时一个耗材在一个时间段（agentproto.MinInterval）内最多保留的点数。
const maxPointsPerWindow = 4

// crowded 判断某个耗材在 [from, to] 内是否已有 maxPointsPerWindow 个历史点。
func crowded(tx *bolt.Tx, printerID, slotID string, from, to time.Time) bool {
	b, _ := historyBucket(tx, printerID, slotID, false)
	if b == nil {
		return false
	}
	c, n, end := b.Cursor(), 0, to.UnixNano()
	for k, _ := c.Seek(timeKey(from, "")); k != nil && keyTime(k).UnixNano() <= end; k, _ = c.Next() {
		if n++; n >= maxPointsPerWindow {
			return true
		}
	}
	return false
}

// agentRecords 按地址索引（前缀 agent:<id>/）读取一个客户端的全部队列记录，
// 不扫描整个打印机列表（客户端每次上报都要用，在写事务里执行）。
func agentRecords(tx *bolt.Tx, agentID string) ([]PrinterRecord, error) {
	prefix := []byte(Endpoint{Kind: EndpointAgentQueue, AgentID: agentID}.Key())
	var out []PrinterRecord
	c := tx.Bucket(bAddr).Cursor()
	for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
		var r PrinterRecord
		switch err := getJSON(tx, bPrinters, string(v), &r); {
		case errors.Is(err, ErrNotFound):
			continue
		case err != nil:
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}
