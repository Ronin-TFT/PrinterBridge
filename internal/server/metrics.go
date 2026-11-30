package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

// 运行指标：/readyz 判断服务是否在正常工作，/api/v1/metrics 以 Prometheus 文本格式输出指标。
// 指标只按协议、渠道类型、结果等少量固定值分组，不按打印机分组（避免标签数量随打印机增长）。

// 后台循环的心跳：超过这么久没有活动就认为卡住了。
var loopStale = map[string]time.Duration{
	"scheduler":  30 * time.Second, // 每秒一次
	"dispatcher": 2 * time.Minute,  // 每 5 秒一轮；每发送一条也会更新（单条最多 15 秒）
}

type histogram struct {
	bounds []float64
	counts []uint64 // 与 bounds 对应，最后多一个 +Inf
	sum    float64
	n      uint64
}

func newHistogram(bounds ...float64) *histogram {
	return &histogram{bounds: bounds, counts: make([]uint64, len(bounds)+1)}
}

func (h *histogram) observe(v float64) {
	i := sort.SearchFloat64s(h.bounds, v) // 第一个 >= v 的桶
	h.counts[i]++
	h.sum += v
	h.n++
}

type metrics struct {
	mu          sync.Mutex
	beats       map[string]time.Time
	collections map[[2]string]*histogram // [接入方式, 结果]
	deliveries  map[[2]string]uint64     // [渠道类型, 结果]
	pollJobs    map[string]uint64        // 结束状态
	lastPoll    time.Duration
	lastPollAt  time.Time
	dbUpdate    *histogram
	jobWait     map[string]*histogram // 任务分类 → 排队等待时间
	jobRun      map[string]*histogram // 任务分类 → 运行时间

	// 读数据库的检查（/readyz 不需要登录，指标也可能被频繁抓取）：同一时间只有一个在进行，结果短暂缓存，
	// 调用者最多等 2 秒。数据库卡住时请求不会堆积读事务。
	dbProbe sharedProbe[struct{}]
	dbStats sharedProbe[dbStats]
}

type dbStats struct {
	size, printers, pending, overdue int
	oldest, at                       time.Time
}

// sharedProbe 让并发的调用共用同一次后台操作，并在 ttl 内复用结果。
type sharedProbe[T any] struct {
	mu    sync.Mutex
	done  chan struct{} // 非 nil：操作进行中
	start time.Time
	at    time.Time
	val   T
	err   error
}

func (p *sharedProbe[T]) get(ctx context.Context, ttl, wait time.Duration, fn func() (T, error)) (T, error) {
	p.mu.Lock()
	if p.done == nil && !p.at.IsZero() && time.Since(p.at) < ttl {
		v, err := p.val, p.err
		p.mu.Unlock()
		return v, err
	}
	if p.done == nil {
		done := make(chan struct{})
		p.done, p.start = done, time.Now()
		go func() {
			v, err := fn()
			p.mu.Lock()
			p.val, p.err, p.at, p.done = v, err, time.Now(), nil
			p.mu.Unlock()
			close(done)
		}()
	}
	done, left := p.done, wait-time.Since(p.start)
	p.mu.Unlock()
	t := time.NewTimer(max(left, 0))
	defer t.Stop()
	var zero T
	select {
	case <-done:
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.val, p.err
	case <-t.C:
		return zero, errors.New("读取超时")
	case <-ctx.Done():
		return zero, errors.New("已取消")
	}
}

func newMetrics() *metrics {
	return &metrics{
		beats:       map[string]time.Time{},
		collections: map[[2]string]*histogram{},
		deliveries:  map[[2]string]uint64{},
		pollJobs:    map[string]uint64{},
		dbUpdate:    newHistogram(0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5),
		jobWait:     map[string]*histogram{},
		jobRun:      map[string]*histogram{},
	}
}

func (m *metrics) beat(loop string) {
	m.mu.Lock()
	m.beats[loop] = time.Now()
	m.mu.Unlock()
}

func (m *metrics) collected(endpoint string, ok bool, d time.Duration) {
	res := "ok"
	if !ok {
		res = "error"
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.collections[[2]string{endpoint, res}]
	if h == nil {
		h = newHistogram(0.5, 1, 2, 5, 10, 30, 60)
		m.collections[[2]string{endpoint, res}] = h
	}
	h.observe(d.Seconds())
}

func (m *metrics) delivered(kind, result string) {
	m.mu.Lock()
	m.deliveries[[2]string{kind, result}]++
	m.mu.Unlock()
}

func (m *metrics) pollDone(state string, d time.Duration) {
	m.mu.Lock()
	m.pollJobs[state]++
	m.lastPoll, m.lastPollAt = d, time.Now()
	m.mu.Unlock()
}

var jobBuckets = []float64{0.1, 0.5, 1, 5, 10, 30, 60, 300, 900, 3600}

func observeIn(hs map[string]*histogram, key string, d time.Duration) {
	h := hs[key]
	if h == nil {
		h = newHistogram(jobBuckets...)
		hs[key] = h
	}
	h.observe(max(d, 0).Seconds())
}

// jobStarted 记录任务开始前排队等了多久；jobFinished 记录运行了多久。
func (m *metrics) jobStarted(class string, wait time.Duration) {
	m.mu.Lock()
	observeIn(m.jobWait, class, wait)
	m.mu.Unlock()
}

func (m *metrics) jobFinished(class string, d time.Duration) {
	m.mu.Lock()
	observeIn(m.jobRun, class, d)
	m.mu.Unlock()
}

func (m *metrics) observeUpdate(d time.Duration) {
	m.mu.Lock()
	m.dbUpdate.observe(d.Seconds())
	m.mu.Unlock()
}

// ---------- 就绪检查 ----------

type readyCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

// readiness 检查数据库能否读取、后台循环是否在运行。
func (a *App) readiness(ctx context.Context) (bool, []readyCheck) {
	var checks []readyCheck
	// 数据库：读一次版本号（数据库文件出错或被长时间占用时超时）
	dbc := readyCheck{Name: "database", OK: true}
	if err := a.probeDB(ctx); err != nil {
		dbc.OK, dbc.Detail = false, err.Error()
	}
	checks = append(checks, dbc)

	now := time.Now()
	a.met.mu.Lock()
	beats := map[string]time.Time{}
	for k, v := range a.met.beats {
		beats[k] = v
	}
	a.met.mu.Unlock()
	names := make([]string, 0, len(loopStale))
	for k := range loopStale {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, name := range names {
		c := readyCheck{Name: name, OK: true}
		switch last, ok := beats[name]; {
		case !ok:
			c.OK, c.Detail = false, "尚未启动"
		case now.Sub(last) > loopStale[name]:
			c.OK, c.Detail = false, fmt.Sprintf("%s 没有活动", now.Sub(last).Round(time.Second))
		}
		checks = append(checks, c)
	}
	ok := true
	for _, c := range checks {
		ok = ok && c.OK
	}
	return ok, checks
}

// probeDB 读一次数据库版本，确认数据库可读（共用、缓存 1 秒，最多等 2 秒）。
func (a *App) probeDB(ctx context.Context) error {
	_, err := a.met.dbProbe.get(ctx, time.Second, 2*time.Second, func() (struct{}, error) {
		return struct{}{}, a.st.View(func(tx *bolt.Tx) error {
			if tx.Bucket(bMeta).Get([]byte("schema")) == nil {
				return fmt.Errorf("缺少数据库版本")
			}
			return nil
		})
	})
	return err
}

// readDBStats 统计数据库大小和发件箱状态（共用、缓存 5 秒，最多等 2 秒）。
func (a *App) readDBStats(ctx context.Context) (dbStats, error) {
	return a.met.dbStats.get(ctx, 5*time.Second, 2*time.Second, func() (dbStats, error) {
		s := dbStats{at: time.Now()}
		err := a.st.View(func(tx *bolt.Tx) error {
			s.size = int(tx.Size())
			s.printers = tx.Bucket(bPrinters).Stats().KeyN
			// 待发送的通知：只读索引键（键里带创建时间、下次发送时间），不解码记录
			_ = tx.Bucket(bOutboxChan).ForEach(func(k, _ []byte) error {
				s.pending++
				if i := bytes.IndexByte(k, 0); i >= 0 && len(k) >= i+9 {
					if t := keyTime(k[i+1:]); s.oldest.IsZero() || t.Before(s.oldest) {
						s.oldest = t
					}
				}
				return nil
			})
			c := tx.Bucket(bOutboxDue).Cursor()
			for k, _ := c.First(); k != nil && !keyTime(k).After(s.at); k, _ = c.Next() {
				s.overdue++
			}
			return nil
		})
		return s, err
	})
}

// hReady 是就绪检查（不需要登录）：正常时返回 200，否则 503，并列出未通过的项目名称。
func (a *App) hReady(w http.ResponseWriter, r *http.Request) {
	ok, checks := a.readiness(r.Context())
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if ok {
		_, _ = fmt.Fprintf(w, "ready %s\n", Version)
		return
	}
	var bad []string
	for _, c := range checks {
		if !c.OK {
			bad = append(bad, c.Name)
		}
	}
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = fmt.Fprintf(w, "not ready: %s\n", strings.Join(bad, ", "))
}

// ---------- 指标 ----------

// limitInflight 限制同时处理的请求数，超出时立即返回 503（不排队）。
func limitInflight(n int, h http.Handler) http.Handler {
	sem := make(chan struct{}, n)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
			h.ServeHTTP(w, r)
		default:
			w.Header().Set("Retry-After", "5")
			writeErr(w, &apiError{Status: http.StatusServiceUnavailable, Code: "busy", Message: "正在处理之前的指标请求，请稍后再试"})
		}
	})
}

func (a *App) hMetrics(w http.ResponseWriter, r *http.Request) error {
	var buf bytes.Buffer
	a.writeMetrics(r.Context(), &buf)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, err := w.Write(buf.Bytes())
	return err
}

func promLabel(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s)
}

func promFloat(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }

func (a *App) writeMetrics(ctx context.Context, w io.Writer) {
	p := func(f string, args ...any) { _, _ = fmt.Fprintf(w, f, args...) }
	help := func(name, typ, text string) { p("# HELP %s %s\n# TYPE %s %s\n", name, text, name, typ) }
	now := time.Now()

	help("printerbridge_build_info", "gauge", "Version of the running server.")
	p("printerbridge_build_info{version=\"%s\"} 1\n", promLabel(Version))
	help("printerbridge_start_time_seconds", "gauge", "Server start time (Unix seconds).")
	p("printerbridge_start_time_seconds %d\n", startedAt.Unix())

	ok, checks := a.readiness(ctx)
	help("printerbridge_ready", "gauge", "1 when every readiness check passes.")
	p("printerbridge_ready %d\n", b2i(ok))
	help("printerbridge_ready_check", "gauge", "Result of each readiness check (1 = ok).")
	for _, c := range checks {
		p("printerbridge_ready_check{check=\"%s\"} %d\n", c.Name, b2i(c.OK))
	}

	m := a.met
	m.mu.Lock()
	help("printerbridge_loop_last_activity_age_seconds", "gauge", "Seconds since a background loop last made progress.")
	for _, name := range sortedKeys(m.beats) {
		p("printerbridge_loop_last_activity_age_seconds{loop=\"%s\"} %s\n", name, promFloat(now.Sub(m.beats[name]).Seconds()))
	}
	help("printerbridge_collection_duration_seconds", "histogram", "Time to read one printer, by endpoint type and result.")
	keys := make([][2]string, 0, len(m.collections))
	for k := range m.collections {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(x, y [2]string) int { return strings.Compare(x[0]+"\x00"+x[1], y[0]+"\x00"+y[1]) })
	for _, k := range keys {
		writeHisto(p, "printerbridge_collection_duration_seconds", fmt.Sprintf("endpoint=\"%s\",result=\"%s\"", k[0], k[1]), m.collections[k])
	}
	help("printerbridge_deliveries_total", "counter", "Notification send attempts, by channel type and result.")
	dkeys := make([][2]string, 0, len(m.deliveries))
	for k := range m.deliveries {
		dkeys = append(dkeys, k)
	}
	slices.SortFunc(dkeys, func(x, y [2]string) int { return strings.Compare(x[0]+"\x00"+x[1], y[0]+"\x00"+y[1]) })
	for _, k := range dkeys {
		p("printerbridge_deliveries_total{kind=\"%s\",result=\"%s\"} %d\n", promLabel(k[0]), k[1], m.deliveries[k])
	}
	help("printerbridge_poll_jobs_total", "counter", "Finished poll jobs, by final state.")
	for _, st := range sortedKeys(m.pollJobs) {
		p("printerbridge_poll_jobs_total{state=\"%s\"} %d\n", st, m.pollJobs[st])
	}
	if !m.lastPollAt.IsZero() {
		help("printerbridge_last_poll_duration_seconds", "gauge", "Duration of the most recent poll job.")
		p("printerbridge_last_poll_duration_seconds %s\n", promFloat(m.lastPoll.Seconds()))
		help("printerbridge_last_poll_timestamp_seconds", "gauge", "When the most recent poll job finished (Unix seconds).")
		p("printerbridge_last_poll_timestamp_seconds %d\n", m.lastPollAt.Unix())
	}
	help("printerbridge_job_queue_wait_seconds", "histogram", "Time jobs waited in the queue before starting, by job class (scan, poll_all, poll_selected).")
	for _, k := range sortedKeys(m.jobWait) {
		writeHisto(p, "printerbridge_job_queue_wait_seconds", fmt.Sprintf("class=\"%s\"", k), m.jobWait[k])
	}
	help("printerbridge_job_duration_seconds", "histogram", "Time jobs ran, by job class.")
	for _, k := range sortedKeys(m.jobRun) {
		writeHisto(p, "printerbridge_job_duration_seconds", fmt.Sprintf("class=\"%s\"", k), m.jobRun[k])
	}
	help("printerbridge_db_update_duration_seconds", "histogram", "Duration of database write transactions.")
	writeHisto(p, "printerbridge_db_update_duration_seconds", "", m.dbUpdate)
	m.mu.Unlock()

	a.mu.Lock()
	lanes := a.lanes()
	queued := make([]int, len(lanes))
	running := make([]bool, len(lanes))
	for i, l := range lanes {
		queued[i], running[i] = len(l.queue), l.running != nil
	}
	a.mu.Unlock()
	help("printerbridge_job_queue_length", "gauge", "Jobs waiting to run, by lane (main: scans and full polls; express: selected printers).")
	for i, l := range lanes {
		p("printerbridge_job_queue_length{lane=\"%s\"} %d\n", l.name, queued[i])
	}
	help("printerbridge_job_running", "gauge", "1 while a job is running in the lane.")
	for i, l := range lanes {
		p("printerbridge_job_running{lane=\"%s\"} %d\n", l.name, b2i(running[i]))
	}

	st, err := a.readDBStats(ctx)
	help("printerbridge_db_stats_available", "gauge", "1 when the database statistics below could be read.")
	p("printerbridge_db_stats_available %d\n", b2i(err == nil))
	if err == nil {
		help("printerbridge_db_size_bytes", "gauge", "Size of the database file.")
		p("printerbridge_db_size_bytes %d\n", st.size)
		help("printerbridge_printers", "gauge", "Printer records in the inventory (including archived).")
		p("printerbridge_printers %d\n", st.printers)
		help("printerbridge_outbox_pending", "gauge", "Notifications waiting to be sent (including retries).")
		p("printerbridge_outbox_pending %d\n", st.pending)
		help("printerbridge_outbox_due", "gauge", "Pending notifications whose send time has passed.")
		p("printerbridge_outbox_due %d\n", st.overdue)
		help("printerbridge_outbox_oldest_pending_age_seconds", "gauge", "Age of the oldest pending notification (0 when none).")
		age := 0.0
		if !st.oldest.IsZero() {
			age = max(0, now.Sub(st.oldest).Seconds())
		}
		p("printerbridge_outbox_oldest_pending_age_seconds %s\n", promFloat(age))
	}

	if r := a.maint.get(); r != nil {
		help("printerbridge_maintenance_last_run_timestamp_seconds", "gauge", "When data cleanup last ran (Unix seconds).")
		p("printerbridge_maintenance_last_run_timestamp_seconds %d\n", r.At.Unix())
		help("printerbridge_maintenance_last_duration_seconds", "gauge", "Duration of the last data cleanup.")
		p("printerbridge_maintenance_last_duration_seconds %s\n", promFloat(float64(r.DurationMS)/1000))
		help("printerbridge_maintenance_last_deleted", "gauge", "Records deleted by the last data cleanup, by kind.")
		for _, kv := range []struct {
			k string
			v int
		}{{"history", r.History}, {"events", r.Events}, {"jobs", r.Jobs}, {"deliveries", r.Deliveries}, {"sessions", r.Sessions}} {
			p("printerbridge_maintenance_last_deleted{kind=\"%s\"} %d\n", kv.k, kv.v)
		}
		help("printerbridge_maintenance_last_incomplete", "gauge", "1 when the last cleanup stopped early (continues next run).")
		p("printerbridge_maintenance_last_incomplete %d\n", b2i(r.Incomplete))
		help("printerbridge_maintenance_last_error", "gauge", "1 when the last cleanup failed.")
		p("printerbridge_maintenance_last_error %d\n", b2i(r.Error != ""))
	}
}

func writeHisto(p func(string, ...any), name, labels string, h *histogram) {
	sep := ""
	if labels != "" {
		sep = ","
	}
	var cum uint64
	for i, b := range h.bounds {
		cum += h.counts[i]
		p("%s_bucket{%s%sle=\"%s\"} %d\n", name, labels, sep, promFloat(b), cum)
	}
	cum += h.counts[len(h.bounds)]
	p("%s_bucket{%s%sle=\"+Inf\"} %d\n", name, labels, sep, cum)
	lb := ""
	if labels != "" {
		lb = "{" + labels + "}"
	}
	p("%s_sum%s %s\n", name, lb, promFloat(h.sum))
	p("%s_count%s %d\n", name, lb, h.n)
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
