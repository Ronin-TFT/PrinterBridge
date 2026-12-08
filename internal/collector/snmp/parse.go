package snmp

import (
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// IsPrinter 判断一组 SNMP 数据是否来自打印机（存在 Printer-MIB 数据）。
func IsPrinter(v Vars) bool {
	return v.HasPrefix(OIDPrinterMIB)
}

// Parse 把 SNMP 数据解析为打印机快照（不填写 IP 和采集时间，不识别品牌）。
func Parse(v Vars) *model.Printer {
	p := &model.Printer{Status: model.StatusUnknown}
	p.AddSource(model.SourceSNMP)

	dev, resolved := PrinterIndex(v)
	sysDescr := v.Str(OIDSysDescr)
	devDescr := v.Str(OIDHrDeviceDescrCol + "." + dev)
	p.Hostname = v.Str(OIDSysName)
	p.Location = v.Str(OIDSysLocation)
	p.Serial = scopedStr(v, OIDPrtGeneralSerialCol, dev, resolved)

	p.Model = devDescr
	if p.Model == "" {
		p.Model = firstLine(sysDescr)
	}
	// 厂商由品牌适配规则（internal/profile）根据 sysObjectID 和描述识别
	p.SysObjectID = v.Str(OIDSysObjectID)
	p.Description = sysDescr

	// prtMarkerLifeCount 的索引是 hrDeviceIndex.prtMarkerIndex，取该设备的第一个 marker
	if oid := firstRow(v, OIDPrtMarkerLifeCountCol+"."+dev); oid != "" {
		if n, ok := v.Int(oid); ok && n >= 0 {
			p.PageCount = n
		}
	} else if !resolved {
		if oid, ok := onlyRow(v, OIDPrtMarkerLifeCountCol); ok {
			if n, ok := v.Int(oid); ok && n >= 0 {
				p.PageCount = n
			}
		}
	}

	p.Status = parseStatus(v, dev)
	errState := v.Bytes(OIDHrPrinterErrorCol + "." + dev)
	p.Alerts = append(p.Alerts, DecodeErrorState(errState)...)
	if _, ok := v[OIDHrPrinterErrorCol+"."+dev]; ok {
		p.AddFaultReport(model.SourceSNMP, FaultsFromErrorState(errState))
	}
	p.Alerts = appendUnique(p.Alerts, alertDescriptions(v)...)
	p.Supplies = parseSupplies(v)
	return p
}

// PrinterIndex 返回打印机在 hrDeviceTable 中的索引：取 hrPrinterTable 的第一行，resolved 为 true；
// 没有 hrPrinterTable 时默认为 "1"，resolved 为 false。多功能一体机的打印机常常不在第 1 行。
func PrinterIndex(v Vars) (index string, resolved bool) {
	rows := sortedKeys(v.Column(OIDHrPrinterStatusCol))
	if len(rows) > 0 {
		return rows[0], true
	}
	return "1", false
}

// firstRow 返回某列（或某列下某个前缀）按 OID 顺序的第一行 OID 全名。
func firstRow(v Vars, col string) string {
	m := v.Column(col)
	keys := sortedKeys(m)
	if len(keys) == 0 {
		return ""
	}
	return m[keys[0]]
}

// onlyRow 当某列恰好只有一行时返回它（用于无法确定设备索引时的兜底，避免取到别的设备的数据）。
func onlyRow(v Vars, col string) (string, bool) {
	m := v.Column(col)
	if len(m) != 1 {
		return "", false
	}
	for _, oid := range m {
		return oid, true
	}
	return "", false
}

// scopedStr 读取 col.dev；只有在设备索引无法确定、且该列只有一行时才使用那一行。
func scopedStr(v Vars, col, dev string, resolved bool) string {
	if s := v.Str(col + "." + dev); s != "" || resolved {
		return s
	}
	if oid, ok := onlyRow(v, col); ok {
		return v.Str(oid)
	}
	return ""
}

func parseStatus(v Vars, dev string) model.Status {
	if ds, ok := v.Int(OIDHrDeviceStatusCol + "." + dev); ok && ds == 5 { // down
		return model.StatusStopped
	}
	ps, ok := v.Int(OIDHrPrinterStatusCol + "." + dev)
	if !ok {
		return model.StatusUnknown
	}
	switch ps {
	case 3:
		return model.StatusIdle
	case 4:
		return model.StatusPrinting
	case 5:
		return model.StatusWarmup
	}
	return model.StatusUnknown
}

// errorStateBits 对应 hrPrinterDetectedErrorState 的各个位（第 0 位是第一个字节的最高位）。
var errorStateBits = []string{
	"纸张不足", "缺纸", "墨粉/墨水不足", "墨粉/墨水用尽", "机盖打开", "卡纸", "脱机", "需要维修",
	"进纸盒缺失", "出纸盒缺失", "耗材缺失", "出纸盒将满", "出纸盒已满", "进纸盒为空", "需要定期保养",
}

// DecodeErrorState 把 hrPrinterDetectedErrorState 位图解码为中文告警列表。
func DecodeErrorState(b []byte) []string {
	var out []string
	for i, name := range errorStateBits {
		byteIdx, bit := i/8, 7-uint(i%8)
		if byteIdx < len(b) && b[byteIdx]&(1<<bit) != 0 {
			out = append(out, name)
		}
	}
	return out
}

// errorStateFaults 是 hrPrinterDetectedErrorState 各位对应的故障代码（与 errorStateBits 同序，空串表示不算故障）。
var errorStateFaults = []string{
	"", model.FaultPaperEmpty, "", "", model.FaultDoorOpen, model.FaultJam, "", model.FaultService,
	model.FaultTrayMissing, model.FaultTrayMissing, "", "", model.FaultOutputFull, model.FaultPaperEmpty, "",
}

// FaultsFromErrorState 从 hrPrinterDetectedErrorState 位图得出故障代码（去重，按位的顺序）。
func FaultsFromErrorState(b []byte) []string {
	var out []string
	for i, f := range errorStateFaults {
		byteIdx, bit := i/8, 7-uint(i%8)
		if f != "" && byteIdx < len(b) && b[byteIdx]&(1<<bit) != 0 && !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

func alertDescriptions(v Vars) []string {
	col := v.Column(OIDAlertDescription)
	keys := sortedKeys(col)
	var out []string
	for _, k := range keys {
		if s := strings.TrimSpace(v.Str(col[k])); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func parseSupplies(v Vars) []model.Supply {
	descCol := v.Column(OIDSuppliesDescription)
	levelCol := v.Column(OIDSuppliesLevel)
	// 以描述列或余量列中出现过的行为准
	rows := map[string]bool{}
	for k := range descCol {
		rows[k] = true
	}
	for k := range levelCol {
		rows[k] = true
	}
	idx := make([]string, 0, len(rows))
	for k := range rows {
		idx = append(idx, k)
	}
	sortOIDSuffixes(idx)

	var out []model.Supply
	for _, row := range idx {
		s := model.Supply{
			Name:     v.Str(OIDSuppliesDescription + "." + row),
			Level:    model.LevelUnknown,
			Capacity: model.LevelUnknown,
		}
		if n, ok := v.Int(OIDSuppliesLevel + "." + row); ok {
			s.Level = int(n)
		}
		if n, ok := v.Int(OIDSuppliesMaxCapacity + "." + row); ok {
			s.Capacity = int(n)
		}
		if t, ok := v.Int(OIDSuppliesType + "." + row); ok {
			s.Type = supplyTypes[int(t)]
		}
		if u, ok := v.Int(OIDSuppliesUnit + "." + row); ok {
			s.Unit = supplyUnits[int(u)]
		}
		// 颜色：通过 colorant 索引查 prtMarkerColorantTable，同一个 hrDeviceIndex
		if ci, ok := v.Int(OIDSuppliesColorantIdx + "." + row); ok && ci > 0 {
			dev := row
			if i := strings.IndexByte(row, '.'); i >= 0 {
				dev = row[:i]
			}
			// 统一为小写、去掉首尾空白，与 IPP 的颜色名一致，合并时才能对上
			s.Color = strings.ToLower(strings.TrimSpace(v.Str(OIDColorantValue + "." + dev + "." + strconv.FormatInt(ci, 10))))
		}
		if s.Color == "" {
			s.Color = guessColor(s.Name)
		}
		s.ComputePercent()
		out = append(out, s)
	}
	return out
}

// guessColor 当打印机没有提供 colorant 时，根据名称猜颜色。
func guessColor(name string) string {
	l := strings.ToLower(name)
	switch {
	case strings.Contains(l, "black") || strings.Contains(name, "黑"):
		return "black"
	case strings.Contains(l, "cyan") || strings.Contains(name, "青"):
		return "cyan"
	case strings.Contains(l, "magenta") || strings.Contains(name, "品红") || strings.Contains(name, "洋红"):
		return "magenta"
	case strings.Contains(l, "yellow") || strings.Contains(name, "黄"):
		return "yellow"
	}
	return ""
}

func firstLine(s string) string {
	if i := strings.IndexAny(s, "\r\n;"); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return strings.TrimSpace(s)
}

func appendUnique(dst []string, items ...string) []string {
	seen := map[string]bool{}
	for _, s := range dst {
		seen[s] = true
	}
	for _, s := range items {
		if !seen[s] {
			seen[s] = true
			dst = append(dst, s)
		}
	}
	return dst
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sortOIDSuffixes(keys)
	return keys
}

// sortOIDSuffixes 按数值顺序排序形如 "1.10" "1.2" 的 OID 后缀。
func sortOIDSuffixes(s []string) {
	sort.Slice(s, func(i, j int) bool { return CompareOID(s[i], s[j]) < 0 })
}

// CompareOID 按数值逐段比较两个 OID。
func CompareOID(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(pa) && i < len(pb); i++ {
		na, nb := atoi(pa[i]), atoi(pb[i])
		if na != nb {
			if na < nb {
				return -1
			}
			return 1
		}
	}
	return len(pa) - len(pb)
}

func atoi(s string) int64 {
	var n int64
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int64(c-'0')
	}
	return n
}
