package server

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // Windows 和精简系统上也能识别 Asia/Shanghai 等时区

	bolt "go.etcd.io/bbolt"
)

// 维护时段（如教室晚上、周末断电）：时段内打印机连不上不算离线，不发离线通知。
// 只影响“打印机离线”类规则；耗材余量告警照常。
//
// 规则：
//   - 时段是左闭右开区间 [开始, 结束)。
//   - 每周时段：结束时间早于开始时间表示跨过午夜，归属开始那一天（如 周五 22:00-07:00 到周六早上结束）。
//     开始和结束相同不允许。时间按时段自己的时区计算（默认 Asia/Shanghai），与服务器系统时区无关。
//   - 一次性时段：From < To（带时区的绝对时间）。
//   - 多个时段重叠时取并集。服务停机期间错过的时段不补算。
//   - 时段内：连接失败不计入连续失败次数（不会新产生离线告警），连接成功照常计入（已有的告警可以恢复）；
//     已在告警的离线告警不提醒，尚未发出的离线告警和提醒不再发送（不在时段结束后补发）。
//   - 打印机本身的连通状态（在线/无法连接、失败次数）照常记录和显示。

const (
	MaintWeekly = "weekly"
	MaintOnce   = "once"
	// DefaultTimeZone 是新建维护时段的默认时区。
	DefaultTimeZone = "Asia/Shanghai"
	maxMaintWindows = 100
)

var bMaint = []byte("maintenance_windows") // ID → MaintWindow

// MaintWindow 是一个维护时段。
type MaintWindow struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Enabled  bool      `json:"enabled"`
	Kind     string    `json:"kind"`             // weekly / once
	TimeZone string    `json:"time_zone"`        // IANA 时区名，如 Asia/Shanghai
	Days     []int     `json:"days,omitempty"`   // weekly：0=周日 … 6=周六
	Start    string    `json:"start,omitempty"`  // weekly：HH:MM
	End      string    `json:"end,omitempty"`    // weekly：HH:MM；早于 Start 表示到第二天
	From     time.Time `json:"from,omitzero"`    // once
	To       time.Time `json:"to,omitzero"`      // once
	Groups   []string  `json:"groups,omitempty"` // 适用的打印机分组；为空表示所有打印机
	Revision uint64    `json:"revision"`
}

// parseHHMM 把 "HH:MM" 解析为一天中的分钟数。
func parseHHMM(s string) (int, error) {
	bad := fmt.Errorf("时间格式应为 HH:MM")
	if len(s) != 5 || s[2] != ':' {
		return 0, bad
	}
	for _, i := range []int{0, 1, 3, 4} {
		if s[i] < '0' || s[i] > '9' {
			return 0, bad
		}
	}
	h, m := int(s[0]-'0')*10+int(s[1]-'0'), int(s[3]-'0')*10+int(s[4]-'0')
	if h > 23 || m > 59 {
		return 0, bad
	}
	return h*60 + m, nil
}

// Validate 检查并规范化维护时段。
func (w *MaintWindow) Validate() error {
	w.Name = strings.TrimSpace(w.Name)
	if w.Name == "" {
		return badRequest("name", "请填写名称")
	}
	if err := checkText("name", w.Name, 64); err != nil {
		return err
	}
	if w.TimeZone == "" {
		w.TimeZone = DefaultTimeZone
	}
	if _, err := time.LoadLocation(w.TimeZone); err != nil || w.TimeZone == "Local" {
		return badRequest("time_zone", "无法识别的时区：%s", w.TimeZone)
	}
	groups, err := normGroups(w.Groups)
	if err != nil {
		return err
	}
	w.Groups = groups
	switch w.Kind {
	case MaintWeekly:
		if len(w.Days) == 0 {
			return badRequest("days", "请至少选择一天")
		}
		days := []int{}
		for _, d := range w.Days {
			if d < 0 || d > 6 {
				return badRequest("days", "星期应在 0-6 之间")
			}
			if !slices.Contains(days, d) {
				days = append(days, d)
			}
		}
		slices.Sort(days)
		w.Days = days
		s, err := parseHHMM(w.Start)
		if err != nil {
			return badRequest("start", "开始时间格式应为 HH:MM")
		}
		e, err := parseHHMM(w.End)
		if err != nil {
			return badRequest("end", "结束时间格式应为 HH:MM")
		}
		if s == e {
			return badRequest("end", "开始和结束时间不能相同（全天请用 00:00-23:59，或改为一次性时段）")
		}
		w.From, w.To = time.Time{}, time.Time{}
	case MaintOnce:
		if w.From.IsZero() || w.To.IsZero() || !w.From.Before(w.To) {
			return badRequest("to", "结束时间应晚于开始时间")
		}
		if w.To.Sub(w.From) > 366*24*time.Hour {
			return badRequest("to", "一次性时段最长一年")
		}
		w.Days, w.Start, w.End = nil, "", ""
	default:
		return badRequest("kind", "类型应为 weekly 或 once")
	}
	return nil
}

// ActiveAt 判断时段在 now 是否生效（不检查分组和启用状态）。
func (w *MaintWindow) ActiveAt(now time.Time) bool {
	switch w.Kind {
	case MaintOnce:
		return !now.Before(w.From) && now.Before(w.To)
	case MaintWeekly:
		loc, err := loadLocation(w.TimeZone)
		if err != nil {
			return false
		}
		s, err1 := parseHHMM(w.Start)
		e, err2 := parseHHMM(w.End)
		if err1 != nil || err2 != nil || s == e {
			return false
		}
		t := now.In(loc)
		// 今天开始的时段，以及昨天开始、跨午夜延续到今天的时段
		for _, off := range []int{0, -1} {
			// 日期和星期在 UTC 中推算：本地午夜恰好被夏令时跳过时（如圣地亚哥），用本地时区会算到前一天
			day := time.Date(t.Year(), t.Month(), t.Day()+off, 0, 0, 0, 0, time.UTC)
			if !slices.Contains(w.Days, int(day.Weekday())) {
				continue
			}
			start := wallClock(day.Year(), day.Month(), day.Day(), s/60, s%60, loc)
			endDay := day.Day()
			if e < s {
				endDay++
			}
			end := wallClock(day.Year(), day.Month(), endDay, e/60, e%60, loc)
			if !now.Before(start) && now.Before(end) {
				return true
			}
		}
	}
	return false
}

// wallClock 返回 loc 时区里某个钟面时间对应的时刻（d 可以超出当月天数，按日历顺延）。
// 夏令时向前跳过的钟面时间（如纽约 3 月的 02:30）不存在，按跳变前的时差换算，即顺延到跳变之后（03:30），
// 时段因此覆盖整个跳过的区间；秋季回拨时重复出现的钟面时间取较早的一次。
func wallClock(y int, mo time.Month, d, h, m int, loc *time.Location) time.Time {
	nominal := time.Date(y, mo, d, h, m, 0, 0, time.UTC)
	// 前后一天内可能出现的时差（时区规则一天内最多变化一次，足以覆盖跳变两侧）
	var offs []int
	for _, probe := range []time.Duration{-36 * time.Hour, -12 * time.Hour, 0, 12 * time.Hour, 36 * time.Hour} {
		_, o := nominal.Add(probe).In(loc).Zone()
		if !slices.Contains(offs, o) {
			offs = append(offs, o)
		}
	}
	var best time.Time
	for _, o := range offs {
		inst := nominal.Add(-time.Duration(o) * time.Second)
		if _, got := inst.In(loc).Zone(); got != o {
			continue
		}
		if best.IsZero() || inst.Before(best) {
			best = inst
		}
	}
	if !best.IsZero() {
		return best.In(loc)
	}
	// 不存在的钟面时间：用跳变前的时差换算，落在跳变之后
	_, before := nominal.Add(-36 * time.Hour).In(loc).Zone()
	return nominal.Add(-time.Duration(before) * time.Second).In(loc)
}

// appliesTo 判断时段是否覆盖这台打印机的分组。
func (w *MaintWindow) appliesTo(rec *PrinterRecord) bool {
	return len(w.Groups) == 0 || slices.Contains(w.Groups, rec.Group)
}

// maintSet 是一次事务中读取的全部启用的维护时段。
type maintSet []MaintWindow

func loadMaint(tx *bolt.Tx) (maintSet, error) {
	ws, err := listJSON[MaintWindow](tx, bMaint)
	if err != nil {
		return nil, err
	}
	out := ws[:0]
	for _, w := range ws {
		if w.Enabled {
			out = append(out, w)
		}
	}
	return out, nil
}

// covers 判断打印机此刻是否处于维护时段。
func (m maintSet) covers(rec *PrinterRecord, now time.Time) bool {
	for i := range m {
		if m[i].appliesTo(rec) && m[i].ActiveAt(now) {
			return true
		}
	}
	return false
}

// normGroups 去掉空白和重复的分组名，最多 20 个。
func normGroups(in []string) ([]string, error) {
	var out []string
	for _, g := range in {
		g = strings.TrimSpace(g)
		if g == "" {
			continue
		}
		if err := checkText("groups", g, 32); err != nil {
			return nil, err
		}
		if !slices.Contains(out, g) {
			out = append(out, g)
		}
	}
	if len(out) > 20 {
		return nil, badRequest("groups", "最多选择 20 个分组")
	}
	return out, nil
}

// locCache 缓存时区：维护时段在每次列出打印机、评估告警时都要检查，time.LoadLocation 每次都读时区文件。
var locCache sync.Map // string → *time.Location

func loadLocation(name string) (*time.Location, error) {
	if v, ok := locCache.Load(name); ok {
		return v.(*time.Location), nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, err
	}
	locCache.Store(name, loc)
	return loc, nil
}
