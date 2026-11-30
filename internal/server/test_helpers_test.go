package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/discovery"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

type fakeDevice struct {
	mu      sync.Mutex
	percent int
	down    bool
}

func (f *fakeDevice) set(pct int, down bool) {
	f.mu.Lock()
	f.percent, f.down = pct, down
	f.mu.Unlock()
}

func (f *fakeDevice) Scan(ctx context.Context, o discovery.Options) ([]*model.Printer, error) {
	p, err := f.Collect(ctx, "10.0.0.5", o.Collect)
	if err != nil {
		return nil, nil
	}
	return []*model.Printer{p}, nil
}

func (f *fakeDevice) Collect(ctx context.Context, ip string, o collector.Options) (*model.Printer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return nil, errors.New("timeout")
	}
	return &model.Printer{IP: ip, Model: "Test Printer", Serial: "SN1", Status: model.StatusIdle,
		Sources: []model.Source{model.SourceSNMP},
		Supplies: []model.Supply{
			{Name: "青色粉盒", RawName: "Cyan Toner", Type: "toner", Color: "cyan", Unit: "percent", Level: f.percent, Capacity: 100, Percent: f.percent},
			{Name: "黑色粉盒", RawName: "Black Toner", Type: "toner", Color: "black", Unit: "percent", Level: 80, Capacity: 100, Percent: 80},
		}}, nil
}

func (f *fakeDevice) CollectQueue(ctx context.Context, q collector.Queue, o collector.Options) (*model.Printer, error) {
	p, err := f.Collect(ctx, q.Host, o)
	if p != nil {
		p.Sources = []model.Source{model.SourceIPP}
		p.Stages = []model.StageOutcome{{Source: model.SourceIPP, Outcome: model.OutcomeOK, InventoryComplete: true, InventoryScope: model.ScopeIPP}}
		for i := range p.Supplies {
			p.Supplies[i].Source, p.Supplies[i].Scope = model.SourceIPP, model.ScopeIPP
		}
	}
	return p, err
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func testConfig(dir string) Config {
	c := DefaultConfig()
	c.Storage.DataDir = dir
	c.Storage.KeyFile = filepath.Join(dir, "master.key")
	return c
}

type client struct {
	t    *testing.T
	base string
	hc   *http.Client
	csrf string
	auth string
}

func (c *client) do(method, path string, body any, out any) int {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.csrf != "" {
		req.Header.Set("X-CSRF-Token", c.csrf)
	}
	if c.auth != "" {
		req.Header.Set("Authorization", "Bearer "+c.auth)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		var env struct{ Data json.RawMessage }
		_ = json.NewDecoder(resp.Body).Decode(&env)
		_ = json.Unmarshal(env.Data, out)
	}
	return resp.StatusCode
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("等待超时：%s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func removeFile(p string) error { return os.Remove(p) }

// fakeClock 是可控的测试时钟（可并发使用）：用 withClock 交给测试实例，用 Set、Add 调整时间。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock(t time.Time) *fakeClock { return &fakeClock{t: t} }

func (c *fakeClock) Now() time.Time  { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Set(t time.Time) { c.mu.Lock(); c.t = t; c.mu.Unlock() }
func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// testSetup 是 newTestApp 创建实例前的配置和选项；testOpt 修改它。
type testSetup struct {
	cfg  Config
	opts Options
}

type testOpt func(*testSetup)

// withClock 让实例使用可控时钟。
func withClock(c *fakeClock) testOpt { return func(s *testSetup) { s.opts.Now = c.Now } }

// withDevice 替换默认的 fakeDevice（采集、扫描的设备）。
func withDevice(d DeviceIO) testOpt { return func(s *testSetup) { s.opts.Device = d } }

// withConfig 在创建实例前修改配置。
func withConfig(f func(*Config)) testOpt { return func(s *testSetup) { f(&s.cfg) } }

// newTestApp 创建测试实例（独立的临时数据目录，测试结束时关闭）。默认使用 fakeDevice 和真实时钟。
func newTestApp(t testing.TB, opts ...testOpt) *App {
	t.Helper()
	s := testSetup{cfg: testConfig(t.TempDir()), opts: Options{Device: &fakeDevice{}, Logger: quietLog()}}
	for _, o := range opts {
		o(&s)
	}
	a, err := New(s.cfg, s.opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	return a
}

func snap(supplies ...model.Supply) *model.Printer {
	return &model.Printer{IP: "10.0.0.9", Model: "M", Serial: "S", Sources: []model.Source{model.SourceSNMP}, Supplies: supplies}
}

func toner(raw, color string, pct int) model.Supply {
	return model.Supply{Name: raw, RawName: raw, Type: "toner", Color: color, Level: pct, Capacity: 100, Percent: pct}
}

// addPrinter 添加打印机并返回 ID；低余量规则绑定一个渠道，便于检查待发通知。
func addPrinter(t *testing.T, a *App) (string, Rule) {
	t.Helper()
	rec := PrinterRecord{ID: newID("p"), Address: "10.0.0.9", Enabled: true}
	ch := Channel{ID: newID("ch"), Name: "x", Kind: "webhook", Enabled: true}
	var low Rule
	err := a.st.Update(func(tx *bolt.Tx) error {
		rules, _ := listJSON[Rule](tx, bRules)
		for _, r := range rules {
			r.ChannelIDs = []string{ch.ID}
			if r.Kind == RuleSupplyLow {
				low = r
			}
			_ = putJSON(tx, bRules, r.ID, r)
		}
		_ = putJSON(tx, bChannels, ch.ID, ch)
		_ = tx.Bucket(bAddr).Put([]byte(rec.Address), []byte(rec.ID))
		return putJSON(tx, bPrinters, rec.ID, rec)
	})
	if err != nil {
		t.Fatal(err)
	}
	return rec.ID, low
}

func ingest(t *testing.T, a *App, id string, p *model.Printer, at time.Time) {
	t.Helper()
	obs := Observation{PrinterID: id, Address: "10.0.0.9", Snapshot: p, At: at}
	if p == nil {
		obs.Err = "timeout"
	}
	if _, err := a.Ingest(obs); err != nil {
		t.Fatal(err)
	}
}

func states(t *testing.T, a *App) []AlertState {
	var out []AlertState
	_ = a.st.View(func(tx *bolt.Tx) error { out, _ = listJSON[AlertState](tx, bAlerts); return nil })
	return out
}

func deliveries(a *App) []Delivery {
	var out []Delivery
	_ = a.st.View(func(tx *bolt.Tx) error { out, _ = listJSON[Delivery](tx, bOutbox); return nil })
	return out
}

func firing(t *testing.T, a *App, kind string) int {
	n := 0
	for _, s := range states(t, a) {
		if s.State == AlertFiring && (kind == "" || s.Subject != "" == (kind == RuleSupplyLow)) {
			n++
		}
	}
	return n
}

func recOf(t *testing.T, a *App, id string) PrinterRecord {
	t.Helper()
	var rec PrinterRecord
	if err := a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bPrinters, id, &rec) }); err != nil {
		t.Fatal(err)
	}
	return rec
}

func itoa(n uint64) string { b, _ := json.Marshal(n); return string(b) }

var loopback = netip.MustParseAddr("127.0.0.1")
