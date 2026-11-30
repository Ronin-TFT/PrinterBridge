package server

import (
	"bytes"
	"time"

	bolt "go.etcd.io/bbolt"
)

// 索引 bucket。键都是 timeKey(时间, ID)，值是记录 ID；只能通过本文件的函数写入，
// 保证与主记录在同一个事务里同步更新。
var (
	bOutboxDue  = []byte("outbox_due")      // NextAt+ID：只包含待发送的通知
	bOutboxTime = []byte("outbox_time")     // CreatedAt+ID：全部通知
	bOutboxChan = []byte("outbox_chan")     // 渠道ID+0x00+CreatedAt+ID：只包含待发送的通知（找每个渠道最早的一条）
	bEventIdx   = []byte("alert_event_ids") // 事件 ID → 事件在 alert_events 中的键
	bJobsTime   = []byte("jobs_time")       // CreatedAt+ID：全部任务
)

// ---------- 发件箱 ----------

// saveDelivery 写入一条通知并更新索引。所有对 outbox 的写入都应经过这里。
func saveDelivery(tx *bolt.Tx, d Delivery) error {
	var old Delivery
	if getJSON(tx, bOutbox, d.ID, &old) == nil {
		if err := unindexDelivery(tx, old); err != nil {
			return err
		}
	}
	if err := putJSON(tx, bOutbox, d.ID, d); err != nil {
		return err
	}
	return indexDelivery(tx, d)
}

// deleteDelivery 删除一条通知及其索引。
func deleteDelivery(tx *bolt.Tx, id string) error {
	var old Delivery
	if getJSON(tx, bOutbox, id, &old) != nil {
		return nil
	}
	if err := unindexDelivery(tx, old); err != nil {
		return err
	}
	return del(tx, bOutbox, id)
}

func indexDelivery(tx *bolt.Tx, d Delivery) error {
	if err := tx.Bucket(bOutboxTime).Put(timeKey(d.CreatedAt, d.ID), []byte(d.ID)); err != nil {
		return err
	}
	if d.State == DeliveryPending {
		if err := tx.Bucket(bOutboxChan).Put(chanKey(d), []byte(d.ID)); err != nil {
			return err
		}
		return tx.Bucket(bOutboxDue).Put(timeKey(d.NextAt, d.ID), []byte(d.ID))
	}
	return nil
}

func chanKey(d Delivery) []byte {
	return append(append([]byte(d.ChannelID), 0), timeKey(d.CreatedAt, d.ID)...)
}

// channelHead 返回某个渠道最早创建的待发送通知。
func channelHead(tx *bolt.Tx, channelID string) (Delivery, bool) {
	prefix := append([]byte(channelID), 0)
	c := tx.Bucket(bOutboxChan).Cursor()
	for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
		var d Delivery
		if getJSON(tx, bOutbox, string(v), &d) == nil && d.State == DeliveryPending {
			return d, true
		}
	}
	return Delivery{}, false
}

func unindexDelivery(tx *bolt.Tx, d Delivery) error {
	if err := tx.Bucket(bOutboxTime).Delete(timeKey(d.CreatedAt, d.ID)); err != nil {
		return err
	}
	if err := tx.Bucket(bOutboxChan).Delete(chanKey(d)); err != nil {
		return err
	}
	return tx.Bucket(bOutboxDue).Delete(timeKey(d.NextAt, d.ID))
}

// pendingDeliveries 返回待发送的通知（按 NextAt 排序）。dueBy 不为零时只返回 NextAt 不晚于它的，
// 最多 limit 条（limit <= 0 表示不限）。
func pendingDeliveries(tx *bolt.Tx, dueBy time.Time, limit int) ([]Delivery, error) {
	var out []Delivery
	c := tx.Bucket(bOutboxDue).Cursor()
	for k, v := c.First(); k != nil && (limit <= 0 || len(out) < limit); k, v = c.Next() {
		if !dueBy.IsZero() && keyTime(k).After(dueBy) {
			break
		}
		var d Delivery
		if err := getJSON(tx, bOutbox, string(v), &d); err != nil {
			continue // 索引残留：主记录已不存在
		}
		out = append(out, d)
	}
	return out, nil
}

// dueFair 返回 NextAt 不晚于 dueBy 的待发送通知（按 NextAt 排序），最多 limit 条，每个渠道最多 perChannel 条；
// 最多检查到期索引中的 scan 条。
func dueFair(tx *bolt.Tx, dueBy time.Time, limit, perChannel, scan int) ([]Delivery, error) {
	var out []Delivery
	per := map[string]int{}
	c := tx.Bucket(bOutboxDue).Cursor()
	n := 0
	for k, v := c.First(); k != nil && len(out) < limit && n < scan; k, v = c.Next() {
		n++
		if keyTime(k).After(dueBy) {
			break
		}
		var d Delivery
		if err := getJSON(tx, bOutbox, string(v), &d); err != nil {
			continue // 索引残留：主记录已不存在
		}
		if per[d.ChannelID] >= perChannel {
			continue
		}
		per[d.ChannelID]++
		out = append(out, d)
	}
	return out, nil
}

// updatePending 对每条待发送的通知调用 fn；fn 返回 true 时保存修改后的记录。
func updatePending(tx *bolt.Tx, fn func(d *Delivery) bool) error {
	ds, err := pendingDeliveries(tx, time.Time{}, 0)
	if err != nil {
		return err
	}
	for _, d := range ds {
		if fn(&d) {
			if err := saveDelivery(tx, d); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---------- 告警事件 ----------

// putEvent 写入一个告警事件并记录 ID 索引。
func putEvent(tx *bolt.Tx, ev AlertEvent) error {
	k := timeKey(ev.At, ev.ID)
	if err := tx.Bucket(bEvents).Put(k, mustJSON(ev)); err != nil {
		return err
	}
	return tx.Bucket(bEventIdx).Put([]byte(ev.ID), k)
}

// findEvent 按 ID 查找事件。
func findEvent(tx *bolt.Tx, id string, ev *AlertEvent) error {
	k := tx.Bucket(bEventIdx).Get([]byte(id))
	if k == nil {
		return ErrNotFound
	}
	v := tx.Bucket(bEvents).Get(k)
	if v == nil {
		return ErrNotFound
	}
	return jsonUnmarshal(v, ev)
}

// pruneEvents 删除早于 cutoff 的事件及其索引，最多 limit 条。
func pruneEvents(tx *bolt.Tx, cutoff time.Time, limit int) (int, error) {
	b, idx := tx.Bucket(bEvents), tx.Bucket(bEventIdx)
	c := b.Cursor()
	n := 0
	for k, _ := c.First(); k != nil && n < limit; k, _ = c.First() {
		if !keyTime(k).Before(cutoff) {
			break
		}
		if len(k) > 8 {
			if err := idx.Delete(k[8:]); err != nil {
				return n, err
			}
		}
		if err := c.Delete(); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// ---------- 任务 ----------

// saveJob 写入任务并更新创建时间索引（CreatedAt 创建后不变）。
func saveJob(tx *bolt.Tx, j Job) error {
	if err := putJSON(tx, bJobs, j.ID, j); err != nil {
		return err
	}
	return tx.Bucket(bJobsTime).Put(timeKey(j.CreatedAt, j.ID), []byte(j.ID))
}

func deleteJob(tx *bolt.Tx, j Job) error {
	if err := tx.Bucket(bJobsTime).Delete(timeKey(j.CreatedAt, j.ID)); err != nil {
		return err
	}
	return del(tx, bJobs, j.ID)
}

// ---------- 按时间倒序分页 ----------

// pageNewest 按时间索引从新到旧读取记录：beforeKey 为 nil 时从最新开始，否则从这个索引键之前（更早）开始。
// load 读取一条记录并返回是否计入结果；最多计入 limit 条。
func pageNewest(tx *bolt.Tx, index []byte, beforeKey []byte, limit int, load func(id string) bool) {
	c := tx.Bucket(index).Cursor()
	var k, v []byte
	if beforeKey == nil {
		k, v = c.Last()
	} else {
		k, v = c.Seek(beforeKey)
		if k == nil {
			k, v = c.Last()
		} else {
			k, v = c.Prev() // Seek 定位到 beforeKey 本身（或之后），取更早的一条
		}
	}
	n := 0
	for ; k != nil && n < limit; k, v = c.Prev() {
		if load(string(v)) {
			n++
		}
	}
}

// pageCursor 计算“更早一页”的起点：before 是上一页最后一条的 ID，beforeAt 是它的创建时间（RFC 3339）。
// 那条记录还在时用它的创建时间；已被清理时用 beforeAt，翻页不会因为清理而中断。
func pageCursor(before, beforeAt string, created func(id string) (time.Time, bool)) ([]byte, error) {
	if before == "" {
		return nil, nil
	}
	if t, ok := created(before); ok {
		return timeKey(t, before), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, beforeAt); err == nil {
		return timeKey(t, before), nil
	}
	return nil, ErrNotFound
}

// ---------- 数据库升级 ----------

// buildIndexes 为旧数据库建立上面的索引（数据库版本 3）。
func buildIndexes(tx *bolt.Tx) error {
	ds, err := listJSON[Delivery](tx, bOutbox)
	if err != nil {
		return err
	}
	for _, d := range ds {
		if err := indexDelivery(tx, d); err != nil {
			return err
		}
	}
	jobs, err := listJSON[Job](tx, bJobs)
	if err != nil {
		return err
	}
	for _, j := range jobs {
		if err := tx.Bucket(bJobsTime).Put(timeKey(j.CreatedAt, j.ID), []byte(j.ID)); err != nil {
			return err
		}
	}
	idx := tx.Bucket(bEventIdx)
	return tx.Bucket(bEvents).ForEach(func(k, v []byte) error {
		if len(k) <= 8 || v == nil {
			return nil
		}
		return idx.Put(append([]byte(nil), k[8:]...), append([]byte(nil), k...))
	})
}
