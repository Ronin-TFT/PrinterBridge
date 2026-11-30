package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

func TestParseQueueURI(t *testing.T) {
	ok := map[string]string{
		"ipp://CUPS.example.lan/printers/Office":      "ipp://cups.example.lan:631/printers/Office",
		"ipps://10.0.0.8:8631/printers/a%20b":         "ipps://10.0.0.8:8631/printers/a%20b",
		"http://10.0.0.8:631/printers/x":              "ipp://10.0.0.8:631/printers/x",
		"https://[fd12::5]/ipp/print":                 "ipps://[fd12::5]:443/ipp/print",
		"ipp://10.0.0.8/printers/../admin":            "ipp://10.0.0.8:631/printers/../admin", // 路径原样保留，不改写
		"  ipp://10.0.0.8:631/printers/Trailing  ":    "ipp://10.0.0.8:631/printers/Trailing",
		"IPP://10.0.0.8/Printers/CaseKept":            "ipp://10.0.0.8:631/Printers/CaseKept",
		"ipp://[::ffff:10.0.0.8]/printers/x":          "ipp://10.0.0.8:631/printers/x",
		"ipps://printer-1.corp.example.com/ipp/print": "ipps://printer-1.corp.example.com:631/ipp/print",
		"http://printer.local:80/printers/x":          "ipp://printer.local:80/printers/x",
		"https://printer.local/printers/x":            "ipps://printer.local:443/printers/x",
		"ipp://10.0.0.8:65535/p":                      "ipp://10.0.0.8:65535/p",
		"ipp://10.0.0.8/%E5%8A%9E%E5%85%AC%E5%AE%A4":  "ipp://10.0.0.8:631/%E5%8A%9E%E5%85%AC%E5%AE%A4",
		"ipp://10.0.0.8/printers/Office#":             "",
		"ipp://user:pw@10.0.0.8/printers/x":           "",
		"ipp://10.0.0.8/printers/x?waitjob=false":     "",
		"ipp://10.0.0.8/printers/x?":                  "",
		"ftp://10.0.0.8/x":                            "",
		"ipp://10.0.0.8":                              "",
		"ipp://10.0.0.8/":                             "",
		"ipp://10.0.0.8:0/x":                          "",
		"ipp://10.0.0.8:99999/x":                      "",
		"ipp://bad_host/x":                            "",
		"ipp://[fe80::1%25eth0]/x":                    "",
		"ipp://10.0.0.8/a b":                          "",
		"ipp:/x":                                      "",
		"":                                            "",
	}
	for in, want := range ok {
		e, err := ParseQueueURI(in)
		if want == "" {
			if err == nil {
				t.Errorf("%q 应报错，得到 %+v", in, e)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q：%v", in, err)
			continue
		}
		if got := e.Key(); got != want {
			t.Errorf("%q → %q，期望 %q", in, got, want)
		}
	}
}

func TestAddQueuePrinter(t *testing.T) {
	a := newTestApp(t)
	do := adminHandler(t, a)
	code, body := do("POST", "/printers", `{"kind":"ipp_queue","uri":"ipp://CUPS.lan/printers/Office"}`)
	if code != 201 {
		t.Fatalf("添加共享队列失败：%d %s", code, body)
	}
	var resp struct {
		Data struct{ Printer printerView }
	}
	_ = json.Unmarshal(body, &resp)
	if resp.Data.Printer.EndpointKind != EndpointIPPQueue || resp.Data.Printer.Address != "ipp://cups.lan:631/printers/Office" {
		t.Fatalf("%+v", resp.Data.Printer)
	}
	if code, _ := do("POST", "/printers", `{"kind":"ipp_queue","uri":"http://cups.lan:631/printers/Office"}`); code != 409 {
		t.Fatalf("同一队列（不同写法）应 409：%d", code)
	}
	if code, _ := do("POST", "/printers", `{"kind":"ipp_queue","uri":"ipp://u:p@cups.lan/printers/x"}`); code != 400 {
		t.Fatalf("带密码的地址应 400：%d", code)
	}
	if code, _ := do("POST", "/printers", `{"kind":"agent_queue"}`); code != 400 {
		t.Fatalf("不能手动添加客户端队列：%d", code)
	}
	// 轮询共享队列走 CollectQueue（假设备把来源标为 IPP）
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go a.runJobs(ctx)
	id := resp.Data.Printer.ID
	waitFor(t, "队列采集", func() bool {
		p, err := a.getPrinter(id)
		return err == nil && p.Latest != nil && p.Latest.HasSource(model.SourceIPP) && !p.Latest.HasSource(model.SourceSNMP)
	})
	ps, _ := a.listPrinters()
	if ps[0].DeviceLink != "unknown" {
		t.Fatalf("队列后面的打印机连接状态应为未知：%+v", ps[0])
	}
}
