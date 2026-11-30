package main

import (
	"archive/zip"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/device"
	"github.com/Ronin-TFT/PrinterBridge/internal/profile"
	"github.com/Ronin-TFT/PrinterBridge/internal/simulate"
)

// simPrinter 在本机模拟一台打印机，返回 SNMP 端口。
func simPrinter(t *testing.T, rec string) int {
	t.Helper()
	d, err := simulate.Read(strings.NewReader(rec))
	if err != nil {
		t.Fatal(err)
	}
	d.Name = "public"
	a, err := simulate.NewAgent([]*simulate.Device{d})
	if err != nil {
		t.Fatal(err)
	}
	addr, err := a.Listen("127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = a.Serve(ctx) }()
	return addr.(*net.UDPAddr).Port
}

func reportRecord(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../testdata/snmprec/pantum-mono.snmprec")
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "1.3.6.1.2.1.1.4.0|4|Zhang San 13800000000\n" +
		"1.3.6.1.2.1.43.5.1.1.5.1|4|Li Si Repair\n" +
		"1.3.6.1.2.1.43.15.1.1.9.1.1|4x|001122aabbcc\n" +
		"1.3.6.1.2.1.43.15.1.1.9.1.2|4|012345\n" +
		"1.3.6.1.2.1.43.16.5.1.2.1.1|4|Printing salary.docx\n" +
		"1.3.6.1.2.1.43.18.1.1.8.1.9|4|call Li Si Repair at 10.1.2.3\n"
}

func withStdin(t *testing.T, r io.Reader) {
	t.Helper()
	old := stdin
	stdin = r
	t.Cleanup(func() { stdin = old })
}

func reportArgs(port int, out string) []string {
	return []string{"report", "-no-ipp", "-snmp-port", strconv.Itoa(port), "-o", out, "127.0.0.1"}
}

func readZip(t *testing.T, path string) map[string]string {
	t.Helper()
	zr, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	out := map[string]string{}
	for _, f := range zr.File {
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		out[f.Name] = string(b)
	}
	return out
}

func TestReport(t *testing.T) {
	t.Setenv("PB_COMMUNITY", "")
	port := simPrinter(t, reportRecord(t))
	out := filepath.Join(t.TempDir(), "r.zip")
	// 品牌、型号（回车用默认）、类型（先填错）、黑白、页数（先填错）、黑色余量、说明（含标识）、确认
	withStdin(t, strings.NewReader("奔图\n\n9\n1\n2\nabc\n12\n35%\npanel at 192.168.9.9 by Zhang San 13800000000\nyes\n"))
	code, o, e := runArgs(reportArgs(port, out)...)
	if code != exitOK {
		t.Fatalf("退出码 %d：%s %s", code, o, e)
	}
	files := readZip(t, out)
	if len(files) != 3 {
		t.Fatalf("文件不对：%v", files)
	}
	for name, body := range files {
		for _, leak := range []string{"Zhang San", "13800000000", "Li Si", "salary", "PANTUM-LAB", "10.1.2.3", "192.168.9.9", "127.0.0.1", "001122aabbcc", "|012345"} {
			if strings.Contains(body, leak) {
				t.Errorf("%s 泄露了 %q", name, leak)
			}
		}
	}
	for _, leak := range []string{"Zhang San", "salary", "10.1.2.3"} {
		if strings.Contains(o, leak) {
			t.Errorf("预览泄露了 %q", leak)
		}
	}
	// 解开后就是一份可以直接读取、通过脱敏检查的设备数据
	dir := t.TempDir()
	for name, body := range files {
		base := filepath.Base(name)
		if base == "recognized.json" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, base), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d, err := device.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if x := d.Unredacted(); len(x) != 0 {
		t.Errorf("没脱敏干净：%v", x)
	}
	ex := d.Expected
	if ex.Vendor != "奔图" || ex.Tech != "laser" || ex.Color != "mono" || ex.PageCount == nil || *ex.PageCount != 12 ||
		len(ex.Supplies) != 1 || ex.Supplies[0].Percent != 35 || ex.Verified {
		t.Errorf("填写的内容不对：%+v", ex)
	}
	if p := d.Parse(profile.MustDefault()); p.Profile != "pantum" {
		t.Errorf("脱敏后应仍能识别品牌：%q", p.Profile)
	}

	// 不覆盖已有文件
	withStdin(t, strings.NewReader("奔图\n\n\n2\n\n\n\nyes\n"))
	if code, _, e := runArgs(reportArgs(port, out)...); code != exitFail || !strings.Contains(e, "已经存在") {
		t.Errorf("应拒绝覆盖：%d %s", code, e)
	}
}

func TestReportCancelled(t *testing.T) {
	t.Setenv("PB_COMMUNITY", "")
	port := simPrinter(t, reportRecord(t))
	for name, in := range map[string]string{"输入 no": "\n\n\n2\n\n\n\nno\n", "输入提前结束": "\n\n", "yes 后没有换行": "\n\n\n2\n\n\n\nyes"} {
		out := filepath.Join(t.TempDir(), "r.zip")
		withStdin(t, strings.NewReader(in))
		if code, _, _ := runArgs(reportArgs(port, out)...); code != exitFail {
			t.Errorf("%s：退出码 %d", name, code)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Errorf("%s：不应写入文件", name)
		}
	}
}

// 等待输入时按 Ctrl-C 应立即退出。
func TestReportInterruptedAtPrompt(t *testing.T) {
	t.Setenv("PB_COMMUNITY", "")
	port := simPrinter(t, reportRecord(t))
	pr, pw := io.Pipe()
	defer pw.Close()
	withStdin(t, pr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var o, e syncBuf
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, reportArgs(port, filepath.Join(t.TempDir(), "r.zip")), &o, &e)
	}()
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(o.String(), "品牌") {
		if time.Now().After(deadline) {
			t.Fatalf("没有出现提示：%s %s", o.String(), e.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case code := <-done:
		if code != exitInterrupted {
			t.Fatalf("退出码 %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("没有退出")
	}
}

func TestSlugAndClean(t *testing.T) {
	for in, want := range map[[2]string]string{
		{"Pantum", "Pantum P3300"}:      "pantum-p3300",
		{"HP", "../../etc/passwd"}:      "hp-etc-passwd",
		{"奔图", "打印机"}:                   "printer",
		{"", "A/B\\C:D"}:                "a-b-c-d",
		{"x", strings.Repeat("y", 200)}: "x-" + strings.Repeat("y", 58),
	} {
		if got := slug(in[0], in[1]); got != want {
			t.Errorf("slug(%v) = %q，应为 %q", in, got, want)
		}
	}
	if got := clean("a\x1b[31mb‮c\nd"); strings.ContainsAny(got, "\x1b\n‮") {
		t.Errorf("clean 没去掉控制字符：%q", got)
	}
}
