package redact

import "testing"

func TestSerialAndBareMAC(t *testing.T) {
	var s Scrubber
	for in, want := range map[string]string{
		"Black Toner, PN 106R02722;SN3A4B5C6D": "Black Toner, PN 106R02722;SNREDACTED",
		"S/N: CNB1234567 ok":                   "S/N: REDACTED ok",
		"Serial Number=XY12345":                "Serial Number=REDACTED",
		"序列号：AB123456":                         "序列号：REDACTED",
		"SNMPv2c-enabled":                      "SNMPv2c-enabled",
		"HTTP;SNMPv2c-enabled":                 "HTTP;SNMPv2c-enabled",
		"Serial port 1284":                     "Serial port 1284",
		"Black Cartridge HP W2030A":            "Black Cartridge HP W2030A",
		"id 001122aabbcc":                      "id 000000000000",
		"MAC: 303132333435":                    "MAC: 000000000000",
		"date 202611300930":                    "date 202611300930",
	} {
		if got := s.Text(in); got != want {
			t.Errorf("%q → %q，应为 %q", in, got, want)
		}
	}
}

func TestAddIDsKeepsModel(t *testing.T) {
	var s Scrubber
	s.AddIDs(IDs{Names: []string{"EPSON L6270 Series"}}, "EPSON L6270 Series")
	if got := s.Text("EPSON L6270 Series"); got != Placeholder {
		t.Errorf("型号字段以外应去掉：%q", got)
	}
	if got := s.Kept(); len(got) != 1 {
		t.Errorf("应列出保留的型号：%v", got)
	}
	if got := s.ModelText("EPSON L6270 Series"); got != "EPSON L6270 Series" {
		t.Errorf("型号字段应保留：%q", got)
	}
	if got := s.ModelText("ready: EPSON L6270 Series"); got != "ready: REDACTED" {
		t.Errorf("其他文字里应去掉：%q", got)
	}
	// 不像型号的名称，即使与型号字段相同也去掉
	s = Scrubber{}
	s.AddIDs(IDs{Names: []string{"Acme Payroll Printer"}}, "Acme Payroll Printer")
	if got := s.ModelText("Acme Payroll Printer"); got != Placeholder {
		t.Errorf("应去掉：%q", got)
	}
	// 同一个值也是序列号时不保留；型号里含序列号时去掉序列号
	s = Scrubber{}
	s.AddIDs(IDs{Names: []string{"HP 12345"}, Strict: []string{"HP 12345"}}, "HP 12345")
	if got := s.ModelText("HP 12345"); got != Placeholder {
		t.Errorf("应去掉：%q", got)
	}
	s = Scrubber{}
	s.AddIDs(IDs{Names: []string{"EPSON X7ABC123"}, Strict: []string{"X7ABC123"}}, "EPSON X7ABC123")
	if got := s.ModelText("EPSON X7ABC123"); got != "EPSON REDACTED" {
		t.Errorf("型号里的序列号应去掉：%q", got)
	}
	// 严格标识登记在先，后来的名称也不能让它保留
	s = Scrubber{}
	s.AddIDs(IDs{Strict: []string{"HP Payroll Office 3"}}, "HP Payroll Office 3")
	s.AddIDs(IDs{Names: []string{"HP Payroll Office 3"}}, "HP Payroll Office 3")
	if got := s.ModelText("HP Payroll Office 3"); got != Placeholder {
		t.Errorf("应去掉：%q", got)
	}
}
