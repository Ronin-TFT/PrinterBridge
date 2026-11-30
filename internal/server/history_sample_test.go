package server

import (
	"testing"
	"time"
)

func TestHistorySampler(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	pt := func(min, pct, gen int) HistoryPoint {
		return HistoryPoint{T: t0.Add(time.Duration(min) * time.Minute), Percent: pct, Generation: gen}
	}
	// 不超过 max：原样返回
	s := newHistorySampler(t0, t0.Add(100*time.Minute), 10)
	for i := range 10 {
		s.add(pt(i*10, 50, 1))
	}
	if got := s.result(); len(got) != 10 {
		t.Fatalf("不超过 max 应原样返回：%d", len(got))
	}

	// 1000 个读数分成 10 段：每段保留最低点，短暂的低值不丢；最后一个读数保留
	s = newHistorySampler(t0, t0.Add(1000*time.Minute), 10)
	for i := range 1000 {
		pct := 80 - i/20
		if i == 555 {
			pct = 3 // 短暂的低值
		}
		s.add(pt(i, pct, 1))
	}
	got := s.result()
	if len(got) > 11 {
		t.Fatalf("点数应不超过 max+1：%d", len(got))
	}
	found := false
	for _, p := range got {
		if p.Percent == 3 {
			found = true
		}
	}
	if !found {
		t.Fatalf("应保留短暂的低值：%v", got)
	}
	if last := got[len(got)-1]; !last.T.Equal(t0.Add(999 * time.Minute)) {
		t.Fatalf("应保留最后一个读数：%v", last)
	}
	for i := 1; i < len(got); i++ {
		if !got[i].T.After(got[i-1].T) {
			t.Fatalf("结果应按时间递增：%v", got)
		}
	}

	// 一段内更换耗材：旧一代的最低点（5%）和新一代的点都保留
	s = newHistorySampler(t0, t0.Add(1000*time.Minute), 5)
	for i := range 1000 {
		gen, pct := 1, 50-i/20
		if i >= 300 {
			gen, pct = 2, 100
		}
		if i == 299 {
			pct = 5
		}
		s.add(pt(i, pct, gen))
	}
	got = s.result()
	var low, fresh bool
	for _, p := range got {
		if p.Generation == 1 && p.Percent == 5 {
			low = true
		}
		if p.Generation == 2 && p.T.Before(t0.Add(400*time.Minute)) {
			fresh = true
		}
	}
	if !low || !fresh || len(got) > 5+1+1 {
		t.Fatalf("更换耗材的段应同时保留新旧两代：%v", got)
	}

	// 余量未知的点：整段未知时才保留
	s = newHistorySampler(t0, t0.Add(100*time.Minute), 2)
	for i := range 100 {
		pct := -1
		if i == 10 {
			pct = 40
		}
		s.add(pt(i, pct, 1))
	}
	got = s.result()
	if got[0].Percent != 40 || got[1].Percent != -1 {
		t.Fatalf("已知余量应优先：%v", got)
	}
}
