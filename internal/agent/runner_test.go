package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
)

type staticCollector struct {
	qs       []agentproto.Queue
	complete bool
}

func (c *staticCollector) Collect(context.Context) ([]agentproto.Queue, bool, error) {
	return append([]agentproto.Queue(nil), c.qs...), c.complete, nil
}

type rt func(*http.Request) (*http.Response, error)

func (f rt) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testRunner(t *testing.T, srvURL string, hc *http.Client, coll Collector) *Runner {
	t.Helper()
	st := &Store{Dir: t.TempDir()}
	if err := st.SaveEnrollment(Config{Server: srvURL, AgentID: "a1"}, "k"); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Store: st, Client: &Client{Server: srvURL, AgentID: "a1", Key: "k", HTTP: hc}, Collector: coll,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := r.Init(); err != nil {
		t.Fatal(err)
	}
	return r
}

// 启动时就连不上服务器：待发送项和补传内容都不能无限增长。
func TestOfflineBacklogBounded(t *testing.T) {
	down := &http.Client{Transport: rt(func(*http.Request) (*http.Response, error) { return nil, errors.New("断网") })}
	coll := &staticCollector{qs: []agentproto.Queue{{Key: "q", Status: "idle"}}, complete: true}
	r := testRunner(t, "https://127.0.0.1:1", down, coll)
	for range 300 {
		if err := r.Tick(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.st.Pending) > 2 {
		t.Fatalf("待发送项应合并为一段空缺 + 最新上报：%d 项", len(r.st.Pending))
	}
	if r.st.NextSeq != 301 {
		t.Fatalf("序号：%d", r.st.NextSeq)
	}
	b, _ := json.Marshal(r.st)
	if len(b) > maxHistoryBytes+64<<10 {
		t.Fatalf("状态文件过大：%d", len(b))
	}
}

// 服务器拒绝内容（400/413）时：上报改为空缺，补传内容丢弃，都不会卡住后面的数据。
func TestPermanentRejectionDoesNotBlock(t *testing.T) {
	var mu sync.Mutex
	gaps := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/agent/v1/state":
			_, _ = io.WriteString(w, `{"agent_id":"a1","last_seq":0,"interval_s":60}`)
		case "/agent/v1/nonce":
			_, _ = io.WriteString(w, `{"nonce":"n","ttl_s":30}`)
		case "/agent/v1/gap":
			gaps++
			_, _ = io.WriteString(w, `{"status":"ok"}`)
		default: // report / history
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = io.WriteString(w, `{"error":{"code":"invalid","message":"too large"}}`)
		}
	}))
	defer srv.Close()
	coll := &staticCollector{qs: []agentproto.Queue{{Key: "q", Status: "idle"}}, complete: true}
	r := testRunner(t, srv.URL, srv.Client(), coll)
	r.st.History = []agentproto.Content{content(0)}
	r.st.History[0].BootID, r.st.History[0].Seq = "old", 9
	if err := r.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.st.Pending) != 0 || len(r.st.History) != 0 || gaps != 1 {
		t.Fatalf("被拒绝的内容应改为空缺 / 丢弃：pending=%d history=%d gaps=%d", len(r.st.Pending), len(r.st.History), gaps)
	}
}

// 超大的队列信息会被裁剪到请求大小上限以内，并正确标记不完整。
func TestFitContent(t *testing.T) {
	var qs []agentproto.Queue
	for i := range agentproto.MaxQueues {
		q := agentproto.Queue{Key: strings.Repeat("k", 100) + itoa(uint64(i)), DisplayName: strings.Repeat("名", 80),
			Driver: strings.Repeat("d", 256), IEEE1284ID: strings.Repeat("i", 1024), Status: "idle", SuppliesComplete: true}
		for range agentproto.MaxSupplies {
			q.Supplies = append(q.Supplies, agentproto.Supply{Name: strings.Repeat("s", 128), Color: "black", Type: "toner", Level: 50, Capacity: 100, Unit: "percent"})
		}
		qs = append(qs, q)
	}
	c := agentproto.Content{InventoryComplete: true, Queues: qs}
	if !fitContent(&c) {
		t.Fatal("应裁剪")
	}
	rep := agentproto.Report{Content: c, Nonce: strings.Repeat("x", 64), AgeMS: map[string]int64{}}
	for _, q := range c.Queues {
		rep.AgeMS[q.Key] = 1 << 40
	}
	b, _ := json.Marshal(rep)
	if len(b) > agentproto.MaxReportBytes {
		t.Fatalf("裁剪后仍超过上限：%d", len(b))
	}
	if len(c.Queues) == agentproto.MaxQueues {
		// 只省略了耗材：清单仍完整，但耗材标记为不完整
		if !c.InventoryComplete || c.Queues[0].SuppliesComplete || len(c.Queues[0].Supplies) != 0 {
			t.Fatal("省略耗材后应标记耗材不完整")
		}
	} else if c.InventoryComplete {
		t.Fatal("省略队列后应标记清单不完整")
	}
	if small := (agentproto.Content{InventoryComplete: true, Queues: qs[:1]}); fitContent(&small) {
		t.Fatal("小的内容不应裁剪")
	}
}
