package agent

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
)

// 本机 CUPS（unix 套接字）：读取全部队列，跳过远程队列和打印机组，不跟随跳转。
func TestCUPSCollect(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix 套接字")
	}
	dir, err := os.MkdirTemp("", "cups")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	sock := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	var gotPath, gotOp string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotPath = r.URL.Path
		if len(b) > 4 {
			gotOp = string(rune(b[2])) + string(rune(b[3]))
		}
		var e ipp.Encoder
		e.Header(ipp.StatusOK, 1)
		e.Group(ipp.TagOperation)
		e.Str(ipp.TagCharset, "attributes-charset", "utf-8")
		e.Group(ipp.TagPrinter)
		e.Str(ipp.TagName, "printer-name", "HP_USB")
		e.Str(ipp.TagText, "printer-make-and-model", "HP LaserJet M110w")
		e.Int(ipp.TagEnum, "printer-state", 3)
		e.Int(ipp.TagEnum, "printer-type", 0x0008|0x1000) // 彩色 + 本机：不能被误判为远程
		e.Str(ipp.TagKeyword, "printer-state-reasons", "none")
		e.Str(ipp.TagURI, "device-uri", "usb://HP/LaserJet?serial=X")
		e.Str(ipp.TagName, "marker-names", "Black Toner")
		e.Int(ipp.TagInteger, "marker-levels", 42)
		e.Str(ipp.TagName, "marker-colors", "#000000")
		e.Str(ipp.TagKeyword, "marker-types", "toner-cartridge")
		e.Group(ipp.TagPrinter)
		e.Str(ipp.TagName, "printer-name", "Remote")
		e.Int(ipp.TagEnum, "printer-type", 0x0002)
		e.Group(ipp.TagPrinter)
		e.Str(ipp.TagName, "printer-name", "Unplugged")
		e.Int(ipp.TagEnum, "printer-state", 5)
		e.Str(ipp.TagKeyword, "printer-state-reasons", "offline-report")
		e.Group(ipp.TagEnd)
		w.Header().Set("Content-Type", "application/ipp")
		_, _ = w.Write(e.Bytes())
	})}
	go srv.Serve(ln)
	defer srv.Close()

	sys := t.TempDir()
	lp := filepath.Join(sys, "class", "usbmisc", "lp0", "device")
	_ = os.MkdirAll(lp, 0o755)
	_ = os.WriteFile(filepath.Join(lp, "ieee1284_id"), []byte("MFG:HP;MDL:LaserJet M110w;SN:ABC;\n"), 0o644)

	c := &CUPS{Socket: sock, SysfsRoot: sys}
	qs, complete, err := c.Collect(context.Background())
	if err != nil || !complete {
		t.Fatal(err, complete)
	}
	if gotPath != "/" || gotOp != "\x40\x02" {
		t.Fatalf("应使用 CUPS-Get-Printers 访问 /：%q %x", gotPath, gotOp)
	}
	if len(qs) != 2 || qs[0].Key != "HP_USB" || qs[1].Key != "Unplugged" {
		t.Fatalf("队列：%+v", qs)
	}
	q := qs[0]
	if q.Status != "idle" || len(q.Supplies) != 1 || q.Supplies[0].Level != 42 || !q.SuppliesComplete || q.IEEE1284ID == "" {
		t.Fatalf("USB 队列：%+v", q)
	}
	if qs[1].Status != agentproto.StatusOffline {
		t.Fatalf("offline-report 应为脱机：%+v", qs[1])
	}
	if err := agentproto.ValidateQueues(qs, nil); err == nil {
		t.Fatal("缺少 observed_at 时校验应失败（由 Runner 填写）")
	}
}

func TestCUPSNoRedirect(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hits := 0
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Redirect(w, r, "http://127.0.0.1:1/elsewhere", http.StatusFound)
	})}
	go srv.Serve(ln)
	defer srv.Close()
	c, err := ParseCUPSTarget("http://" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Collect(context.Background()); err == nil || hits != 1 {
		t.Fatalf("跳转应按失败处理且不跟随：%v %d", err, hits)
	}
}

func TestParseTargets(t *testing.T) {
	for _, bad := range []string{"http://192.168.1.2:631", "https://127.0.0.1:631", "http://localhost:631", "unix:relative", "http://u:p@127.0.0.1:631", "http://127.0.0.1:631/admin"} {
		if _, err := ParseCUPSTarget(bad); err == nil {
			t.Errorf("应拒绝 CUPS 地址 %q", bad)
		}
	}
	if c, err := ParseCUPSTarget("http://[::1]"); err != nil || c.Origin != "http://[::1]:631" {
		t.Errorf("[::1]：%+v %v", c, err)
	}
	for _, bad := range []string{"http://h:8787", "https://u:p@h", "https://h/x", "https://h?a=1", "h:8787"} {
		if _, err := ParseServer(bad); err == nil {
			t.Errorf("应拒绝服务器地址 %q", bad)
		}
	}
	if s, err := ParseServer("https://h:8787/"); err != nil || s != "https://h:8787" {
		t.Errorf("服务器地址：%q %v", s, err)
	}
	if _, err := ParseFingerprint("sha256:abcd"); err == nil {
		t.Error("应拒绝过短的指纹")
	}
	fp := "SHA256:" + strings.Repeat("AB:", 31) + "AB"
	if got, err := ParseFingerprint(fp); err != nil || got != "sha256:"+strings.Repeat("ab", 32) {
		t.Errorf("指纹规范化：%q %v", got, err)
	}
}
