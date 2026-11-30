package server

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

// 清理分批进行：每个写事务最多处理 maintBatch 条记录，批次之间让出数据库，
// 使轮询结果、客户端上报和管理操作不会被长时间挡住；一次清理最多运行 maintBudget，没做完的下次继续。
const (
	maintBatch  = 1000
	maintBudget = 30 * time.Second
)

// MaintReport 是最近一次清理的结果（设置页“系统”中显示）。
type MaintReport struct {
	At         time.Time `json:"at"`
	DurationMS int64     `json:"duration_ms"`
	History    int       `json:"history"`
	Events     int       `json:"events"`
	Jobs       int       `json:"jobs"`
	Deliveries int       `json:"deliveries"`
	Sessions   int       `json:"sessions"`
	Incomplete bool      `json:"incomplete,omitempty"` // 超出时间预算或服务停止，剩下的下次继续
	Error      string    `json:"error,omitempty"`
}

type maintState struct {
	mu   sync.Mutex
	last *MaintReport
}

func (m *maintState) set(r MaintReport) { m.mu.Lock(); m.last = &r; m.mu.Unlock() }
func (m *maintState) get() *MaintReport {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.last == nil {
		return nil
	}
	r := *m.last
	return &r
}

// runMaintenance 每小时清理过期数据。
func (a *App) runMaintenance(ctx context.Context) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	a.maintain(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.maintain(ctx)
		}
	}
}

var errBudget = errors.New("超出本次清理的时间预算")

func (a *App) maintain(ctx context.Context) MaintReport {
	start := time.Now()
	now := a.now()
	rep := MaintReport{At: now}
	stop := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(start) > maintBudget {
			return errBudget
		}
		return nil
	}
	err := a.prune(now, &rep, stop)
	rep.DurationMS = time.Since(start).Milliseconds()
	switch {
	case err == nil:
	case errors.Is(err, errBudget) || errors.Is(err, context.Canceled):
		rep.Incomplete = true
	default:
		rep.Error = err.Error()
	}
	a.maint.set(rep)
	total := rep.History + rep.Events + rep.Jobs + rep.Deliveries + rep.Sessions
	switch {
	case rep.Error != "":
		a.log.Error("清理过期数据失败", "err", rep.Error, "deleted", total, "ms", rep.DurationMS)
	case total > 0 || rep.Incomplete:
		a.log.Info("清理过期数据", "history", rep.History, "events", rep.Events, "jobs", rep.Jobs,
			"deliveries", rep.Deliveries, "sessions", rep.Sessions, "ms", rep.DurationMS, "incomplete", rep.Incomplete)
	}
	return rep
}

func (a *App) prune(now time.Time, rep *MaintReport, stop func() error) error {
	s, err := a.settings()
	if err != nil {
		return err
	}
	days := s.RetentionDays
	if days <= 0 {
		days = 30
	}
	// 耗材历史：按打印机、槽位顺序分批，下一批从上次停下的位置继续
	var pos HistoryPos
	for {
		if err := stop(); err != nil {
			return err
		}
		n, next, done, err := a.st.PruneHistory(now.AddDate(0, 0, -days), maintBatch, pos)
		rep.History += n
		if err != nil {
			return err
		}
		if done {
			break
		}
		pos = next
	}
	// 告警事件（保留 180 天）
	for {
		if err := stop(); err != nil {
			return err
		}
		var n int
		err := a.st.Update(func(tx *bolt.Tx) error {
			var err error
			n, err = pruneEvents(tx, now.AddDate(0, 0, -180), maintBatch)
			return err
		})
		rep.Events += n
		if err != nil {
			return err
		}
		if n < maintBatch {
			break
		}
	}
	// 已结束的任务、已结束的通知（保留 30 天）：沿创建时间索引从最早的开始
	cutoff := now.AddDate(0, 0, -30)
	if err := a.pruneIndexed(bJobsTime, cutoff, &rep.Jobs, stop, func(tx *bolt.Tx, key []byte, id string) (bool, error) {
		var j Job
		if getJSON(tx, bJobs, id, &j) != nil {
			return false, tx.Bucket(bJobsTime).Delete(key) // 主记录已不存在：只清索引
		}
		if j.State == JobQueued || j.State == JobRunning {
			return false, nil
		}
		return true, deleteJob(tx, j)
	}); err != nil {
		return err
	}
	if err := a.pruneIndexed(bOutboxTime, cutoff, &rep.Deliveries, stop, func(tx *bolt.Tx, key []byte, id string) (bool, error) {
		var d Delivery
		if getJSON(tx, bOutbox, id, &d) != nil {
			return false, tx.Bucket(bOutboxTime).Delete(key) // 主记录已不存在：只清索引
		}
		if d.State == DeliveryPending {
			return false, nil
		}
		return true, deleteDelivery(tx, id)
	}); err != nil {
		return err
	}
	// 过期的登录会话
	var after []byte
	for {
		if err := stop(); err != nil {
			return err
		}
		done := false
		err := a.st.Update(func(tx *bolt.Tx) error {
			n, last, d, err := pruneSessions(tx, now, after, maintBatch)
			if err == nil {
				rep.Sessions += n
				after, done = last, d
			}
			return err
		})
		if err != nil || done || after == nil {
			return err
		}
	}
}

// pruneIndexed 按时间索引从最早的记录开始，逐批检查早于 cutoff 的记录，由 drop 决定是否删除。
// 每批一个写事务；不删除的记录（如仍在进行的任务）跳过，下一批从上次停下的位置继续。
func (a *App) pruneIndexed(index []byte, cutoff time.Time, count *int, stop func() error,
	drop func(tx *bolt.Tx, key []byte, id string) (bool, error)) error {
	var after []byte
	for {
		if err := stop(); err != nil {
			return err
		}
		done := false
		err := a.st.Update(func(tx *bolt.Tx) error {
			c := tx.Bucket(index).Cursor()
			var k, v []byte
			if after == nil {
				k, v = c.First()
			} else {
				k, v = c.Seek(after)
				if k != nil && bytes.Equal(k, after) {
					k, v = c.Next()
				}
			}
			// 先收集，再删除（边遍历边删除会让游标跳过记录）
			type item struct{ key, id []byte }
			var batch []item
			for ; k != nil && len(batch) < maintBatch; k, v = c.Next() {
				if !keyTime(k).Before(cutoff) {
					done = true
					break
				}
				batch = append(batch, item{append([]byte(nil), k...), append([]byte(nil), v...)})
			}
			if k == nil {
				done = true
			}
			for _, it := range batch {
				ok, err := drop(tx, it.key, string(it.id))
				if err != nil {
					return err
				}
				if ok {
					*count++
				}
				after = it.key
			}
			return nil
		})
		if err != nil || done {
			return err
		}
	}
}
