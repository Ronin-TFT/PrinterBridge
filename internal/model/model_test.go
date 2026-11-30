package model

import "testing"

func TestComputePercent(t *testing.T) {
	cases := []struct {
		level, capacity, pct int
		note                 string
		unit                 string
	}{
		{62, 100, 62, "", ""},
		{9600, 12000, 80, "", ""},
		{150, 100, 100, "", ""}, // 超过容量按 100 处理
		{LevelSomeRemaining, 100, -1, "有余量", ""},
		{LevelUnknown, 100, -1, "未知", ""},
		{40, LevelUnknown, 40, "", UnitPercent}, // 容量未知但单位是百分比
		{40, LevelUnknown, -1, "未知", "items"},   // 订书钉剩 40 个，不能当成 40%
		{40, LevelUnknown, -1, "未知", ""},        // 单位未知
		{4000, LevelUnknown, -1, "未知", UnitPercent},
	}
	for _, c := range cases {
		s := Supply{Level: c.level, Capacity: c.capacity, Unit: c.unit}
		s.ComputePercent()
		if s.Percent != c.pct || s.Note != c.note {
			t.Errorf("level=%d cap=%d → %d %q，期望 %d %q", c.level, c.capacity, s.Percent, s.Note, c.pct, c.note)
		}
	}
}
