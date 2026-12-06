package redact

import (
	"strings"
	"testing"
)

func TestText(t *testing.T) {
	var sc Scrubber
	sc.AddIdentifier("NPI3A2B1C")
	sc.AddIdentifier("abc") // 太短，忽略
	cases := map[string]string{
		"host NPI3A2B1C up":                        "host REDACTED up",
		"npi3a2b1c":                                "REDACTED",
		"2001:db8:1234::5678":                      "::",
		"2001:db8::1.":                             "::.",
		"fe80::1c2a:3bff:fe4d:5e6f%en0 link":       ":: link",
		"::ffff:192.168.1.20":                      "::",
		"2001:0db8:0000:0000:0000:ff00:0042:8329":  "::",
		"10.0.0.5":                                 "0.0.0.0",
		"mac 3c:52:82:aa:bb:cc":                    "mac 00:00:00:00:00:00",
		"ipp://printer-3f.example.com:631/ipp":     "ipp://REDACTED",
		"office-hp.local.":                         "REDACTED.local",
		"address:2001:db8:1234::5678":              "address:::",
		"2001:db8:1234::5678: status":              "::: status", // 地址后的冒号是原文标点，保留
		"a=2001:db8::1,b=fe80::2":                  "a=::,b=::",
		"time 12:30:45 abc":                        "time 12:30:45 abc", // 时间不是地址
		"fw 2.1.0 build":                           "fw 2.1.0 build",
		"hook https://example.com/h?key=secret1 x": "hook https://REDACTED x",
		"mail it.admin@corp.example.cn now":        "mail REDACTED now",
		"https://example.com/O'Brien?key=secret":   "https://REDACTED",
		"x \"ann smith\"@example.com y":            "x REDACTED y",
		"first!last@example.com":                   "REDACTED",
		`"ann\"smith"@example.com`:                 "REDACTED",
		"张三@例子.中国":                                 "REDACTED",
	}
	for in, want := range cases {
		if got := sc.Text(in); got != want {
			t.Errorf("Text(%q) = %q，期望 %q", in, got, want)
		}
	}
}

// 打印机返回的标识含有大小写转换后字节长度会变的字符时不能崩溃。
func TestUnicodeIdentifier(t *testing.T) {
	var sc Scrubber
	sc.AddIdentifier("\u212a\u212aAB") // 两个开尔文符号 K
	for _, in := range []string{"kkab", "xx \u212a\u212aab yy", "KKAB-\u212akab"} {
		got := sc.Text(in)
		if got == in {
			t.Errorf("Text(%q) 未脱敏", in)
		}
	}
	var sc2 Scrubber
	sc2.AddIdentifier("\u212a\u212a\u212a\u212a")
	_ = sc2.Text("kk kkkk k") // 不能 panic
}

// 非法 UTF-8 的标识不能导致 panic，且原文中的同一字节序列仍要被替换。
func TestInvalidUTF8Identifier(t *testing.T) {
	var sc Scrubber
	sc.AddIdentifier("abcd\xff")
	got := sc.Text("name=abcd\xff end")
	if got != "name="+Placeholder+" end" {
		t.Errorf("got %q", got)
	}
	_ = sc.Text("\xfe\xff abcd \xff")
	// 连续多个非法字节
	var sc2 Scrubber
	sc2.AddIdentifier("Office\xff\xfe01")
	if got := sc2.Text("Acme Office\xff\xfe01 x"); got != "Acme "+Placeholder+" x" {
		t.Errorf("连续非法字节：got %q", got)
	}
}

// 联系人等严格标识即使很短也要从其他文字里去掉，但只按整词匹配。
func TestShortStrictIdentifier(t *testing.T) {
	var sc Scrubber
	sc.AddIDs(IDs{Strict: []string{"Ann", "x"}})
	cases := map[string]string{
		"Ann toner":     "REDACTED toner",
		"ann-office":    "REDACTED-office",
		"Annual report": "Annual report",
		"Joann":         "Joann",
		"x cyan toner":  "x cyan toner", // 单个字符不登记
	}
	for in, want := range cases {
		if got := sc.Text(in); got != want {
			t.Errorf("Text(%q) = %q，期望 %q", in, got, want)
		}
	}
	var plain Scrubber
	plain.AddIdentifier("Ann") // 非严格的短值仍忽略
	if got := plain.Text("Ann toner"); got != "Ann toner" {
		t.Errorf("non-strict short id scrubbed: %q", got)
	}
}

// 已知标识的替换不能破坏 URL、序列号等模式的匹配。
func TestIdentifierBeforePatterns(t *testing.T) {
	var sc Scrubber
	sc.AddIDs(IDs{Strict: []string{"SN", "https"}})
	for in, want := range map[string]string{
		"SN: ABC123456":                       "SN: REDACTED",
		"https://example.com/path?key=secret": "https://REDACTED",
	} {
		got := sc.Text(in)
		if strings.Contains(got, "ABC123456") || strings.Contains(got, "secret") || strings.Contains(got, "example.com") {
			t.Errorf("Text(%q) = %q, leaked (want like %q)", in, got, want)
		}
		if sc.Text(got) != got {
			t.Errorf("Text not idempotent on %q", got)
		}
	}
}

// 含 IP 等模式的标识整体去掉；标识不会匹配到占位符内部。
func TestIdentifierWithPatternAndPlaceholder(t *testing.T) {
	var sc Scrubber
	sc.AddIDs(IDs{Strict: []string{"Alice 10.0.0.5", "张三 10.0.0.6", "ACTED", "Bob bob@example.com", "Carol https://example.com/secret", "Dave printer.local"}})
	for in, want := range map[string]string{
		"Bob bob@example.com":              "REDACTED",
		"Carol https://example.com/secret": "REDACTED",
		"x Dave printer.local":             "x REDACTED",
		"Alice 10.0.0.5":                   "REDACTED",
		"by 张三 10.0.0.6":                   "by REDACTED",
		"ACTED":                            "REDACTED",
		"0.0.0.0":                          "0.0.0.0",
	} {
		got := sc.Text(in)
		if got != want {
			t.Errorf("Text(%q) = %q, want %q", in, got, want)
		}
		if again := sc.Text(got); again != got {
			t.Errorf("Text not idempotent: %q -> %q", got, again)
		}
	}
}

// 型号里含 IP 等模式时，型号字段仍保留名称（只去掉模式部分）。
func TestModelTextWithPattern(t *testing.T) {
	var sc Scrubber
	m := "HP LaserJet 1.2.3.4"
	sc.AddIDs(IDs{Names: []string{m}}, m)
	if got := sc.ModelText(m); got != "HP LaserJet 0.0.0.0" {
		t.Errorf("ModelText = %q", got)
	}
	if got := sc.Text("name " + m); strings.Contains(got, "LaserJet") {
		t.Errorf("Text kept name: %q", got)
	}
	if got := sc.ModelText(sc.ModelText(m)); got != "HP LaserJet 0.0.0.0" {
		t.Errorf("ModelText twice = %q", got)
	}
	if k := sc.Kept(); len(k) != 1 || k[0] != m {
		t.Errorf("Kept = %q", k)
	}
}

// 严格标识与保留型号脱敏后的样子相同时，仍要去掉。
func TestModelTextStrictCollision(t *testing.T) {
	var sc Scrubber
	m := "HP LaserJet 1.2.3.4"
	sc.AddIDs(IDs{Names: []string{m}, Strict: []string{"HP LaserJet 0.0.0.0"}}, m)
	if got := sc.ModelText(m); strings.Contains(got, "LaserJet") {
		t.Errorf("ModelText kept strict collision: %q", got)
	}
}

// 严格标识带 NUL 时也要和名称对上，不能被当作型号保留。
func TestStrictWithNUL(t *testing.T) {
	var sc Scrubber
	m := "HP Payroll Office 3"
	sc.AddIDs(IDs{Strict: []string{" \x00" + m + "\x00 \x00"}, Names: []string{m}}, m)
	if got := sc.ModelText(m); got != Placeholder {
		t.Errorf("ModelText = %q", got)
	}
	var sc2 Scrubber
	sc2.AddIDs(IDs{Names: []string{m + "\x00"}}, m)
	if got := sc2.ModelText(m + "\x00"); !strings.Contains(got, "Payroll") {
		t.Errorf("kept model lost: %q", got)
	}
}

// 大小写折叠与 EqualFold 一致；控制字符换成空格后仍能匹配严格标识。
func TestFoldAndControlVariants(t *testing.T) {
	var sc Scrubber
	sc.AddIDs(IDs{Names: []string{"HP Σ1"}}, "HP ς1")
	if got := sc.ModelText("HP ς1"); got != "HP ς1" {
		t.Errorf("ModelText fold = %q", got)
	}
	var sc3 Scrubber
	sc3.AddIDs(IDs{Names: []string{"HP 123\x01"}}, "HP 123\x01")
	if got := sc3.ModelText(ControlToSpace("HP 123\x01")); !strings.Contains(got, "HP 123") {
		t.Errorf("trailing control model = %q", got)
	}
	var sc2 Scrubber
	sc2.AddIDs(IDs{Strict: []string{"HP Payroll\x013"}})
	if got := sc2.Text(ControlToSpace("HP Payroll\x013")); got != Placeholder {
		t.Errorf("control variant = %q", got)
	}
}
