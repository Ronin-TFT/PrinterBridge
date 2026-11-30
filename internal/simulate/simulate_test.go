package simulate

import (
	"encoding/asn1"
	"strconv"
	"strings"
	"testing"

	"github.com/gosnmp/gosnmp"
)

const sample = `# 注释
1.3.6.1.2.1.1.1.0|4|Test Printer
1.3.6.1.2.1.1.2.0|6|1.3.6.1.4.1.11.2.3.9.1
1.3.6.1.2.1.1.3.0|67|12345
1.3.6.1.2.1.4.20.1.1.10.0.0.1|64x|0a000001
1.3.6.1.2.1.43.10.2.1.4.1.1|65|4294967295
1.3.6.1.2.1.43.11.1.1.6.1.1|4x|426c61636b00
1.3.6.1.2.1.43.11.1.1.9.1.1|2|-3
1.3.6.1.2.1.43.11.1.1.9.1.2|2|50
1.3.6.1.2.1.99.1.0|70|18446744073709551615
1.3.6.1.2.1.99.2.0|99|unsupported type is skipped
`

func dev(t *testing.T) *Device {
	t.Helper()
	d, err := Read(strings.NewReader(sample))
	if err != nil {
		t.Fatal(err)
	}
	d.Name = "dev"
	return d
}

func TestRead(t *testing.T) {
	d := dev(t)
	if d.Len() != 9 {
		t.Fatalf("变量个数 %d", d.Len())
	}
	checks := map[string]any{
		"1.3.6.1.2.1.1.3.0":             uint32(12345),
		"1.3.6.1.2.1.4.20.1.1.10.0.0.1": "10.0.0.1",
		"1.3.6.1.2.1.43.10.2.1.4.1.1":   uint(4294967295),
		"1.3.6.1.2.1.43.11.1.1.9.1.1":   -3,
		"1.3.6.1.2.1.99.1.0":            uint64(18446744073709551615),
		"1.3.6.1.2.1.1.2.0":             ".1.3.6.1.4.1.11.2.3.9.1",
	}
	for oid, want := range checks {
		if got := d.vals[oid].Value; got != want {
			t.Errorf("%s = %#v，应为 %#v", oid, got, want)
		}
	}
	if string(d.vals["1.3.6.1.2.1.43.11.1.1.6.1.1"].Value.([]byte)) != "Black\x00" {
		t.Error("十六进制字符串解码错误")
	}
	// 按数值顺序排列（.9.1.2 在 .10 之前，而不是按字符串）
	for i := 1; i < len(d.oids); i++ {
		if !(d.next(d.oids[i-1]) == i) {
			t.Fatalf("排序错误：%v", d.oids)
		}
	}
	for _, bad := range []string{"1.3.6|2|x\n", "1..3|4|x\n", "abc|4|x\n", "1.3|4x|zz\n", "1.3|2|99999999999\n", "1.3|6|not.an.oid\n"} {
		if _, err := Read(strings.NewReader(bad)); err == nil {
			t.Errorf("%q 应报错", bad)
		}
	}
}

func request(t *testing.T, a *Agent, ver gosnmp.SnmpVersion, community string, typ gosnmp.PDUType, oids []string, nonRep, maxRep int) *gosnmp.SnmpPacket {
	t.Helper()
	req := &gosnmp.SnmpPacket{Version: ver, Community: community, PDUType: typ, RequestID: 42, MsgID: 1}
	if typ == gosnmp.GetBulkRequest {
		req.NonRepeaters, req.MaxRepetitions = uint8(nonRep), uint32(maxRep)
	}
	for _, o := range oids {
		req.Variables = append(req.Variables, gosnmp.SnmpPDU{Name: o, Type: gosnmp.Null})
	}
	b, err := req.MarshalMsg()
	if err != nil {
		t.Fatal(err)
	}
	out := a.Handle(b)
	if out == nil {
		return nil
	}
	g := &gosnmp.GoSNMP{Version: ver, Logger: gosnmp.NewLogger(nil)}
	resp, err := g.SnmpDecodePacket(out)
	if err != nil {
		t.Fatal(err)
	}
	if resp.RequestID != 42 || resp.PDUType != gosnmp.GetResponse {
		t.Fatalf("响应头错误：%+v", resp)
	}
	return resp
}

func TestHandle(t *testing.T) {
	a, err := NewAgent([]*Device{dev(t)})
	if err != nil {
		t.Fatal(err)
	}

	// 只有一台设备时 public 也可用；community 错误时不回应
	if r := request(t, a, gosnmp.Version2c, "public", gosnmp.GetRequest, []string{".1.3.6.1.2.1.1.1.0"}, 0, 0); r == nil || string(r.Variables[0].Value.([]byte)) != "Test Printer" {
		t.Fatal("public 应指向唯一的设备")
	}
	if r := request(t, a, gosnmp.Version2c, "wrong", gosnmp.GetRequest, []string{".1.3.6.1.2.1.1.1.0"}, 0, 0); r != nil {
		t.Fatal("community 错误时不应回应")
	}

	// v2c Get 不存在的 OID：noSuchObject；v1：noSuchName
	r := request(t, a, gosnmp.Version2c, "dev", gosnmp.GetRequest, []string{".1.3.6.1.2.1.1.9.0"}, 0, 0)
	if r.Variables[0].Type != gosnmp.NoSuchObject {
		t.Fatalf("v2c：%v", r.Variables[0].Type)
	}
	r = request(t, a, gosnmp.Version1, "dev", gosnmp.GetRequest, []string{".1.3.6.1.2.1.1.1.0", ".1.3.6.1.2.1.1.9.0"}, 0, 0)
	if r.Error != gosnmp.NoSuchName || r.ErrorIndex != 2 {
		t.Fatalf("v1：error=%v index=%d", r.Error, r.ErrorIndex)
	}

	// GetNext 按数值顺序；末尾 v2c 返回 endOfMibView，v1 返回 noSuchName
	r = request(t, a, gosnmp.Version2c, "dev", gosnmp.GetNextRequest, []string{".1.3.6.1.2.1.43.11.1.1.9.1.1"}, 0, 0)
	if r.Variables[0].Name != ".1.3.6.1.2.1.43.11.1.1.9.1.2" {
		t.Fatalf("GetNext：%s", r.Variables[0].Name)
	}
	r = request(t, a, gosnmp.Version2c, "dev", gosnmp.GetNextRequest, []string{".1.3.6.1.2.1.99.1.0"}, 0, 0)
	if r.Variables[0].Type != gosnmp.EndOfMibView {
		t.Fatalf("末尾：%v", r.Variables[0].Type)
	}
	r = request(t, a, gosnmp.Version1, "dev", gosnmp.GetNextRequest, []string{".1.3.6.1.2.1.99.1.0"}, 0, 0)
	if r.Error != gosnmp.NoSuchName {
		t.Fatalf("v1 末尾：%v", r.Error)
	}

	// GetBulk：non-repeaters + 重复行，到末尾停止
	r = request(t, a, gosnmp.Version2c, "dev", gosnmp.GetBulkRequest, []string{".1.3.6.1.2.1.1.1.0", ".1.3.6.1.2.1.43"}, 1, 10)
	if r.Variables[0].Name != ".1.3.6.1.2.1.1.2.0" {
		t.Fatalf("non-repeater：%s", r.Variables[0].Name)
	}
	var names []string
	for _, v := range r.Variables[1:] {
		names = append(names, v.Name)
	}
	// 5 个值 + 1 个 endOfMibView（名称沿用请求的 OID）
	if len(names) != 6 || names[0] != ".1.3.6.1.2.1.43.10.2.1.4.1.1" || r.Variables[len(r.Variables)-1].Type != gosnmp.EndOfMibView {
		t.Fatalf("GetBulk：%v", names)
	}

	// 只读：Set 不回应；v1 不支持 GetBulk
	if request(t, a, gosnmp.Version2c, "dev", gosnmp.SetRequest, []string{".1.3.6.1.2.1.1.1.0"}, 0, 0) != nil {
		t.Fatal("Set 不应回应")
	}
	if request(t, a, gosnmp.Version1, "dev", gosnmp.GetBulkRequest, []string{".1.3"}, 0, 5) != nil {
		t.Fatal("v1 GetBulk 不应回应")
	}

	// 畸形包不回应、不 panic
	for _, junk := range [][]byte{nil, {0x30}, {0x30, 0x03, 0x02, 0x01, 0x01}, []byte("not snmp at all")} {
		if a.Handle(junk) != nil {
			t.Fatalf("畸形包 %x 不应回应", junk)
		}
	}
}

func TestBulkResponseCapped(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 500; i++ {
		sb.WriteString("1.3.6.1.2.1.43.11.1.1.6.1.")
		sb.WriteString(strconv.Itoa(i))
		sb.WriteString("|4|")
		sb.WriteString(strings.Repeat("x", 200))
		sb.WriteString("\n")
	}
	d, err := Read(strings.NewReader(sb.String()))
	if err != nil {
		t.Fatal(err)
	}
	d.Name = "big"
	a, _ := NewAgent([]*Device{d})
	req := &gosnmp.SnmpPacket{Version: gosnmp.Version2c, Community: "big", PDUType: gosnmp.GetBulkRequest, RequestID: 1, MaxRepetitions: 1000,
		Variables: []gosnmp.SnmpPDU{{Name: ".1.3", Type: gosnmp.Null}}}
	b, _ := req.MarshalMsg()
	out := a.Handle(b)
	if out == nil || len(out) > maxResponse {
		t.Fatalf("响应大小 %d", len(out))
	}
}

func TestDuplicateNames(t *testing.T) {
	if _, err := NewAgent([]*Device{dev(t), dev(t)}); err == nil {
		t.Fatal("重复设备名应报错")
	}
}

// rawBulk 直接用 BER 编码 GetBulk 请求，non-repeaters 等字段不受 gosnmp 的 uint8 限制。
func rawBulk(t *testing.T, community string, nonRep, maxRep int64, oids ...asn1.ObjectIdentifier) []byte {
	t.Helper()
	type varbind struct {
		Name  asn1.ObjectIdentifier
		Value asn1.RawValue
	}
	var body []byte
	for _, v := range []any{int64(7), nonRep, maxRep} {
		b, err := asn1.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		body = append(body, b...)
	}
	vbs := make([]varbind, 0, len(oids))
	for _, o := range oids {
		vbs = append(vbs, varbind{Name: o, Value: asn1.NullRawValue})
	}
	b, err := asn1.Marshal(vbs)
	if err != nil {
		t.Fatal(err)
	}
	body = append(body, b...)
	msg := struct {
		Version   int
		Community []byte
		PDU       asn1.RawValue
	}{1, []byte(community), asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 5, IsCompound: true, Bytes: body}}
	out, err := asn1.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func decode(t *testing.T, b []byte) *gosnmp.SnmpPacket {
	t.Helper()
	if b == nil {
		t.Fatal("没有响应")
	}
	g := &gosnmp.GoSNMP{Version: gosnmp.Version2c, Logger: gosnmp.NewLogger(nil)}
	r, err := g.SnmpDecodePacket(b)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestBulkNonRepeatersFullRange(t *testing.T) {
	a, _ := NewAgent([]*Device{dev(t)})
	o1 := asn1.ObjectIdentifier{1, 3, 6, 1, 2, 1, 1, 1, 0}
	o2 := asn1.ObjectIdentifier{1, 3, 6, 1, 2, 1, 43, 11, 1, 1, 9, 1, 1}
	// 255、256 和超过变量个数的 non-repeaters 都按“全部是 non-repeater”处理：每个变量只返回一个后继
	for _, nr := range []int64{2, 255, 256, 1 << 40} {
		r := decode(t, a.Handle(rawBulk(t, "dev", nr, 0, o1, o2)))
		if len(r.Variables) != 2 || r.Variables[0].Name != ".1.3.6.1.2.1.1.2.0" || r.Variables[1].Name != ".1.3.6.1.2.1.43.11.1.1.9.1.2" {
			t.Fatalf("non-repeaters=%d：%v", nr, r.Variables)
		}
	}
	// 负数按 0 处理（RFC 3416 §4.2.3）
	r := decode(t, a.Handle(rawBulk(t, "dev", -5, 2, o1)))
	if len(r.Variables) != 2 {
		t.Fatalf("负 non-repeaters：%v", r.Variables)
	}
	// 负的 max-repetitions：只返回 non-repeaters
	r = decode(t, a.Handle(rawBulk(t, "dev", 1, -1, o1, o2)))
	if len(r.Variables) != 1 {
		t.Fatalf("负 max-repetitions：%v", r.Variables)
	}
}

func TestOversizedResponses(t *testing.T) {
	big := strings.Repeat("x", maxResponse+100)
	d, err := Read(strings.NewReader("1.3.6.1.2.1.1.1.0|4|" + big + "\n1.3.6.1.2.1.1.2.0|6|1.3.6.1.4.1.1\n"))
	if err != nil {
		t.Fatal(err)
	}
	d.Name = "big"
	a, _ := NewAgent([]*Device{d})
	// Get / GetNext 放不下时返回 tooBig、不带变量
	for _, typ := range []gosnmp.PDUType{gosnmp.GetRequest, gosnmp.GetNextRequest} {
		oid := ".1.3.6.1.2.1.1.1.0"
		if typ == gosnmp.GetNextRequest {
			oid = ".1.3.6.1.2.1.1"
		}
		r := request(t, a, gosnmp.Version2c, "big", typ, []string{oid}, 0, 0)
		if r == nil || r.Error != gosnmp.TooBig || r.ErrorIndex != 0 || len(r.Variables) != 0 {
			t.Fatalf("%v：%+v", typ, r)
		}
	}
	// GetBulk 截断到放得下为止（可以为空）
	out := a.Handle(rawBulk(t, "big", 0, 10, asn1.ObjectIdentifier{1, 3}))
	if r := decode(t, out); len(out) > maxResponse || r.Error != gosnmp.NoError || len(r.Variables) != 0 {
		t.Fatalf("GetBulk：%d 字节 %+v", len(out), r)
	}
}

// 请求里有大量变量、且后继是大值时，在编码前就按预算停止，不会先构造巨大的响应。
func TestBudgetBeforeEncoding(t *testing.T) {
	val := strings.Repeat("y", 3000)
	d, err := Read(strings.NewReader("1.3.6.1.2.1.1.1.0|4|" + val + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	d.Name = "big"
	a, _ := NewAgent([]*Device{d})
	oids := make([]asn1.ObjectIdentifier, 2000)
	names := make([]string, 2000)
	for i := range oids {
		oids[i] = asn1.ObjectIdentifier{1, 3, 6, 1, 2, 1, 1}
		names[i] = ".1.3.6.1.2.1.1.1.0"
	}
	for _, nr := range []int64{0, 2000} { // 全部是重复变量 / 全部是 non-repeaters
		out := a.Handle(rawBulk(t, "big", nr, 10, oids...))
		r := decode(t, out)
		if len(out) > maxResponse || len(r.Variables) > 2 || r.Error != gosnmp.NoError {
			t.Fatalf("non-repeaters=%d：%d 字节，%d 个变量", nr, len(out), len(r.Variables))
		}
	}
	b, _ := budgetCheck(a, names)
	if b != gosnmp.TooBig {
		t.Fatalf("Get 大量大值应返回 tooBig：%v", b)
	}
}

func budgetCheck(a *Agent, names []string) (gosnmp.SNMPError, int) {
	req := &gosnmp.SnmpPacket{Version: gosnmp.Version2c, Community: "big", PDUType: gosnmp.GetRequest, RequestID: 3}
	for _, n := range names {
		req.Variables = append(req.Variables, gosnmp.SnmpPDU{Name: n, Type: gosnmp.Null})
	}
	b, _ := req.MarshalMsg()
	out := a.Handle(b)
	if out == nil {
		return gosnmp.NoError, -1
	}
	g := &gosnmp.GoSNMP{Version: gosnmp.Version2c, Logger: gosnmp.NewLogger(nil)}
	r, err := g.SnmpDecodePacket(out)
	if err != nil {
		return gosnmp.NoError, -1
	}
	return r.Error, len(r.Variables)
}
