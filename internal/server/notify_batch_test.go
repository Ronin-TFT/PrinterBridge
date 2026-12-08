package server

import (
	"fmt"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

// 同一渠道连续的离线告警合并成一条；中间夹着别的类型时只合并前面连续的部分。
func TestOfflineBatch(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	var first Delivery
	var firstEv AlertEvent
	err := a.st.Update(func(tx *bolt.Tx) error {
		for i := 0; i < 6; i++ {
			kind := EventFiring
			if i == 5 {
				kind = EventRecovered
			}
			ev := AlertEvent{ID: fmt.Sprintf("evt%d", i), EpisodeID: fmt.Sprintf("ep%d", i), Kind: kind, RuleKind: RuleOffline,
				PrinterID: fmt.Sprintf("p%d", i), PrinterName: fmt.Sprintf("P%d", i), PrinterIP: fmt.Sprintf("10.0.0.%d", i), At: now}
			if err := putEvent(tx, ev); err != nil {
				return err
			}
			d := Delivery{ID: fmt.Sprintf("dl%d", i), EventID: ev.ID, EpisodeID: ev.EpisodeID, EventKind: kind, ChannelID: "ch",
				State: DeliveryPending, NextAt: now, CreatedAt: now.Add(time.Duration(i) * time.Millisecond)}
			if err := saveDelivery(tx, d); err != nil {
				return err
			}
			if i == 0 {
				first, firstEv = d, ev
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var batch []batchItem
	_ = a.st.View(func(tx *bolt.Tx) error { batch = offlineBatch(tx, first, firstEv, now); return nil })
	if len(batch) != 4 {
		t.Fatalf("batch = %d, want 4 (stops at the recovered notice)", len(batch))
	}
	msg := batchMessage(firstEv, batch)
	if !strings.HasPrefix(msg, "5 台打印机无法连接") || !strings.Contains(msg, "P4（10.0.0.4）") {
		t.Fatalf("message: %q", msg)
	}
}

// 告警通知没发出（渠道曾不可用）后，提醒送达了：该渠道恢复时也应收到恢复通知。
func TestReminderClearsUnsent(t *testing.T) {
	a := newTestApp(t)
	now := time.Now()
	ev := AlertEvent{ID: "evr", EpisodeID: "ep", Kind: EventReminder, RuleID: "r", RuleKind: RuleOffline, PrinterID: "p", At: now}
	d := Delivery{ID: "dr", EventID: ev.ID, EpisodeID: "ep", EventKind: EventReminder, ChannelID: "ch"}
	key := alertKey(ev.RuleID, ev.PrinterID, ev.Subject)
	err := a.st.Update(func(tx *bolt.Tx) error {
		if err := putEvent(tx, ev); err != nil {
			return err
		}
		if err := putJSON(tx, bAlerts, key, AlertState{State: AlertFiring, EpisodeID: "ep", Unsent: []string{"other", "ch"}}); err != nil {
			return err
		}
		return markReached(tx, d)
	})
	if err != nil {
		t.Fatal(err)
	}
	var st AlertState
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bAlerts, key, &st) })
	if len(st.Unsent) != 1 || st.Unsent[0] != "other" {
		t.Fatalf("unsent = %v", st.Unsent)
	}
}
