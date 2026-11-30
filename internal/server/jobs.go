package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/discovery"
)

// MaxQueued 限制排队的网络任务数（两条通道合计）。
const MaxQueued = 32

// ErrQueueFull 表示排队任务太多。
var ErrQueueFull = errors.New("排队的任务太多，请稍后再试")

// 网络任务分两条通道，各自依次执行：
//   - main：扫描网段、轮询全部打印机（耗时可能很长）；
//   - express：轮询指定的打印机（如“立即刷新”），不用排在长时间的扫描或全部轮询后面。
//
// 同一台打印机不会被同时读取：全部轮询和指定轮询读取每台打印机前都要先占用它（lockDevice）；
// 扫描时只有地址不在扫描网段内的打印机可以同时轮询，否则等扫描结束（反过来，扫描也等与它重叠的指定轮询结束）。

func isExpress(j Job) bool { return j.Kind == JobPoll && len(j.PrinterIDs) > 0 }

func (a *App) laneFor(j Job) *jobLane {
	if isExpress(j) {
		return &a.express
	}
	return &a.main
}

func (a *App) lanes() []*jobLane { return []*jobLane{&a.main, &a.express} }

// liveJob 返回正在运行的任务的实时状态（调用者持有 a.mu）。
func (l *jobLane) liveJob() (Job, bool) {
	if l.running == nil {
		return Job{}, false
	}
	l.running.mu.Lock()
	defer l.running.mu.Unlock()
	return l.running.job, true
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Enqueue 排入一个网络任务。同一个去重键（如同一网段的扫描）已在排队或运行时，直接返回那个任务。
func (a *App) Enqueue(j Job) (Job, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	queued := 0
	for _, l := range a.lanes() {
		// 已经结束、只是还没从“运行中”清除的任务不算：否则刚结束时再次请求会拿到旧任务，不会重新执行
		if r, ok := l.liveJob(); ok && r.Key == j.Key && (r.State == JobRunning || r.State == JobQueued) {
			return r, nil
		}
		for _, id := range l.queue {
			var q Job
			if err := a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bJobs, id, &q) }); err == nil && q.Key == j.Key {
				return q, nil
			}
		}
		queued += len(l.queue)
	}
	if queued >= MaxQueued {
		return Job{}, ErrQueueFull
	}
	j.ID = newID("job")
	j.State = JobQueued
	j.CreatedAt = a.now()
	if err := a.st.Update(func(tx *bolt.Tx) error { return saveJob(tx, j) }); err != nil {
		return Job{}, err
	}
	l := a.laneFor(j)
	l.queue = append(l.queue, j.ID)
	signal(l.wake)
	return j, nil
}

// CancelJob 取消排队中或正在运行的任务。
func (a *App) CancelJob(id string) error {
	a.mu.Lock()
	for _, l := range a.lanes() {
		if r, ok := l.liveJob(); ok && r.ID == id {
			l.running.cancel()
			a.mu.Unlock()
			return nil
		}
		for i, q := range l.queue {
			if q == id {
				l.queue = append(l.queue[:i], l.queue[i+1:]...)
				a.mu.Unlock()
				a.wakeAll() // 队首变了：另一条通道可能不用再等
				return a.finishJob(id, JobCancelled, "已取消")
			}
		}
	}
	a.mu.Unlock()
	return ErrNotFound
}

func (a *App) wakeAll() {
	for _, l := range a.lanes() {
		signal(l.wake)
	}
}

func (a *App) cancelRunning() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, l := range a.lanes() {
		if l.running != nil {
			l.running.cancel()
		}
	}
}

func (a *App) finishJob(id, state, msg string) error {
	return a.st.Update(func(tx *bolt.Tx) error {
		var j Job
		if err := getJSON(tx, bJobs, id, &j); err != nil {
			return err
		}
		j.State, j.Message, j.FinishedAt = state, msg, a.now()
		return saveJob(tx, j)
	})
}

// GetJob 返回任务；正在运行的任务带有实时进度。
func (a *App) GetJob(id string) (Job, error) {
	a.mu.Lock()
	for _, l := range a.lanes() {
		if j, ok := l.liveJob(); ok && j.ID == id {
			a.mu.Unlock()
			return j, nil
		}
	}
	a.mu.Unlock()
	var j Job
	err := a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bJobs, id, &j) })
	return j, err
}

// runJobs 运行两条任务通道，直到 ctx 结束。
func (a *App) runJobs(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); a.runLane(ctx, &a.express) }()
	a.runLane(ctx, &a.main)
	wg.Wait()
}

func (a *App) runLane(ctx context.Context, l *jobLane) {
	for {
		rj, jctx := a.claimNext(ctx, l)
		if rj == nil {
			select {
			case <-ctx.Done():
				return
			case <-l.wake:
				continue
			}
		}
		a.runOne(ctx, jctx, l, rj)
		if ctx.Err() != nil {
			return
		}
	}
}

// jobReach 描述任务会读取的地址：扫描是网段，指定轮询是那几台打印机的地址。
type jobReach struct {
	target   *ScanTarget // 扫描：开始时读取的网段配置（runScan 按它执行，与检查重叠用的是同一份）
	prefixes []netip.Prefix
	addrs    []netip.Addr
	unknown  bool // 有地址无法预先确定（如用主机名添加的共享队列）
}

// overlaps 判断扫描范围 scan 与指定轮询 poll 是否可能读取同一台设备（无法确定时按重叠处理）。
func overlaps(scan, poll jobReach) bool {
	if poll.unknown || scan.unknown {
		return true
	}
	for _, ad := range poll.addrs {
		for _, p := range scan.prefixes {
			if p.Contains(ad) {
				return true
			}
		}
	}
	return false
}

// reachOf 读取任务会访问的地址。
func reachOf(tx *bolt.Tx, j Job) jobReach {
	var r jobReach
	switch {
	case j.Kind == JobScan:
		var t ScanTarget
		if getJSON(tx, bTargets, j.TargetID, &t) != nil {
			return r // 找不到网段：任务会直接失败，不读取任何设备
		}
		r.target = &t
		ps, err := discovery.ParsePrefixes(t.CIDRs)
		if err != nil {
			return r
		}
		r.prefixes = ps
	case isExpress(j):
		for _, id := range j.PrinterIDs {
			var p PrinterRecord
			if getJSON(tx, bPrinters, id, &p) != nil {
				continue
			}
			ep := endpointOf(&p)
			if ep.Kind != EndpointNetwork && ep.Kind != EndpointIPPQueue {
				continue // 客户端上报的队列不由服务器读取
			}
			if ad := bindAddr(ep); ad.IsValid() {
				r.addrs = append(r.addrs, ad)
			} else {
				r.unknown = true
			}
		}
	}
	return r
}

// blockedBy 判断 l 的下一个任务 j 现在能否开始：扫描和与它重叠的指定轮询不同时运行。
// 全部轮询与指定轮询可以同时运行（逐台占用，见 lockDevice）。调用者持有 a.mu。
func (a *App) blockedBy(l *jobLane, j Job, reach jobReach) bool {
	other := &a.express
	if l == other {
		other = &a.main
	}
	if other.running == nil {
		return false
	}
	oc := other.running.class
	switch {
	case j.Kind == JobScan && oc == "poll_selected":
		return overlaps(reach, other.running.reach)
	case isExpress(j) && oc == "scan":
		return overlaps(other.running.reach, reach)
	}
	return false
}

// scanWaiting 判断 main 通道队首是否有一个更早排队、正在等指定轮询结束的扫描，且与 j 重叠：
// 这时 j 让扫描先运行，连续的指定轮询不会让扫描一直等下去。调用者持有 a.mu。
func (a *App) scanWaiting(j Job, reach jobReach) bool {
	if a.main.running != nil || len(a.main.queue) == 0 {
		return false
	}
	var head Job
	var hr jobReach
	if a.st.View(func(tx *bolt.Tx) error {
		if err := getJSON(tx, bJobs, a.main.queue[0], &head); err != nil {
			return err
		}
		hr = reachOf(tx, head)
		return nil
	}) != nil {
		return false
	}
	return head.Kind == JobScan && head.CreatedAt.Before(j.CreatedAt) && overlaps(hr, reach)
}

// claimNext 在同一把锁内把队首任务转为“运行中”：期间取消和去重都能看到它，
// 不会出现任务既不在队列、也不在运行中的空档。队首需要等另一条通道的任务结束时返回 nil。
func (a *App) claimNext(parent context.Context, l *jobLane) (*runningJob, context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for len(l.queue) > 0 {
		id := l.queue[0]
		var (
			j     Job
			reach jobReach
		)
		if err := a.st.View(func(tx *bolt.Tx) error {
			if err := getJSON(tx, bJobs, id, &j); err != nil {
				return err
			}
			reach = reachOf(tx, j)
			return nil
		}); err != nil {
			l.queue = l.queue[1:]
			continue
		}
		if a.blockedBy(l, j, reach) || (l == &a.express && a.scanWaiting(j, reach)) {
			return nil, nil // 另一条通道的任务结束时会唤醒这里
		}
		l.queue = l.queue[1:]
		ctx, cancel := context.WithCancel(parent)
		rj := &runningJob{job: j, cancel: cancel, class: jobClass(j), reach: reach}
		rj.job.State, rj.job.StartedAt = JobRunning, a.now()
		l.running = rj
		return rj, ctx
	}
	return nil, nil
}

// lockDevice 占用一台打印机，直到调用返回的函数；另一条通道正在读取它时等待。ctx 结束时返回 false。
func (a *App) lockDevice(ctx context.Context, id string) (func(), bool) {
	for {
		a.devMu.Lock()
		busy, ok := a.devBusy[id]
		if !ok {
			done := make(chan struct{})
			a.devBusy[id] = done
			a.devMu.Unlock()
			return func() {
				a.devMu.Lock()
				delete(a.devBusy, id)
				a.devMu.Unlock()
				close(done)
			}, true
		}
		a.devMu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, false
		}
	}
}

// jobClass 是任务在指标中的分类。
func jobClass(j Job) string {
	switch {
	case j.Kind == JobScan:
		return "scan"
	case isExpress(j):
		return "poll_selected"
	case j.Kind == JobPoll:
		return "poll_all"
	}
	return "other"
}

func (a *App) runOne(parent, ctx context.Context, l *jobLane, rj *runningJob) {
	defer rj.cancel()
	j := rj.job
	a.met.jobStarted(jobClass(j), rj.job.StartedAt.Sub(j.CreatedAt))
	a.saveProgress(rj)

	// 每秒保存一次进度；网络回调里不直接写数据库
	stopFlush := make(chan struct{})
	var flushWG sync.WaitGroup
	flushWG.Add(1)
	go func() {
		defer flushWG.Done()
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				a.saveProgress(rj)
			case <-stopFlush:
				return
			}
		}
	}()

	var state, msg string
	started := time.Now()
	switch j.Kind {
	case JobScan:
		state, msg = a.runScan(ctx, rj)
	case JobPoll:
		state, msg = a.runPoll(ctx, rj)
	default:
		state, msg = JobFailed, "未知的任务类型"
	}
	close(stopFlush)
	flushWG.Wait()
	if parent.Err() != nil && state == JobCancelled {
		state, msg = JobInterrupted, "服务停止，任务中断"
	}
	a.met.jobFinished(jobClass(j), time.Since(started))
	if j.Kind == JobPoll {
		a.met.pollDone(state, time.Since(started))
	}
	rj.mu.Lock()
	rj.job.State, rj.job.Message, rj.job.FinishedAt = state, msg, a.now()
	rj.mu.Unlock()
	a.saveProgress(rj)
	a.mu.Lock()
	l.running = nil
	a.mu.Unlock()
	a.wakeAll() // 另一条通道可能在等这个任务结束
	a.log.Info("任务结束", "id", j.ID, "kind", j.Kind, "state", state, "message", msg)
}

func (a *App) saveProgress(rj *runningJob) {
	rj.mu.Lock()
	j := rj.job
	rj.mu.Unlock()
	if err := a.st.Update(func(tx *bolt.Tx) error { return saveJob(tx, j) }); err != nil {
		a.log.Error("保存任务进度失败", "err", err)
	}
}

func (rj *runningJob) update(fn func(*Job)) {
	rj.mu.Lock()
	fn(&rj.job)
	rj.mu.Unlock()
}

// ListJobs 返回最近的任务（新的在前），最多 limit 条；before 不为空时返回这个任务之前（更早）的。
// 按创建时间索引读取，不会读出全部历史任务。
func (a *App) ListJobs(limit int, before, beforeAt string) ([]Job, error) {
	var jobs []Job
	err := a.st.View(func(tx *bolt.Tx) error {
		start, err := pageCursor(before, beforeAt, func(id string) (time.Time, bool) {
			var b Job
			ok := getJSON(tx, bJobs, id, &b) == nil
			return b.CreatedAt, ok
		})
		if err != nil {
			return err
		}
		pageNewest(tx, bJobsTime, start, limit, func(id string) bool {
			var j Job
			if getJSON(tx, bJobs, id, &j) != nil {
				return false
			}
			jobs = append(jobs, j)
			return true
		})
		return nil
	})
	a.mu.Lock()
	for _, l := range a.lanes() {
		if live, ok := l.liveJob(); ok {
			for i := range jobs {
				if jobs[i].ID == live.ID {
					jobs[i] = live
				}
			}
		}
	}
	a.mu.Unlock()
	return jobs, err
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
