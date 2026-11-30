package redact

import "testing"

func TestText(t *testing.T) {
	var sc Scrubber
	sc.AddIdentifier("NPI3A2B1C")
	sc.AddIdentifier("abc") // 太短，忽略
	cases := map[string]string{
		"host NPI3A2B1C up":                       "host REDACTED up",
		"npi3a2b1c":                               "REDACTED",
		"2001:db8:1234::5678":                     "::",
		"2001:db8::1.":                            "::.",
		"fe80::1c2a:3bff:fe4d:5e6f%en0 link":      ":: link",
		"::ffff:192.168.1.20":                     "::",
		"2001:0db8:0000:0000:0000:ff00:0042:8329": "::",
		"10.0.0.5":                                "0.0.0.0",
		"mac 3c:52:82:aa:bb:cc":                   "mac 00:00:00:00:00:00",
		"ipp://printer-3f.example.com:631/ipp":    "ipp://REDACTED/ipp",
		"office-hp.local.":                        "REDACTED.local",
		"address:2001:db8:1234::5678":             "address:::",
		"2001:db8:1234::5678: status":             "::: status", // 地址后的冒号是原文标点，保留
		"a=2001:db8::1,b=fe80::2":                 "a=::,b=::",
		"time 12:30:45 abc":                       "time 12:30:45 abc", // 时间不是地址
		"fw 2.1.0 build":                          "fw 2.1.0 build",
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
