package server

import (
	"context"
	"sync"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/discovery"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// gateDevice：扫描一直进行到 scanGate 关闭；读取 slowIP 时等到 collectGate 关闭。记录每个地址同时读取的最大数量。
type gateDevice struct {
	*fakeDevice
	scanGate, collectGate chan struct{}
	slowIP                string
	mu                    sync.Mutex
	inflight, peak        map[string]int
	scanning              bool
}

func newGateDevice() *gateDevice {
	return &gateDevice{fakeDevice: &fakeDevice{percent: 50}, scanGate: make(chan struct{}), collectGate: make(chan struct{}),
		inflight: map[string]int{}, peak: map[string]int{}}
}

func (g *gateDevice) Scan(ctx context.Context, o discovery.Options) ([]*model.Printer, error) {
	g.mu.Lock()
	g.scanning = true
	g.mu.Unlock()
	defer func() { g.mu.Lock(); g.scanning = false; g.mu.Unlock() }()
	select {
	case <-g.scanGate:
	case <-ctx.Done():
	}
	return nil, nil
}

func (g *gateDevice) Collect(ctx context.Context, ip string, o collector.Options) (*model.Printer, error) {
	g.mu.Lock()
	g.inflight[ip]++
	g.peak[ip] = max(g.peak[ip], g.inflight[ip])
	g.mu.Unlock()
	defer func() { g.mu.Lock(); g.inflight[ip]--; g.mu.Unlock() }()
	if ip == g.slowIP {
		select {
		case <-g.collectGate:
		case <-ctx.Done():
		}
	}
	return g.fakeDevice.Collect(ctx, ip, o)
}

func (g *gateDevice) isScanning() bool { g.mu.Lock(); defer g.mu.Unlock(); return g.scanning }

func laneApp(t *testing.T, dev DeviceIO) *App {
	t.Helper()
	a := newTestApp(t, withDevice(dev))
	ctx, cancel := context.WithCancel(context.Background())
	go a.runJobs(ctx)
	t.Cleanup(cancel)
	return a
}

func addTarget(t *testing.T, a *App, cidr string) string {
	t.Helper()
	tg := ScanTarget{ID: newID("tg"), Name: "t", CIDRs: []string{cidr}}
	if err := a.st.Update(func(tx *bolt.Tx) error { return putJSON(tx, bTargets, tg.ID, tg) }); err != nil {
		t.Fatal(err)
	}
	return tg.ID
}

func jobState(a *App, id string) string { j, _ := a.GetJob(id); return j.State }

func enqueue(t *testing.T, a *App, j Job) Job {
	t.Helper()
	j, err := a.Enqueue(j)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// 刷新单台打印机不用等长时间的扫描（打印机不在扫描网段内）。
func TestSelectedPollRunsDuringScan(t *testing.T) {
	g := newGateDevice()
	a := laneApp(t, g)
	defer close(g.scanGate)
	id, _ := addPrinter(t, a) // 10.0.0.9
	tg := addTarget(t, a, "192.168.50.0/24")
	scan := enqueue(t, a, Job{Kind: JobScan, Key: "scan:" + tg, TargetID: tg})
	waitFor(t, "扫描开始", g.isScanning)
	poll := enqueue(t, a, Job{Kind: JobPoll, Key: "poll:" + id, PrinterIDs: []string{id}})
	waitFor(t, "指定轮询完成", func() bool { return jobState(a, poll.ID) == JobSucceeded })
	if s := jobState(a, scan.ID); s != JobRunning {
		t.Fatalf("扫描应仍在进行：%s", s)
	}
}

// 打印机在扫描网段内：等扫描结束再轮询，不同时读取。
func TestSelectedPollWaitsForOverlappingScan(t *testing.T) {
	g := newGateDevice()
	a := laneApp(t, g)
	id, _ := addPrinter(t, a)
	tg := addTarget(t, a, "10.0.0.0/24")
	scan := enqueue(t, a, Job{Kind: JobScan, Key: "scan:" + tg, TargetID: tg})
	waitFor(t, "扫描开始", g.isScanning)
	poll := enqueue(t, a, Job{Kind: JobPoll, Key: "poll:" + id, PrinterIDs: []string{id}})
	time.Sleep(300 * time.Millisecond)
	if s := jobState(a, poll.ID); s != JobQueued {
		t.Fatalf("与扫描重叠的轮询应等待：%s", s)
	}
	close(g.scanGate)
	waitFor(t, "扫描结束后轮询完成", func() bool { return jobState(a, poll.ID) == JobSucceeded })
	if s := jobState(a, scan.ID); s == JobRunning || s == JobQueued {
		t.Fatalf("扫描应已结束：%s", s)
	}
}

// 全部轮询和指定轮询同时运行，但同一台打印机不会被同时读取。
func TestFullAndSelectedPollDoNotOverlapOnDevice(t *testing.T) {
	g := newGateDevice()
	g.slowIP = "10.0.0.9"
	a := laneApp(t, g)
	id, _ := addPrinter(t, a)
	full := enqueue(t, a, Job{Kind: JobPoll, Key: "poll:all"})
	waitFor(t, "全部轮询开始读取", func() bool { g.mu.Lock(); defer g.mu.Unlock(); return g.inflight["10.0.0.9"] == 1 })
	poll := enqueue(t, a, Job{Kind: JobPoll, Key: "poll:" + id, PrinterIDs: []string{id}})
	waitFor(t, "指定轮询开始", func() bool { return jobState(a, poll.ID) == JobRunning })
	time.Sleep(200 * time.Millisecond)
	close(g.collectGate)
	waitFor(t, "两个任务都完成", func() bool {
		return jobState(a, full.ID) == JobSucceeded && jobState(a, poll.ID) == JobSucceeded
	})
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.peak["10.0.0.9"] != 1 {
		t.Fatalf("同一台打印机被同时读取了 %d 次", g.peak["10.0.0.9"])
	}
}

// 连续的指定轮询不会让一个更早排队、与它们重叠的扫描一直等下去。
func TestScanNotStarvedBySelectedPolls(t *testing.T) {
	g := newGateDevice()
	g.slowIP = "10.0.0.9"
	a := laneApp(t, g)
	defer close(g.scanGate)
	id, _ := addPrinter(t, a)
	tg := addTarget(t, a, "10.0.0.0/24")
	first := enqueue(t, a, Job{Kind: JobPoll, Key: "poll:" + id, PrinterIDs: []string{id}})
	waitFor(t, "第一个轮询开始", func() bool { return jobState(a, first.ID) == JobRunning })
	scan := enqueue(t, a, Job{Kind: JobScan, Key: "scan:" + tg, TargetID: tg})
	time.Sleep(10 * time.Millisecond)
	second := enqueue(t, a, Job{Kind: JobPoll, Key: "poll2:" + id, PrinterIDs: []string{id}})
	close(g.collectGate)
	waitFor(t, "扫描开始", g.isScanning)
	if s := jobState(a, second.ID); s != JobQueued {
		t.Fatalf("更晚排队的轮询应等扫描：%s", s)
	}
	_ = scan
}
