package server

import (
	"context"
	"time"

	bolt "go.etcd.io/bbolt"
)

// runScheduler 每秒检查一次到期的计划任务。停机期间错过的计划只补一次，不逐次补跑。
func (a *App) runScheduler(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.schedulerTick()
		}
	}
}

// queueFullRetry：队列已满时，计划任务过这么久再尝试排队（而不是跳过整个周期）。
const queueFullRetry = time.Minute

func (a *App) schedulerTick() {
	a.met.beat("scheduler")
	now := a.now()
	if now.Sub(a.lastExpiry) >= time.Minute {
		a.lastExpiry = now
		if err := a.expireValues(); err != nil {
			a.log.Error("处理过期读数失败", "err", err)
		}
		if err := a.agentStaleness(); err != nil {
			a.log.Error("检查客户端队列失败", "err", err)
		}
	}
	var (
		pollDue bool
		targets []ScanTarget
	)
	err := a.st.View(func(tx *bolt.Tx) error {
		var s Settings
		if err := getJSON(tx, bSettings, "main", &s); err != nil {
			return err
		}
		pollDue = s.PollEvery > 0 && !now.Before(s.NextPollAt)
		all, err := listJSON[ScanTarget](tx, bTargets)
		for _, t := range all {
			if t.Enabled && t.Every > 0 && !now.Before(t.NextDueAt) {
				targets = append(targets, t)
			}
		}
		return err
	})
	if err != nil {
		a.log.Error("计划任务检查失败", "err", err)
		return
	}
	// 先排队，再根据结果推进下次时间：排上了（或已在排队/运行）才算本周期完成
	if pollDue {
		_, err := a.Enqueue(Job{Kind: JobPoll, Trigger: "schedule", Key: "poll:all"})
		a.advanceSchedule(err, func(tx *bolt.Tx, at func(Duration) time.Time) error {
			var s Settings
			if err := getJSON(tx, bSettings, "main", &s); err != nil || s.PollEvery <= 0 {
				return err
			}
			s.NextPollAt = at(s.PollEvery)
			return putJSON(tx, bSettings, "main", s)
		})
	}
	for _, t := range targets {
		_, err := a.Enqueue(Job{Kind: JobScan, Trigger: "schedule", Key: "scan:" + t.ID, TargetID: t.ID})
		id := t.ID
		a.advanceSchedule(err, func(tx *bolt.Tx, at func(Duration) time.Time) error {
			var cur ScanTarget
			if err := getJSON(tx, bTargets, id, &cur); err != nil {
				return nil // 已删除
			}
			cur.NextDueAt = at(cur.Every)
			return putJSON(tx, bTargets, id, cur)
		})
	}
}

// advanceSchedule 根据排队结果推进计划时间：成功则推进一个周期；队列满则稍后重试。
func (a *App) advanceSchedule(enqErr error, update func(*bolt.Tx, func(Duration) time.Time) error) {
	now := a.now()
	at := func(every Duration) time.Time { return now.Add(every.D()) }
	if enqErr != nil {
		a.log.Warn("计划任务未能排队，稍后重试", "err", enqErr)
		at = func(Duration) time.Time { return now.Add(queueFullRetry) }
	}
	if err := a.st.Update(func(tx *bolt.Tx) error { return update(tx, at) }); err != nil {
		a.log.Error("更新计划时间失败", "err", err)
	}
}
