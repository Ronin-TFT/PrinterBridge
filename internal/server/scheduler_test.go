package server

import (
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestSchedulerRetriesWhenQueueFull(t *testing.T) {
	a := newTestApp(t)
	for i := range MaxQueued {
		if _, err := a.Enqueue(Job{Kind: JobPoll, Key: "fill:" + string(rune('a'+i))}); err != nil {
			t.Fatal(err)
		}
	}
	tg := ScanTarget{ID: "t1", Name: "x", CIDRs: []string{"10.0.0.0/30"}, Every: Duration(24 * time.Hour), Enabled: true, NextDueAt: time.Now().Add(-time.Second)}
	_ = a.st.Update(func(tx *bolt.Tx) error { return putJSON(tx, bTargets, tg.ID, tg) })
	a.schedulerTick()
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bTargets, tg.ID, &tg) })
	if d := time.Until(tg.NextDueAt); d > 2*queueFullRetry || d <= 0 {
		t.Fatalf("队列满时应稍后重试，而不是跳过整个周期：还有 %v", d)
	}
}
