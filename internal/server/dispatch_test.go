package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

// queueDeliveries 新建一个指向 url 的 Webhook 渠道，并放入 n 条已到期的通知（创建时间从 created 起逐秒递增）。
func queueDeliveries(t *testing.T, a *App, chID, url string, n int, created time.Time) {
	t.Helper()
	if err := a.st.Update(func(tx *bolt.Tx) error {
		ch := Channel{ID: chID, Name: chID, Kind: ChannelWebhook, Enabled: true}
		ch.URLEnc, _ = a.sec.Seal(url, "channel/"+ch.ID+"/url")
		ch.SecretEn, _ = a.sec.Seal("", "channel/"+ch.ID+"/secret")
		if err := putJSON(tx, bChannels, ch.ID, ch); err != nil {
			return err
		}
		for i := range n {
			at := created.Add(time.Duration(i) * time.Second)
			ev := AlertEvent{ID: fmt.Sprintf("evt_%s_%d", chID, i), Kind: "recovered", PrinterName: "p", Message: "m", At: at}
			if err := putEvent(tx, ev); err != nil {
				return err
			}
			d := Delivery{ID: fmt.Sprintf("dl_%s_%d", chID, i), EventID: ev.ID, ChannelID: chID, State: DeliveryPending, CreatedAt: at, NextAt: at}
			if err := saveDelivery(tx, d); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// 一个渠道响应很慢时，其他渠道的通知照常发出，不用等它。
func TestSlowChannelDoesNotBlockOthers(t *testing.T) {
	a := newTestApp(t)
	release := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
	}))
	defer slow.Close()
	fastHit := make(chan struct{}, 10)
	fast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fastHit <- struct{}{} }))
	defer fast.Close()
	t0 := time.Now().Add(-time.Minute)
	queueDeliveries(t, a, "ch_slow", slow.URL, 1, t0) // 更早创建：串行发送时会先发它
	queueDeliveries(t, a, "ch_fast", fast.URL, 1, t0.Add(time.Second))
	done := make(chan struct{})
	go func() { a.dispatchDue(context.Background()); close(done) }()
	select {
	case <-fastHit:
	case <-time.After(3 * time.Second):
		t.Fatal("慢渠道挡住了其他渠道")
	}
	close(release)
	<-done
	for _, d := range deliveries(a) {
		if d.State != DeliverySent {
			t.Fatalf("两条都应发送成功：%+v", d)
		}
	}
}

// 渠道连不上（需要重试）时：本轮只尝试一次，这个渠道其余的通知一起推迟，不计发送次数。
func TestFailingChannelDefersRest(t *testing.T) {
	a := newTestApp(t)
	var hits atomic.Int32
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer down.Close()
	queueDeliveries(t, a, "ch_down", down.URL, 3, time.Now().Add(-time.Minute))
	a.dispatchDue(context.Background())
	if hits.Load() != 1 {
		t.Fatalf("应只尝试 1 次，实际 %d 次", hits.Load())
	}
	var first time.Time
	_ = a.st.View(func(tx *bolt.Tx) error {
		for i := range 3 {
			var d Delivery
			_ = getJSON(tx, bOutbox, fmt.Sprintf("dl_ch_down_%d", i), &d)
			if d.State != DeliveryPending {
				t.Fatalf("应仍在等待重试：%+v", d)
			}
			if i == 0 {
				first = d.NextAt
				if d.Attempts != 1 {
					t.Fatalf("第一条应计 1 次：%+v", d)
				}
				continue
			}
			if d.Attempts != 0 || d.NextAt.Before(first) {
				t.Fatalf("其余的应推迟到第一条的重试时间且不计次数：%+v（第一条 %s）", d, first)
			}
		}
		ds, _ := pendingDeliveries(tx, time.Now(), 0)
		if len(ds) != 0 {
			t.Fatalf("现在不应还有到期的通知：%d", len(ds))
		}
		return nil
	})
}

func TestRetryDelayJitter(t *testing.T) {
	seen := map[time.Duration]bool{}
	for range 50 {
		d := retryDelay(2)
		if d < 54*time.Second || d > 66*time.Second {
			t.Fatalf("1 分钟的重试间隔应在 ±10%% 以内：%s", d)
		}
		seen[d] = true
	}
	if len(seen) < 2 {
		t.Fatal("重试间隔应有随机抖动")
	}
	if d := retryDelay(99); d < 270*time.Second || d > 330*time.Second {
		t.Fatalf("之后每 5 分钟一次：%s", d)
	}
}

// Webhook 也按创建顺序：较早的通知在等待重试时，同一渠道较新的通知不会先发出。
func TestWebhookKeepsOrderAcrossRetry(t *testing.T) {
	a := newTestApp(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	t0 := time.Now().Add(-time.Minute)
	queueDeliveries(t, a, "ch_w", srv.URL, 2, t0)
	// 第一条（较早创建）等待重试，第二条已到期
	_ = a.st.Update(func(tx *bolt.Tx) error {
		var d Delivery
		_ = getJSON(tx, bOutbox, "dl_ch_w_0", &d)
		d.Attempts, d.NextAt = 1, time.Now().Add(10*time.Minute)
		return saveDelivery(tx, d)
	})
	a.dispatchDue(context.Background())
	if hits.Load() != 0 {
		t.Fatal("较新的通知不应超过等待重试的较早通知")
	}
	_ = a.st.View(func(tx *bolt.Tx) error {
		var d Delivery
		_ = getJSON(tx, bOutbox, "dl_ch_w_1", &d)
		if d.State != DeliveryPending || !d.NextAt.After(time.Now()) || d.NextAt.After(time.Now().Add(imHeadRecheck+time.Second)) {
			t.Fatalf("应推迟（最多 %s 后重新检查）：%+v", imHeadRecheck, d)
		}
		return nil
	})
}

// 每个渠道每轮最多取 dispatchPerChannel 条：积压很多的渠道不会占满整轮。
func TestDueFairPerChannel(t *testing.T) {
	a := newTestApp(t)
	t0 := time.Now().Add(-time.Hour)
	queueDeliveries(t, a, "ch_big", "http://127.0.0.1:1/", 300, t0)
	queueDeliveries(t, a, "ch_small", "http://127.0.0.1:1/", 1, time.Now().Add(-time.Second))
	_ = a.st.View(func(tx *bolt.Tx) error {
		ds, _ := dueFair(tx, time.Now(), dispatchBatch, dispatchPerChannel, dispatchScan)
		per := map[string]int{}
		for _, d := range ds {
			per[d.ChannelID]++
		}
		if per["ch_big"] != dispatchPerChannel || per["ch_small"] != 1 {
			t.Fatalf("每个渠道最多 %d 条：%v", dispatchPerChannel, per)
		}
		return nil
	})
}

// 本轮没有选中同一渠道更早的通知时，较新的通知不会先发出。
func TestDeliverWaitsForEarlierInChannel(t *testing.T) {
	a := newTestApp(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	queueDeliveries(t, a, "ch_o", srv.URL, 3, time.Now().Add(-time.Minute))
	// 模拟本轮只选中了第 0 条和第 2 条
	var ds []Delivery
	_ = a.st.View(func(tx *bolt.Tx) error {
		for _, id := range []string{"dl_ch_o_0", "dl_ch_o_2"} {
			var d Delivery
			_ = getJSON(tx, bOutbox, id, &d)
			ds = append(ds, d)
		}
		return nil
	})
	a.deliverByChannel(context.Background(), a.orderByChannel(ds))
	if hits.Load() != 1 {
		t.Fatalf("应只发出第 0 条：%d", hits.Load())
	}
	for _, d := range deliveries(a) {
		if d.ID == "dl_ch_o_2" && (d.State != DeliveryPending || !d.NextAt.After(time.Now())) {
			t.Fatalf("第 2 条应等第 1 条发出后再发：%+v", d)
		}
	}
	// 之后几轮内按顺序全部发出
	for range 3 {
		_ = a.st.Update(func(tx *bolt.Tx) error {
			for _, d := range mustPending(tx) {
				d.NextAt = time.Now().Add(-time.Second)
				_ = saveDelivery(tx, d)
			}
			return nil
		})
		a.dispatchDue(context.Background())
	}
	if hits.Load() != 3 {
		t.Fatalf("应全部发出：%d", hits.Load())
	}
}

func mustPending(tx *bolt.Tx) []Delivery { ds, _ := pendingDeliveries(tx, time.Time{}, 0); return ds }
