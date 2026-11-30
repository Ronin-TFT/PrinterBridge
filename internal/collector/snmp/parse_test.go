package snmp

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

func load(t *testing.T, name string) Vars {
	t.Helper()
	f, err := os.Open(filepath.Join("..", "..", "..", "testdata", "snmprec", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	v, err := ReadSnmprec(f)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestParseColorLaser(t *testing.T) {
	v := load(t, "hp-color-laser.snmprec")
	if !IsPrinter(v) {
		t.Fatal("应识别为打印机")
	}
	p := Parse(v)
	if p.SysObjectID != "1.3.6.1.4.1.11.2.3.9.1" || p.Model != "HP Color LaserJet Pro M454dw" {
		t.Errorf("sysObjectID/型号 = %q / %q", p.SysObjectID, p.Model)
	}
	if p.Serial != "CNBRP12345" || p.PageCount != 18342 || p.Status != model.StatusIdle {
		t.Errorf("序列号/页数/状态 = %q / %d / %s", p.Serial, p.PageCount, p.Status)
	}
	type row struct {
		color string
		pct   int
		note  string
	}
	var got []row
	for _, s := range p.Supplies {
		got = append(got, row{s.Color, s.Percent, s.Note})
	}
	want := []row{{"black", 62, ""}, {"cyan", 8, ""}, {"magenta", 45, ""}, {"yellow", -1, "有余量"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("耗材 = %+v，期望 %+v", got, want)
	}
	if strings.Join(p.Alerts, ",") != "墨粉/墨水不足,Cyan cartridge low" {
		t.Errorf("告警 = %v", p.Alerts)
	}
}

func TestParseGBKAndSpecialValues(t *testing.T) {
	p := Parse(load(t, "pantum-mono.snmprec"))
	if p.Status != model.StatusPrinting {
		t.Errorf("状态 = %s", p.Status)
	}
	if len(p.Supplies) != 2 {
		t.Fatalf("耗材数量 = %d", len(p.Supplies))
	}
	toner, drum := p.Supplies[0], p.Supplies[1]
	if toner.Name != "黑色粉盒" || toner.Color != "black" || toner.Percent != -1 || toner.Note != "有余量" {
		t.Errorf("粉盒 = %+v", toner)
	}
	if drum.Name != "硒鼓" || drum.Type != "opc" || drum.Percent != 80 {
		t.Errorf("硒鼓 = %+v", drum)
	}
	if len(p.Alerts) != 0 {
		t.Errorf("不应有告警：%v", p.Alerts)
	}
}

func TestDecodeErrorState(t *testing.T) {
	got := DecodeErrorState([]byte{0x05, 0x80}) // 卡纸(bit5)、需要维修(bit7)、进纸盒缺失(bit8)
	want := []string{"卡纸", "需要维修", "进纸盒缺失"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
	if DecodeErrorState(nil) != nil {
		t.Error("空输入应返回 nil")
	}
}

func TestSnmprecRoundTrip(t *testing.T) {
	v := load(t, "pantum-mono.snmprec")
	var buf bytes.Buffer
	if err := WriteSnmprec(&buf, v, Types{OIDPrtMarkerLifeCount: "65"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), OIDPrtMarkerLifeCount+"|65|5021") {
		t.Error("应保留 Counter32 类型")
	}
	v2, err := ReadSnmprec(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(v, v2) {
		t.Error("写入再读出后数据不一致")
	}
}

func TestRedact(t *testing.T) {
	v := load(t, "hp-color-laser.snmprec")
	v[OIDHrDeviceDescr] = []byte("HP M454 at 192.168.3.20 mac 3c:52:82:aa:bb:cc SN CNBRP12345")
	// 序列号不在第 1 行；sysDescr 里带主机名、IPv6 和网址
	v[OIDPrtGeneralSerialCol+".7"] = []byte("XYZSERIAL77")
	v[OIDSysDescr] = []byte("NPI3A2B1C fw 2.1 fe80::1c2a:3bff:fe4d:5e6f http://npi3a2b1c.local:8080/ipp xyzserial77")
	v["1.3.6.1.2.1.4.20.1.1.192.168.3.20"] = "192.168.3.20"
	types := Types{"1.3.6.1.2.1.4.20.1.1.192.168.3.20": "64"}
	Redact(v, types)
	for _, oid := range []string{OIDSysName, OIDSysLocation, OIDPrtGeneralSerialNumber, OIDPrtGeneralSerialCol + ".7"} {
		if v.Str(oid) != "REDACTED" {
			t.Errorf("%s 未脱敏：%q", oid, v.Str(oid))
		}
	}
	for _, oid := range []string{OIDHrDeviceDescr, OIDSysDescr} {
		got := v.Str(oid)
		for _, leak := range []string{"192.168", "aa:bb", "CNBRP", "NPI3A2B1C", "npi3a2b1c", "fe80", "XYZSERIAL", "xyzserial"} {
			if strings.Contains(got, leak) {
				t.Errorf("%s 未脱敏（含 %q）：%q", oid, leak, got)
			}
		}
	}
	if v.Str("1.3.6.1.2.1.4.20.1.1.192.168.3.20") != "0.0.0.0" {
		t.Error("IpAddress 类型的值未脱敏")
	}
	// OID 类型的值不能被当成 IP 误改
	if v.Str(OIDSysObjectID) != "1.3.6.1.4.1.11.2.3.9.1" {
		t.Errorf("sysObjectID 被误改：%q", v.Str(OIDSysObjectID))
	}
}

// 多功能一体机的打印机不在 hrDeviceTable 第 1 行时，也要读到状态、告警、序列号和页数。
func TestPrinterAtNonDefaultIndex(t *testing.T) {
	v := Vars{
		"1.3.6.1.2.1.25.3.2.1.3.1":    []byte("Network Interface"),
		"1.3.6.1.2.1.25.3.2.1.3.7":    []byte("Brother MFC-L8900CDW"),
		"1.3.6.1.2.1.25.3.2.1.5.7":    int64(3),
		"1.3.6.1.2.1.25.3.5.1.1.7":    int64(4),
		"1.3.6.1.2.1.25.3.5.1.2.7":    []byte{0x04}, // 卡纸
		"1.3.6.1.2.1.43.5.1.1.17.7":   []byte("E78123"),
		"1.3.6.1.2.1.43.10.2.1.4.7.1": int64(4321),
		"1.3.6.1.2.1.43.11.1.1.6.7.1": []byte("Black Toner"),
		"1.3.6.1.2.1.43.11.1.1.8.7.1": int64(100),
		"1.3.6.1.2.1.43.11.1.1.9.7.1": int64(30),
	}
	p := Parse(v)
	if p.Model != "Brother MFC-L8900CDW" || p.Status != model.StatusPrinting || p.Serial != "E78123" || p.PageCount != 4321 {
		t.Errorf("型号/状态/序列号/页数 = %q %s %q %d", p.Model, p.Status, p.Serial, p.PageCount)
	}
	if len(p.Alerts) != 1 || p.Alerts[0] != "卡纸" {
		t.Errorf("告警 = %v", p.Alerts)
	}
}

// 容量未知时，只有单位明确是百分比才把余量当百分比。
func TestSupplyUnit(t *testing.T) {
	v := Vars{
		"1.3.6.1.2.1.43.11.1.1.6.1.1": []byte("Staples"),
		"1.3.6.1.2.1.43.11.1.1.7.1.1": int64(18), // items
		"1.3.6.1.2.1.43.11.1.1.8.1.1": int64(-2),
		"1.3.6.1.2.1.43.11.1.1.9.1.1": int64(40),
		"1.3.6.1.2.1.43.11.1.1.6.1.2": []byte("Black Toner"),
		"1.3.6.1.2.1.43.11.1.1.7.1.2": int64(19), // percent
		"1.3.6.1.2.1.43.11.1.1.8.1.2": int64(-2),
		"1.3.6.1.2.1.43.11.1.1.9.1.2": int64(40),
	}
	ss := Parse(v).Supplies
	if ss[0].Percent != -1 || ss[0].Unit != "items" {
		t.Errorf("订书钉 = %+v", ss[0])
	}
	if ss[1].Percent != 40 {
		t.Errorf("墨粉 = %+v", ss[1])
	}
}

func TestCompareOID(t *testing.T) {
	if CompareOID("1.2", "1.10") >= 0 || CompareOID("1.10.1", "1.10") <= 0 || CompareOID("1.3", "1.3") != 0 {
		t.Error("OID 排序错误")
	}
}

// 打印机在第 7 行但该行没有序列号和页数时，不能借用第 1 行（其他设备）的数据。
func TestNoCrossDeviceFallback(t *testing.T) {
	v := Vars{
		"1.3.6.1.2.1.25.3.5.1.1.7":    int64(3),
		"1.3.6.1.2.1.43.5.1.1.17.1":   []byte("OTHERDEV1"),
		"1.3.6.1.2.1.43.10.2.1.4.1.1": int64(999),
	}
	p := Parse(v)
	if p.Serial != "" || p.PageCount != 0 {
		t.Errorf("借用了其他设备的数据：序列号 %q 页数 %d", p.Serial, p.PageCount)
	}
	// 没有 hrPrinterTable、且列中只有一行时，可以兜底使用
	delete(v, "1.3.6.1.2.1.25.3.5.1.1.7")
	if p := Parse(v); p.Serial != "OTHERDEV1" || p.PageCount != 999 {
		t.Errorf("兜底失败：%q %d", p.Serial, p.PageCount)
	}
}

// colorant 的颜色名统一为小写、去空白，与 IPP 一致。
func TestColorantNormalized(t *testing.T) {
	v := Vars{
		"1.3.6.1.2.1.43.11.1.1.6.1.1": []byte("Toner Cartridge"),
		"1.3.6.1.2.1.43.11.1.1.3.1.1": int64(1),
		"1.3.6.1.2.1.43.11.1.1.8.1.1": int64(100),
		"1.3.6.1.2.1.43.11.1.1.9.1.1": int64(30),
		"1.3.6.1.2.1.43.12.1.1.4.1.1": []byte(" Black "),
	}
	if c := Parse(v).Supplies[0].Color; c != "black" {
		t.Errorf("颜色 = %q", c)
	}
}
