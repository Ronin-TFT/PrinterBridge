package server

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func countKeys(t *testing.T, a *App, bucket []byte) int {
	t.Helper()
	n := 0
	_ = a.st.View(func(tx *bolt.Tx) error { n = tx.Bucket(bucket).Stats().KeyN; return nil })
	return n
}

// 旧数据库（版本 2，没有索引）打开后自动建立索引。
func TestMigrateBuildsIndexes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "printerbridge.db")
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ev := AlertEvent{ID: "evt_old", Kind: EventFiring, At: now}
	err = st.Update(func(tx *bolt.Tx) error {
		// 模拟旧版本直接写入的数据，并去掉索引、把版本改回 2
		if err := tx.Bucket(bEvents).Put(timeKey(now, ev.ID), mustJSON(ev)); err != nil {
			return err
		}
		if err := putJSON(tx, bOutbox, "dl_old", Delivery{ID: "dl_old", EventID: ev.ID, State: DeliveryPending, NextAt: now, CreatedAt: now}); err != nil {
			return err
		}
		if err := putJSON(tx, bJobs, "job_old", Job{ID: "job_old", State: JobSucceeded, CreatedAt: now}); err != nil {
			return err
		}
		for _, b := range [][]byte{bOutboxDue, bOutboxTime, bOutboxChan, bEventIdx, bJobsTime} {
			if err := tx.DeleteBucket(b); err != nil {
				return err
			}
		}
		return tx.Bucket(bMeta).Put([]byte("schema"), []byte{2})
	})
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	st, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	err = st.View(func(tx *bolt.Tx) error {
		var got AlertEvent
		if err := findEvent(tx, ev.ID, &got); err != nil {
			return fmt.Errorf("事件索引：%w", err)
		}
		if ds, _ := pendingDeliveries(tx, now, 0); len(ds) != 1 {
			return fmt.Errorf("待发送索引应有 1 条，得到 %d", len(ds))
		}
		if tx.Bucket(bJobsTime).Stats().KeyN != 1 || tx.Bucket(bOutboxTime).Stats().KeyN != 1 {
			return fmt.Errorf("时间索引不对")
		}
		if v := tx.Bucket(bMeta).Get([]byte("schema")); v[0] != schemaVersion {
			return fmt.Errorf("版本应为 %d", schemaVersion)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// 状态变化时待发送索引同步更新；发送成功后不再出现在待发送索引里。
func TestDeliveryIndexFollowsState(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	d := Delivery{ID: "dl_1", EventID: "evt_x", State: DeliveryPending, NextAt: now.Add(time.Hour), CreatedAt: now}
	upd := func(fn func(tx *bolt.Tx) error) {
		t.Helper()
		if err := a.st.Update(fn); err != nil {
			t.Fatal(err)
		}
	}
	upd(func(tx *bolt.Tx) error { return saveDelivery(tx, d) })
	pending := func(by time.Time) int {
		var n int
		_ = a.st.View(func(tx *bolt.Tx) error { ds, _ := pendingDeliveries(tx, by, 0); n = len(ds); return nil })
		return n
	}
	if pending(now) != 0 || pending(now.Add(2*time.Hour)) != 1 {
		t.Fatal("未到期的通知不应出现在到期列表里")
	}
	d.NextAt = now.Add(-time.Minute) // 改为已到期
	upd(func(tx *bolt.Tx) error { return saveDelivery(tx, d) })
	if pending(now) != 1 || countKeys(t, a, bOutboxDue) != 1 {
		t.Fatal("修改 NextAt 后旧索引应删除、新索引应生效")
	}
	d.State = DeliverySent
	upd(func(tx *bolt.Tx) error { return saveDelivery(tx, d) })
	if countKeys(t, a, bOutboxDue) != 0 || countKeys(t, a, bOutboxTime) != 1 {
		t.Fatal("已发送的通知应离开待发送索引、保留在时间索引")
	}
	upd(func(tx *bolt.Tx) error { return deleteDelivery(tx, d.ID) })
	if countKeys(t, a, bOutboxTime) != 0 || countKeys(t, a, bOutbox) != 0 {
		t.Fatal("删除后不应留下索引")
	}
}

// 任务和通知记录按时间倒序分页。
func TestPagination(t *testing.T) {
	a := newTestApp(t)
	c := adminClient(t, a)
	base := time.Now().Add(-time.Hour)
	if err := a.st.Update(func(tx *bolt.Tx) error {
		for i := range 7 {
			at := base.Add(time.Duration(i) * time.Minute)
			if err := saveJob(tx, Job{ID: fmt.Sprintf("job_%d", i), Kind: JobPoll, State: JobSucceeded, CreatedAt: at}); err != nil {
				return err
			}
			if err := saveDelivery(tx, Delivery{ID: fmt.Sprintf("dl_%d", i), State: DeliverySent, CreatedAt: at}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	before := ""
	for page := 0; page < 5; page++ {
		var jobs []Job
		path := "/jobs?limit=3"
		if before != "" {
			path += "&before=" + before
		}
		if code := c.do("GET", path, nil, &jobs); code != 200 {
			t.Fatalf("GET %s：%d", path, code)
		}
		if len(jobs) == 0 {
			break
		}
		for _, j := range jobs {
			ids = append(ids, j.ID)
		}
		before = jobs[len(jobs)-1].ID
	}
	if fmt.Sprint(ids) != "[job_6 job_5 job_4 job_3 job_2 job_1 job_0]" {
		t.Fatalf("任务分页顺序不对：%v", ids)
	}
	var ds []Delivery
	if code := c.do("GET", "/deliveries?limit=2&before=dl_3", nil, &ds); code != 200 || len(ds) != 2 || ds[0].ID != "dl_2" || ds[1].ID != "dl_1" {
		t.Fatalf("通知记录分页不对：%v", ds)
	}
	// 上一页最后一条已被清理：带上它的创建时间仍能继续翻页；不带则返回 404
	var gone Delivery
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bOutbox, "dl_3", &gone) })
	if err := a.st.Update(func(tx *bolt.Tx) error { return deleteDelivery(tx, "dl_3") }); err != nil {
		t.Fatal(err)
	}
	at := url.QueryEscape(gone.CreatedAt.Format(time.RFC3339Nano))
	ds = nil
	if code := c.do("GET", "/deliveries?limit=2&before=dl_3&before_at="+at, nil, &ds); code != 200 || len(ds) != 2 || ds[0].ID != "dl_2" {
		t.Fatalf("边界记录被清理后应能继续翻页：%d %v", code, ds)
	}
	if code := c.do("GET", "/deliveries?limit=2&before=dl_3", nil, nil); code != 404 {
		t.Fatalf("没有 before_at 时应返回 404，得到 %d", code)
	}
}

// 清理分批进行，能处理超过一批的数据，跳过仍在进行的任务和待发送的通知，超出时间预算时下次继续。
func TestMaintenanceBatches(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	old := now.AddDate(0, 0, -40)
	total := maintBatch*2 + 10
	if err := a.st.Update(func(tx *bolt.Tx) error {
		for i := range total {
			at := old.Add(time.Duration(i) * time.Second)
			if err := saveJob(tx, Job{ID: fmt.Sprintf("job_%05d", i), State: JobSucceeded, CreatedAt: at}); err != nil {
				return err
			}
			if err := saveDelivery(tx, Delivery{ID: fmt.Sprintf("dl_%05d", i), State: DeliverySent, CreatedAt: at}); err != nil {
				return err
			}
		}
		// 不应删除：仍在排队的旧任务、待发送的旧通知、最近的任务
		if err := saveJob(tx, Job{ID: "job_queued", State: JobQueued, CreatedAt: old}); err != nil {
			return err
		}
		if err := saveDelivery(tx, Delivery{ID: "dl_pending", State: DeliveryPending, NextAt: now, CreatedAt: old}); err != nil {
			return err
		}
		return saveJob(tx, Job{ID: "job_new", State: JobSucceeded, CreatedAt: now})
	}); err != nil {
		t.Fatal(err)
	}

	// 第一次：只允许运行一批就“超时”
	calls := 0
	rep := MaintReport{}
	err := a.prune(now, &rep, func() error {
		calls++
		if calls > 4 { // 历史、事件各一次检查，任务两批
			return errBudget
		}
		return nil
	})
	if err != errBudget || rep.Jobs == 0 || rep.Jobs >= total {
		t.Fatalf("应在中途停下：%v %+v", err, rep)
	}
	// 第二次：正常运行，清理剩余部分
	r2 := a.maintain(context.Background())
	if r2.Incomplete || r2.Error != "" {
		t.Fatalf("清理应完成：%+v", r2)
	}
	if got := rep.Jobs + r2.Jobs; got != total {
		t.Fatalf("应删除 %d 个旧任务，实际 %d", total, got)
	}
	if r2.Deliveries+rep.Deliveries != total {
		t.Fatalf("应删除 %d 条旧通知，实际 %d", total, r2.Deliveries+rep.Deliveries)
	}
	if countKeys(t, a, bJobs) != 2 || countKeys(t, a, bJobsTime) != 2 {
		t.Fatalf("应只剩排队中和最近的任务：%d", countKeys(t, a, bJobs))
	}
	if countKeys(t, a, bOutbox) != 1 || countKeys(t, a, bOutboxTime) != 1 || countKeys(t, a, bOutboxDue) != 1 {
		t.Fatal("待发送的通知应保留，且索引一致")
	}
	if m := a.maint.get(); m == nil || m.Jobs != r2.Jobs {
		t.Fatal("应记录最近一次清理的结果")
	}
}

// 待发送通知很少、历史记录很多时，发件箱每轮的工作量不随历史增长。
func BenchmarkDispatchIdle(b *testing.B) {
	for _, n := range []int{1000, 20000} {
		b.Run(fmt.Sprintf("history=%d", n), func(b *testing.B) {
			a, err := New(testConfig(b.TempDir()), Options{Device: &fakeDevice{}, Logger: quietLog()})
			if err != nil {
				b.Fatal(err)
			}
			defer a.Close()
			now := time.Now()
			_ = a.st.Update(func(tx *bolt.Tx) error {
				for i := range n {
					at := now.Add(-time.Duration(i) * time.Minute)
					ev := AlertEvent{ID: fmt.Sprintf("evt_%d", i), Kind: EventFiring, At: at}
					if err := putEvent(tx, ev); err != nil {
						return err
					}
					if err := saveDelivery(tx, Delivery{ID: fmt.Sprintf("dl_%d", i), EventID: ev.ID, State: DeliverySent, CreatedAt: at}); err != nil {
						return err
					}
				}
				return nil
			})
			b.ResetTimer()
			for b.Loop() {
				a.dispatchDue(context.Background())
			}
		})
	}
}

// 同一个群机器人积压的通知：本轮只发一条，其余按间隔推迟，不挡住其他渠道。
func TestSpreadIMBacklog(t *testing.T) {
	t0 := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	a, _ := clockApp(t, t0)
	var due []Delivery
	if err := a.st.Update(func(tx *bolt.Tx) error {
		if err := putJSON(tx, bChannels, "ch_im", Channel{ID: "ch_im", Kind: ChannelWeCom, Enabled: true}); err != nil {
			return err
		}
		if err := putJSON(tx, bChannels, "ch_web", Channel{ID: "ch_web", Kind: ChannelWebhook, Enabled: true}); err != nil {
			return err
		}
		for i := range 5 {
			d := Delivery{ID: fmt.Sprintf("dl_im_%d", i), ChannelID: "ch_im", State: DeliveryPending, NextAt: t0, CreatedAt: t0.Add(time.Duration(i) * time.Second)}
			due = append(due, d)
			if err := saveDelivery(tx, d); err != nil {
				return err
			}
		}
		d := Delivery{ID: "dl_web", ChannelID: "ch_web", State: DeliveryPending, NextAt: t0, CreatedAt: t0.Add(time.Minute)}
		due = append(due, d)
		return saveDelivery(tx, d)
	}); err != nil {
		t.Fatal(err)
	}
	out := a.orderByChannel(due)
	if len(out) != 2 || out[0].ID != "dl_im_0" || out[1].ID != "dl_web" {
		t.Fatalf("本轮应只发最早的群消息和 Webhook：%v", out)
	}
	_ = a.st.View(func(tx *bolt.Tx) error {
		for i := 1; i < 5; i++ {
			var d Delivery
			_ = getJSON(tx, bOutbox, fmt.Sprintf("dl_im_%d", i), &d)
			if want := t0.Add(time.Duration(i) * imMinGap); !d.NextAt.Equal(want) {
				t.Errorf("第 %d 条应推迟到 %s，得到 %s", i, want, d.NextAt)
			}
		}
		ds, _ := pendingDeliveries(tx, t0, 0)
		if len(ds) != 2 {
			t.Errorf("现在到期的应只剩 2 条，得到 %d", len(ds))
		}
		return nil
	})
}

// 会话清理分批进行，超过一批也能全部清完，未过期的保留。
func TestPruneSessionsBatches(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	total := maintBatch + 500
	if err := a.st.Update(func(tx *bolt.Tx) error {
		for i := range total {
			s := Session{CreatedAt: now.AddDate(0, 0, -60), LastSeen: now.AddDate(0, 0, -60)}
			if i%2 == 0 {
				s = Session{CreatedAt: now, LastSeen: now}
			}
			if err := putJSON(tx, bSessions, fmt.Sprintf("s_%05d", i), s); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rep := a.maintain(context.Background())
	if rep.Sessions != total/2 || countKeys(t, a, bSessions) != total-total/2 {
		t.Fatalf("应删除 %d 个过期会话：删除 %d，剩余 %d", total/2, rep.Sessions, countKeys(t, a, bSessions))
	}
}

// 同一个群机器人：被推迟的“恢复”不会被之后产生的新“告警”超过。
func TestSpreadIMKeepsOrderAcrossTicks(t *testing.T) {
	t0 := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	a, _ := clockApp(t, t0)
	recovery := Delivery{ID: "dl_recover", ChannelID: "ch_im", State: DeliveryPending, CreatedAt: t0, NextAt: t0.Add(time.Minute)}
	firing := Delivery{ID: "dl_fire", ChannelID: "ch_im", State: DeliveryPending, CreatedAt: t0.Add(10 * time.Second), NextAt: t0.Add(10 * time.Second)}
	if err := a.st.Update(func(tx *bolt.Tx) error {
		if err := putJSON(tx, bChannels, "ch_im", Channel{ID: "ch_im", Kind: ChannelWeCom, Enabled: true}); err != nil {
			return err
		}
		if err := saveDelivery(tx, recovery); err != nil {
			return err
		}
		return saveDelivery(tx, firing)
	}); err != nil {
		t.Fatal(err)
	}
	// t0+10s：新告警到期，但更早的恢复还没到期，新告警必须让路
	if out := a.orderByChannel([]Delivery{firing}); len(out) != 0 {
		t.Fatalf("新告警不应先于更早的恢复发送：%v", out)
	}
	var got Delivery
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bOutbox, firing.ID, &got) })
	if !got.NextAt.After(recovery.NextAt) {
		t.Fatalf("新告警应排在恢复之后，NextAt=%s", got.NextAt)
	}
	// t0+60s：恢复先发
	if out := a.orderByChannel([]Delivery{recovery}); len(out) != 1 || out[0].ID != recovery.ID {
		t.Fatalf("恢复应先发送：%v", out)
	}
}

// 队首等待很久的重试时，后面的通知最多推迟 imHeadRecheck（再加发送间隔）就重新检查；
// 队首被取消后，下一条立即成为队首并可以发送。
func TestSpreadIMHeadBackoffCapped(t *testing.T) {
	t0 := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	a, clk := clockApp(t, t0)
	head := Delivery{ID: "dl_head", ChannelID: "ch_im", State: DeliveryPending, CreatedAt: t0, NextAt: t0.Add(time.Hour)}
	next := Delivery{ID: "dl_next", ChannelID: "ch_im", State: DeliveryPending, CreatedAt: t0.Add(time.Second), NextAt: t0}
	if err := a.st.Update(func(tx *bolt.Tx) error {
		if err := putJSON(tx, bChannels, "ch_im", Channel{ID: "ch_im", Kind: ChannelWeCom, Enabled: true}); err != nil {
			return err
		}
		if err := saveDelivery(tx, head); err != nil {
			return err
		}
		return saveDelivery(tx, next)
	}); err != nil {
		t.Fatal(err)
	}
	if out := a.orderByChannel([]Delivery{next}); len(out) != 0 {
		t.Fatalf("队首还在时不应发送后面的：%v", out)
	}
	var got Delivery
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bOutbox, next.ID, &got) })
	if limit := t0.Add(imHeadRecheck + imMinGap); got.NextAt.After(limit) {
		t.Fatalf("后面的通知推迟太久：%s（最多 %s）", got.NextAt, limit)
	}
	// 队首被取消
	if err := a.st.Update(func(tx *bolt.Tx) error {
		head.State = DeliveryCancelled
		return saveDelivery(tx, head)
	}); err != nil {
		t.Fatal(err)
	}
	now := got.NextAt
	clk.Set(now)
	if out := a.orderByChannel([]Delivery{got}); len(out) != 1 || out[0].ID != next.ID {
		t.Fatalf("队首取消后应发送下一条：%v", out)
	}
}

// 维护时段生效时，超出本轮发送批次的、以及本轮被群机器人限频推迟的离线通知也会被取消。
func TestMaintenanceCancelsBeyondBatch(t *testing.T) {
	t0 := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	a, _ := clockApp(t, t0)
	total := dispatchBatch + 50
	if err := a.st.Update(func(tx *bolt.Tx) error {
		if err := putJSON(tx, bMaint, "mw", MaintWindow{ID: "mw", Enabled: true, Kind: MaintOnce, From: t0.Add(-time.Hour), To: t0.Add(time.Hour)}); err != nil {
			return err
		}
		if err := putJSON(tx, bChannels, "ch", Channel{ID: "ch", Kind: ChannelWebhook}); err != nil {
			return err
		}
		// 同一个群机器人的多条：除队首外本轮会被推迟，不经过 deliver()，也必须取消
		if err := putJSON(tx, bChannels, "ch_im", Channel{ID: "ch_im", Kind: ChannelWeCom}); err != nil {
			return err
		}
		if err := putJSON(tx, bPrinters, "p1", PrinterRecord{ID: "p1"}); err != nil {
			return err
		}
		for i := range total {
			ev := AlertEvent{ID: fmt.Sprintf("ev_%03d", i), Kind: EventFiring, RuleKind: RuleOffline, PrinterID: "p1", At: t0}
			if err := putEvent(tx, ev); err != nil {
				return err
			}
			ch := "ch"
			if i < 5 {
				ch = "ch_im"
			}
			d := Delivery{ID: fmt.Sprintf("dl_%03d", i), EventID: ev.ID, ChannelID: ch, State: DeliveryPending,
				CreatedAt: t0.Add(time.Duration(i) * time.Millisecond), NextAt: t0.Add(-time.Minute)}
			if err := saveDelivery(tx, d); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	a.dispatchDue(context.Background())
	_ = a.st.View(func(tx *bolt.Tx) error {
		if ds, _ := pendingDeliveries(tx, time.Time{}, 0); len(ds) != 0 {
			t.Errorf("维护时段内的离线通知应全部取消，还剩 %d 条待发送", len(ds))
		}
		return nil
	})
}

// 耗材历史分批清理：每批的工作量有上限（包括只检查、没有可删读数的槽位），按位置继续，最终全部清完。
// 上限很小（甚至 0、1）时也必须每批都有进展。
func TestPruneHistoryCursor(t *testing.T) {
	for _, lim := range []int{0, 1, 2, 7} {
		t.Run(fmt.Sprint(lim), func(t *testing.T) {
			a := newTestApp(t)
			now := time.Now()
			cutoff := now.AddDate(0, 0, -30)
			if err := a.st.Update(func(tx *bolt.Tx) error {
				root := tx.Bucket(bHistory)
				for p := range 4 {
					pb, err := root.CreateBucketIfNotExists(fmt.Appendf(nil, "p%d", p))
					if err != nil {
						return err
					}
					for s := range 5 {
						sb, err := pb.CreateBucketIfNotExists(fmt.Appendf(nil, "s%d", s))
						if err != nil {
							return err
						}
						for i := range 3 { // 3 条过期 + 1 条保留
							if err := sb.Put(timeKey(cutoff.Add(-time.Duration(i+1)*time.Hour), ""), []byte("{}")); err != nil {
								return err
							}
						}
						if err := sb.Put(timeKey(now, ""), []byte("{}")); err != nil {
							return err
						}
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			var pos HistoryPos
			total, batches := 0, 0
			for {
				n, next, done, err := a.st.PruneHistory(cutoff, lim, pos)
				if err != nil {
					t.Fatal(err)
				}
				if n > max(lim, 2) {
					t.Fatalf("一批删除了 %d 条，超过上限", n)
				}
				total += n
				batches++
				if done {
					break
				}
				if batches > 100 {
					t.Fatal("没有结束")
				}
				pos = next
			}
			if total != 4*5*3 {
				t.Fatalf("应删除 60 条，删除了 %d", total)
			}
			// 已经清完：再跑一次只检查，不删除
			if n, _, _, _ := a.st.PruneHistory(cutoff, 1000, HistoryPos{}); n != 0 {
				t.Fatalf("不应再删除，删除了 %d", n)
			}
			_ = a.st.View(func(tx *bolt.Tx) error {
				left := 0
				_ = tx.Bucket(bHistory).ForEachBucket(func(pk []byte) error {
					pb := tx.Bucket(bHistory).Bucket(pk)
					return pb.ForEachBucket(func(sk []byte) error { left += pb.Bucket(sk).Stats().KeyN; return nil })
				})
				if left != 20 {
					t.Errorf("应保留 20 条未过期读数，剩 %d", left)
				}
				return nil
			})

		})
	}
}
