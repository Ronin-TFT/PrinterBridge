package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func getText(t *testing.T, h http.Handler, path, bearer string) (int, string) {
	t.Helper()
	req := httptest.NewRequest("GET", path, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	b, _ := io.ReadAll(rec.Body)
	return rec.Code, string(b)
}

// 就绪检查：后台循环没有启动或卡住时返回 503，正常时 200；存活检查始终 200。
func TestReadyz(t *testing.T) {
	a := newTestApp(t)
	h := a.Handler()
	if code, _ := getText(t, h, "/healthz", ""); code != 200 {
		t.Fatalf("/healthz：%d", code)
	}
	if code, body := getText(t, h, "/readyz", ""); code != 503 || !strings.Contains(body, "scheduler") {
		t.Fatalf("后台循环未启动时应 503：%d %q", code, body)
	}
	a.met.beat("scheduler")
	a.met.beat("dispatcher")
	if code, body := getText(t, h, "/readyz", ""); code != 200 || body != "ready "+Version+"\n" {
		t.Fatalf("应就绪：%d %q", code, body)
	}
	a.met.mu.Lock()
	a.met.beats["dispatcher"] = time.Now().Add(-10 * time.Minute)
	a.met.mu.Unlock()
	if code, body := getText(t, h, "/readyz", ""); code != 503 || body != "not ready: dispatcher\n" {
		t.Fatalf("通知发送卡住时应 503：%d %q", code, body)
	}
}

// 指标需要登录或 API 令牌；输出符合 Prometheus 文本格式，包含主要指标。
func TestMetrics(t *testing.T) {
	a := newTestApp(t)
	h := a.Handler()
	if code, _ := getText(t, h, "/api/v1/metrics", ""); code != 401 {
		t.Fatalf("未认证应 401，得到 %d", code)
	}
	_, full, err := a.CreateToken("prom", ScopeRead, 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := a.st.Update(func(tx *bolt.Tx) error {
		if err := saveDelivery(tx, Delivery{ID: "dl_a", ChannelID: "ch", State: DeliveryPending, CreatedAt: now.Add(-time.Hour), NextAt: now.Add(-time.Minute)}); err != nil {
			return err
		}
		return saveDelivery(tx, Delivery{ID: "dl_b", ChannelID: "ch", State: DeliveryPending, CreatedAt: now, NextAt: now.Add(time.Hour)})
	}); err != nil {
		t.Fatal(err)
	}
	a.met.collected(EndpointNetwork, true, 1500*time.Millisecond)
	a.met.collected(EndpointNetwork, false, 40*time.Second)
	a.met.delivered(ChannelWebhook, "sent")
	a.met.pollDone(JobSucceeded, 3*time.Second)
	a.maintain(t.Context())

	code, body := getText(t, h, "/api/v1/metrics", full)
	if code != 200 {
		t.Fatalf("GET /api/v1/metrics：%d %s", code, body)
	}
	line := regexp.MustCompile(`^[a-z_]+(\{[a-z_]+="[^"]*"(,[a-z_]+="[^"]*")*\})? [-+0-9.eInf]+$`)
	for _, l := range strings.Split(strings.TrimSpace(body), "\n") {
		if !strings.HasPrefix(l, "#") && !line.MatchString(l) {
			t.Errorf("格式不对：%q", l)
		}
	}
	for _, want := range []string{
		`printerbridge_build_info{version="` + Version + `"} 1`,
		`printerbridge_ready 0`,
		`printerbridge_outbox_pending 2`,
		`printerbridge_outbox_due 1`,
		`printerbridge_collection_duration_seconds_bucket{endpoint="network_printer",result="ok",le="2"} 1`,
		`printerbridge_collection_duration_seconds_bucket{endpoint="network_printer",result="error",le="30"} 0`,
		`printerbridge_collection_duration_seconds_count{endpoint="network_printer",result="error"} 1`,
		`printerbridge_deliveries_total{kind="webhook",result="sent"} 1`,
		`printerbridge_poll_jobs_total{state="succeeded"} 1`,
		`printerbridge_maintenance_last_incomplete 0`,
		`printerbridge_db_update_duration_seconds_count `,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("缺少 %q", want)
		}
	}
	m := regexp.MustCompile(`printerbridge_outbox_oldest_pending_age_seconds ([0-9.]+)`).FindStringSubmatch(body)
	if m == nil || !strings.HasPrefix(m[1], "36") { // 约 3600 秒
		t.Errorf("最早待发通知的时长不对：%v", m)
	}
}

// 同时处理的指标请求有上限，多余的立即返回 503。
func TestLimitInflight(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 2)
	h := limitInflight(2, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-release
	}))
	for range 2 {
		go h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	}
	<-entered
	<-entered
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != 503 {
		t.Fatalf("超过上限应返回 503，得到 %d", rec.Code)
	}
	close(release)
}
