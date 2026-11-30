package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
)

func ippAnyPath(t *testing.T) int {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req bytes.Buffer
		_, _ = req.ReadFrom(r.Body)
		b := req.Bytes()
		if len(b) < 8 {
			http.Error(w, "bad", 400)
			return
		}
		reqID := uint32(b[4])<<24 | uint32(b[5])<<16 | uint32(b[6])<<8 | uint32(b[7])
		var e ipp.Encoder
		e.Header(ipp.StatusOK, reqID)
		e.Group(ipp.TagOperation)
		e.Str(ipp.TagCharset, "attributes-charset", "utf-8")
		e.Group(ipp.TagPrinter)
		e.Str(ipp.TagText, "printer-make-and-model", "HP OfficeJet Pro 9010")
		e.Int(ipp.TagEnum, "printer-state", 3)
		w.Header().Set("Content-Type", "application/ipp")
		_, _ = w.Write(e.Bytes())
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	p, _ := strconv.Atoi(u.Port())
	return p
}

// 一个没有程序监听的 UDP 端口（SNMP 立即超时）。
func closedUDPPort(t *testing.T) int {
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := c.LocalAddr().(*net.UDPAddr).Port
	c.Close()
	return p
}

func TestDumpEWS(t *testing.T) {
	var sawAuth, sawCookie bool
	mux := http.NewServeMux()
	mux.HandleFunc("/DevMgmt/ConsumableConfigDyn.xml", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><a:C xmlns:a="urn:a"><a:ConsumableInfo><a:ConsumableTypeEnum>ink</a:ConsumableTypeEnum>
<a:ConsumableLabelCode>K</a:ConsumableLabelCode><a:ConsumablePercentageLevelRemaining>44</a:ConsumablePercentageLevelRemaining><a:SerialNumber>CNX123456789</a:SerialNumber></a:ConsumableInfo></a:C>`))
	})
	mux.HandleFunc("/status.html", func(w http.ResponseWriter, r *http.Request) {
		sawAuth = sawAuth || r.Header.Get("Authorization") != ""
		sawCookie = sawCookie || r.Header.Get("Cookie") != ""
		_, _ = w.Write([]byte(`<html><body><p>Ink low. Admin: ops@example.com at 127.0.0.1</p><table class="jobLog"><tr><td>bob report.pdf</td></tr></table></body></html>`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	u, _ := url.Parse(srv.URL)

	dir := t.TempDir()
	profDir := filepath.Join(dir, "profiles")
	_ = os.Mkdir(profDir, 0o755)
	prof := `id: hp
vendor: HP
match: { keywords: ['hp officejet'] }
ews:
  enabled: false
  models: '(?i)^HP OfficeJet'
  port: ` + u.Port() + `
  pages:
    - path: /DevMgmt/ConsumableConfigDyn.xml
      format: xml
      supplies:
        - row: //ConsumableInfo
          color: { select: ConsumableLabelCode/text(), map: { K: black } }
          type: { select: ConsumableTypeEnum/text(), map: { ink: ink } }
          level: ConsumablePercentageLevelRemaining/text()
          level_is_percent: true
`
	if err := os.WriteFile(filepath.Join(profDir, "hp.yaml"), []byte(prof), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "x.snmprec")
	code, _, errOut := runArgs("dump", "-snmp-port", strconv.Itoa(closedUDPPort(t)), "-timeout", "200ms", "-retries", "0",
		"-ipp-port", strconv.Itoa(ippAnyPath(t)), "-profiles", profDir, "-o", out,
		"-ews-raw", "-ews-path", "/status.html", "-ews-port", u.Port(), "127.0.0.1")
	b, err := os.ReadFile(filepath.Join(dir, "x.ews.json"))
	if err != nil {
		t.Fatalf("退出码 %d：%s\n%v", code, errOut, err)
	}
	var d ewsDump
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatal(err)
	}
	if d.Profile != "hp" || d.Enabled || len(d.Pages) != 2 {
		t.Fatalf("导出：%s", b)
	}
	p0 := d.Pages[0]
	if !p0.FromProfile || len(p0.Supplies) != 1 || p0.Supplies[0].Percent != 44 || p0.Fingerprint == nil || p0.Raw == nil {
		t.Fatalf("规则页面：%s", b)
	}
	for _, leak := range []string{"CNX123456789", "ops@example.com", "127.0.0.1", "bob", "report.pdf"} {
		if strings.Contains(string(b), leak) {
			t.Errorf("导出中不应出现 %q", leak)
		}
	}
	if !strings.Contains(string(b), "Ink low") {
		t.Errorf("普通文本应保留：%s", b)
	}
	if sawAuth || sawCookie {
		t.Error("不应发送账号或 Cookie")
	}
	if !strings.Contains(errOut, "分享前请逐项检查") {
		t.Errorf("应提示检查：%s", errOut)
	}

	if code, _, _ := runArgs("dump", "-ews-path", "../etc/passwd", "127.0.0.1"); code != exitUsage {
		t.Errorf("非法路径应报用法错误：%d", code)
	}
}
