package server

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

// EachHistory 分批读取，跨批次不丢不重，并且尊重时间范围。
func TestEachHistoryBatches(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := time.Unix(1_700_000_000, 0)
	if err := s.Update(func(tx *bolt.Tx) error {
		for i := 0; i < 25; i++ {
			if err := addHistory(tx, "p1", "s1", HistoryPoint{T: base.Add(time.Duration(i) * time.Minute), Percent: i}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var got []int
	calls := 0
	err = s.EachHistory(context.Background(), "p1", "s1", base.Add(2*time.Minute), base.Add(21*time.Minute), 7, func(pts []HistoryPoint) error {
		calls++
		if len(pts) > 7 {
			t.Fatalf("batch of %d", len(pts))
		}
		for _, p := range pts {
			got = append(got, p.Percent)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 20 || got[0] != 2 || got[19] != 21 || calls != 3 {
		t.Fatalf("got %v in %d calls", got, calls)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.EachHistory(ctx, "p1", "s1", base, base.Add(time.Hour), 7, func([]HistoryPoint) error { return nil }); err == nil {
		t.Fatal("cancelled context not honoured")
	}
}

// 补传时同一时间窗内的点数有上限。
func TestCrowdedWindow(t *testing.T) {
	s, err := OpenStore(filepath.Join(t.TempDir(), "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := time.Unix(1_700_000_000, 0)
	_ = s.Update(func(tx *bolt.Tx) error {
		for i := 0; i < 10; i++ {
			at := base.Add(time.Duration(i) * time.Second)
			if crowded(tx, "p", "s", at.Add(-30*time.Second), at.Add(30*time.Second)) {
				continue
			}
			if err := addHistory(tx, "p", "s", HistoryPoint{T: at}); err != nil {
				return err
			}
		}
		return nil
	})
	pts, _ := s.History("p", "s", base.Add(-time.Hour), base.Add(time.Hour), 0)
	if len(pts) != maxPointsPerWindow {
		t.Fatalf("points = %d", len(pts))
	}
}
