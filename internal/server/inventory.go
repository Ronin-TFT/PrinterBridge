package server

import (
	"sort"
	"strings"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// ReplacementJump：余量一次上升至少这么多个百分点，视为更换了耗材，历史另起一段。
const ReplacementJump = 20

// SlotRetireAfter：耗材位置连续这么多次成功采集都没出现，视为已被替换（如换了命名不同的耗材），
// 它的告警随之关闭。偶尔一次没读到不算。
const SlotRetireAfter = 3

// DataQuality 返回一次成功采集的数据质量。
//
// 有阶段结果（Stages）时按阶段判断：
//   - SNMP 和 IPP 都没有可用数据：只识别到设备；
//   - 任一用到的阶段只读到部分数据：部分数据；
//   - SNMP 完整读到了耗材清单（且有耗材），或 IPP 完整读取成功：完整。
//     很多打印机没开 IPP，SNMP 已读到耗材时，IPP 失败不影响完整性；
//     品牌私有 OID 这类可选的补充读取失败也不影响。
//
// 旧版本数据没有阶段结果，沿用原来按错误文本判断的规则。
func DataQuality(p *model.Printer) string {
	if len(p.Stages) == 0 {
		return legacyDataQuality(p)
	}
	snmpSt, ippSt := p.Stage(model.SourceSNMP), p.Stage(model.SourceIPP)
	usable := func(s *model.StageOutcome) bool {
		return s != nil && (s.Outcome == model.OutcomeOK || s.Outcome == model.OutcomePartial)
	}
	if ag := p.Stage(model.SourceAgent); ag != nil {
		// 客户端上报的队列：完整读到了耗材清单（且有耗材）才算完整；很多 USB 队列只有状态
		switch {
		case !usable(ag):
			return QualityDetectedOnly
		case ag.InventoryComplete && len(p.Supplies) > 0:
			return QualityComplete
		}
		return QualityPartial
	}
	if !usable(snmpSt) && !usable(ippSt) {
		return QualityDetectedOnly
	}
	for _, s := range []*model.StageOutcome{snmpSt, ippSt} {
		if usable(s) && s.Outcome == model.OutcomePartial {
			return QualityPartial
		}
	}
	snmpSupplies := 0
	for _, s := range p.Supplies {
		if s.Scope == model.ScopeSNMP {
			snmpSupplies++
		}
	}
	switch {
	case usable(snmpSt) && snmpSt.InventoryComplete && snmpSupplies > 0:
		return QualityComplete
	case usable(ippSt) && ippSt.InventoryComplete:
		return QualityComplete
	}
	return QualityPartial
}

func legacyDataQuality(p *model.Printer) string {
	switch {
	case !p.HasSource(model.SourceSNMP) && !p.HasSource(model.SourceIPP):
		return QualityDetectedOnly
	case p.CollectError == "":
		return QualityComplete
	// 很多打印机没开 IPP：SNMP 已读到耗材时，单纯的 IPP 失败不算数据不完整
	case p.HasSource(model.SourceSNMP) && len(p.Supplies) > 0 && !strings.Contains(p.CollectError, "SNMP"):
		return QualityComplete
	default:
		return QualityPartial
	}
}

// inventoryComplete 判断这次采集是否完整读取了某份耗材清单。
// scope 为空（旧数据）时退回到整体数据质量。
func inventoryComplete(snap *model.Printer, scope string) bool {
	if scope == "" || len(snap.Stages) == 0 {
		return DataQuality(snap) == QualityComplete
	}
	for _, st := range snap.Stages {
		if st.InventoryScope == scope {
			return st.Outcome == model.OutcomeOK && st.InventoryComplete
		}
	}
	return false
}

// ValueExpiry 返回余量读数的有效期：轮询间隔的 3 倍，至少 1 小时。
// 超过有效期的读数显示为“过期”，不再参与“余量不足”的判断。
func ValueExpiry(pollEvery time.Duration) time.Duration {
	return max(3*pollEvery, time.Hour)
}

func norm(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func slotKey(rawName, typ, color, unit string) string {
	return norm(rawName) + "\x00" + norm(typ) + "\x00" + norm(color) + "\x00" + norm(unit)
}

func supplyRawName(s model.Supply) string {
	if s.RawName != "" {
		return s.RawName
	}
	return s.Name
}

// MatchSlots 为每个耗材找到对应的耗材位置下标；返回 -1 表示需要新建。
// 先按“原始名称+类型+颜色+单位”精确匹配；剩下的按“类型+颜色”唯一匹配（双向唯一）；
// 有歧义时宁可新建位置，也不把两个耗材的历史混在一起。绝不按列表顺序匹配。
func MatchSlots(slots []SupplySlot, supplies []model.Supply) []int {
	out := make([]int, len(supplies))
	used := make([]bool, len(slots))
	for i := range out {
		out[i] = -1
	}
	// 第一轮：精确匹配
	for i, s := range supplies {
		k := slotKey(supplyRawName(s), s.Type, s.Color, s.Unit)
		for j, sl := range slots {
			if !used[j] && slotKey(sl.RawName, sl.Type, sl.Color, sl.Unit) == k {
				out[i], used[j] = j, true
				break
			}
		}
	}
	// 第二轮：类型+颜色，双向唯一
	compat := func(s model.Supply, sl SupplySlot) bool {
		return norm(s.Type) == norm(sl.Type) && norm(s.Color) == norm(sl.Color) && norm(s.Color) != ""
	}
	for i, s := range supplies {
		if out[i] >= 0 {
			continue
		}
		cand := -1
		n := 0
		for j, sl := range slots {
			if !used[j] && compat(s, sl) {
				cand, n = j, n+1
			}
		}
		if n != 1 {
			continue
		}
		rev := 0
		for k, s2 := range supplies {
			if out[k] < 0 && compat(s2, slots[cand]) {
				rev++
			}
		}
		if rev == 1 {
			out[i], used[cand] = cand, true
		}
	}
	return out
}

// slotUpdate 是一次采集中某个耗材位置的读数。
type slotUpdate struct {
	SlotID string
	Name   string
	Point  HistoryPoint
	Supply model.Supply
}

// ApplySnapshot 把一次成功采集写入记录：更新耗材位置、检测更换，返回需要记入历史的读数。
// 调用方负责身份检查（见 IdentityConflict）。
func ApplySnapshot(rec *PrinterRecord, snap *model.Printer, now time.Time) []slotUpdate {
	// 正常打印机的耗材不会超过几十个；异常设备报告大量耗材时只保留前 MaxSlots 个，
	// 避免位置和历史无限增长、匹配耗时（平方级）拖住数据库写事务
	if len(snap.Supplies) > MaxSlots {
		snap.Supplies = snap.Supplies[:MaxSlots:MaxSlots]
	}
	idx := MatchSlots(rec.Slots, snap.Supplies)
	for i := range rec.Slots {
		rec.Slots[i].Present = false
	}
	var ups []slotUpdate
	for i, s := range snap.Supplies {
		j := idx[i]
		if j < 0 {
			rec.Slots = append(rec.Slots, SupplySlot{
				ID: newID("s"), RawName: supplyRawName(s), Type: s.Type, Color: s.Color, Unit: s.Unit,
				LastPercent: -1,
			})
			j = len(rec.Slots) - 1
		}
		sl := &rec.Slots[j]
		sl.Name, sl.Present = s.Name, true
		if s.Scope != "" {
			sl.Scope = s.Scope
		}
		// 只比较同一来源的读数：来源变化（如从 IPP 换成 SNMP）造成的跳变不是更换耗材
		sameSource := string(s.Source) == sl.ValueSource
		if s.Percent >= 0 && sl.LastPercent >= 0 && sameSource && s.Percent-sl.LastPercent >= ReplacementJump {
			sl.Generation++
		}
		if s.Percent >= 0 {
			sl.LastPercent = s.Percent
			sl.ValueSource, sl.ValueAt, sl.Expired = string(s.Source), now, false
		}
		ups = append(ups, slotUpdate{
			SlotID: sl.ID, Name: s.Name, Supply: s,
			Point: HistoryPoint{T: now, Percent: s.Percent, Level: s.Level, Capacity: s.Capacity, Generation: sl.Generation},
		})
	}
	// 只有耗材所属的清单被完整读取时，“没出现”才算数；读取不完整（如 SNMP 中途出错）、
	// 或这次根本没读那份清单（如 IPP 只在需要时才读）时不累计，避免把还在告警的耗材误判为已被替换
	for i := range rec.Slots {
		switch {
		case rec.Slots[i].Present:
			rec.Slots[i].Missing = 0
		case inventoryComplete(snap, rec.Slots[i].Scope):
			rec.Slots[i].Missing++
		}
	}
	if s := strings.TrimSpace(snap.Serial); s != "" {
		rec.Serial = s
	} else if rec.Serial == "" && rec.Latest != nil {
		rec.Serial = strings.TrimSpace(rec.Latest.Serial) // 旧版本数据：从上次快照继承
	}
	rec.Latest = snap
	rec.DataQuality = DataQuality(snap)
	return ups
}

// MaxSlots 是一台打印机最多保留的耗材位置数。打印机（或被入侵的客户端）每次报告不同的耗材名称时，
// 位置会不断增加；超过上限时删除最久没出现的位置。
const MaxSlots = 64

// PruneSlots 在位置数超过 MaxSlots 时删除这次没出现、缺席次数最多的位置，返回被删除的位置 ID，
// 调用方负责删除它们的历史。这次出现的位置永不删除。
func PruneSlots(rec *PrinterRecord) []string {
	if len(rec.Slots) <= MaxSlots {
		return nil
	}
	var absent []int
	for i, sl := range rec.Slots {
		if !sl.Present {
			absent = append(absent, i)
		}
	}
	// 缺席次数多的先删；相同时先删较早加入的
	sort.SliceStable(absent, func(a, b int) bool { return rec.Slots[absent[a]].Missing > rec.Slots[absent[b]].Missing })
	n := len(rec.Slots) - MaxSlots
	if n > len(absent) {
		n = len(absent)
	}
	drop := map[int]bool{}
	var ids []string
	for _, i := range absent[:n] {
		drop[i] = true
		ids = append(ids, rec.Slots[i].ID)
	}
	kept := rec.Slots[:0]
	for i, sl := range rec.Slots {
		if !drop[i] {
			kept = append(kept, sl)
		}
	}
	rec.Slots = kept
	return ids
}

// IdentityConflict 判断同一地址上是否换成了另一台设备（双方都有序列号且不同）。
func IdentityConflict(rec *PrinterRecord, snap *model.Printer) bool {
	a, b := norm(confirmedSerial(rec)), norm(snap.Serial)
	return a != "" && b != "" && a != b
}

func confirmedSerial(rec *PrinterRecord) string {
	if rec.Serial != "" {
		return rec.Serial
	}
	if rec.Latest != nil {
		return rec.Latest.Serial
	}
	return ""
}

// holdForIdentity 维护“需确认设备”状态，返回 true 表示本次数据暂不写入：
//   - 出现序列号不同的设备：进入待确认，生成新的确认编号；
//   - 待确认期间原设备回来：取消待确认，照常写入；
//   - 待确认期间又出现另一台设备：改为确认这台，并换新的确认编号（旧页面的确认随之失效）；
//   - 没读到序列号：无法判断，继续等待。
func holdForIdentity(rec *PrinterRecord, snap *model.Printer) bool {
	s := norm(snap.Serial)
	if !rec.IdentityReview {
		if IdentityConflict(rec, snap) {
			rec.IdentityReview, rec.PendingSerial, rec.ReviewID = true, strings.TrimSpace(snap.Serial), newID("rv")
			return true
		}
		return false
	}
	switch {
	case s == "":
		return true
	case s == norm(confirmedSerial(rec)):
		rec.IdentityReview, rec.PendingSerial, rec.ReviewID = false, "", ""
		return false
	case s == norm(rec.PendingSerial):
		return true
	default:
		rec.PendingSerial, rec.ReviewID = strings.TrimSpace(snap.Serial), newID("rv")
		return true
	}
}

// AlertEligible 判断耗材是否适用“余量不足”规则：只看墨粉/墨水类会被用完的耗材，
// 排除废粉盒等“越用越满”的耗材。
func AlertEligible(typ, color string) bool {
	t := norm(typ)
	if strings.Contains(t, "waste") {
		return false
	}
	switch t {
	case "toner", "tonercartridge", "ink", "inkcartridge", "inkribbon", "solidwax", "ribbonwax":
		return true
	case "", "other", "unknown":
		return color != "" // 类型不明但标了颜色，大概率是墨粉/墨水
	}
	return false
}
