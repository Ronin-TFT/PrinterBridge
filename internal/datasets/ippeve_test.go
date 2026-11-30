package datasets

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
)

// TestIPPEverywhereSimulator 用 CUPS 的 ippeveprinter（严格按 IPP Everywhere 实现）验证 IPP 采集。
// 需要本机安装 ippeveprinter，并设置 PB_IPPEVE=1 启用（会启动子进程，只监听本机、不做 DNS-SD 广播）。
func TestIPPEverywhereSimulator(t *testing.T) {
	if os.Getenv("PB_IPPEVE") != "1" {
		t.Skip("设置 PB_IPPEVE=1 启用（需要 ippeveprinter）")
	}
	bin, err := exec.LookPath("ippeveprinter")
	if err != nil {
		t.Skip("没有 ippeveprinter")
	}
	type want struct {
		name    string
		percent int
		note    string
	}
	cases := map[string]struct {
		model    string
		serial   string
		supplies []want
	}{
		"color-laser": {"PBTest Color Laser 4000", "PBTEST-CL-0001", []want{
			{"黑色墨粉", 80, ""}, {"青色墨粉", 45, ""}, {"品红墨粉", 12, ""}, {"黄色墨粉", 3, ""}, {"废粉盒", 60, ""}}},
		"mono-laser": {"PBTest Mono Laser 2000", "PBTEST-ML-0001", []want{
			{"黑色粉盒", 64, ""}, {"硒鼓", 88, ""}}},
		"inkjet": {"PBTest InkJet 600", "PBTEST-IJ-0001", []want{
			{"黑色墨水", 55, ""}, {"青色墨水", -1, "有余量"}, {"品红墨水", 30, ""}, {"黄色墨水", -1, "未知"}, {"维护箱", 20, ""}}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			port := freePort(t)
			conf, _ := filepath.Abs(filepath.Join("../../testdata/ipp", name+".conf"))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, "-r", "off", "-n", "localhost", "-p", strconv.Itoa(port),
				"-d", t.TempDir(), "-a", conf, "PBTest "+name)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { cancel(); _ = cmd.Wait() }()
			waitTCP(t, port)

			o := collector.DefaultOptions()
			o.DisableSNMP = true
			o.IPPPort = port
			p, err := collector.Collect(ctx, "127.0.0.1", o)
			if err != nil {
				t.Fatal(err)
			}
			if p.Model != c.model || p.Serial != c.serial {
				t.Errorf("型号/序列号：%q %q", p.Model, p.Serial)
			}
			if len(p.Supplies) != len(c.supplies) {
				t.Fatalf("耗材数 %d：%+v", len(p.Supplies), p.Supplies)
			}
			for i, w := range c.supplies {
				s := p.Supplies[i]
				if s.Name != w.name || s.Percent != w.percent || s.Note != w.note {
					t.Errorf("耗材 %d：%q %d %q，应为 %+v", i, s.Name, s.Percent, s.Note, w)
				}
			}
		})
	}
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func waitTCP(t *testing.T, port int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 200*time.Millisecond); err == nil {
			c.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("ippeveprinter 没有启动")
}
