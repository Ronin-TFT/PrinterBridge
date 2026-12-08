package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// Collector 读取本机打印队列。complete 表示完整列出了全部队列。
type Collector interface {
	Collect(ctx context.Context) (queues []agentproto.Queue, complete bool, err error)
}

// Runner 是客户端的主循环：定时采集、按序号上报、补传积压。
type Runner struct {
	Store     *Store
	Client    *Client
	Collector Collector
	Log       *slog.Logger
	// Interval 是上报间隔（服务器在注册和 state 接口中给出，不低于 30 秒）
	Interval time.Duration

	st      *State
	seq     *Seq
	start   time.Time
	synced  bool // 本次启动后已按服务器的 last_seq 对账
	nowFunc func() time.Time
}

// ErrReenroll 表示服务器拒绝了密钥（已吊销或无效），需要重新注册。
var ErrReenroll = errors.New("服务器拒绝了客户端密钥（可能已被吊销），需要重新注册：printerbridge agent enroll")

func newBootID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Init 读取状态并开始新的进程周期：上次进程留下的未确认上报全部改为空缺（内容转入补传，年龄未知）。
func (r *Runner) Init() error {
	if r.nowFunc == nil {
		r.nowFunc = time.Now
	}
	if r.Log == nil {
		r.Log = slog.Default()
	}
	r.start = time.Now()
	st, err := r.Store.LoadState(r.Client.AgentID)
	if err != nil {
		return err
	}
	if st.AuthFailed {
		return ErrReenroll
	}
	r.st = st
	r.seq = &Seq{St: st, BootID: newBootID(), Interval: r.interval(), Now: r.nowFunc,
		Mono: func() int64 { return time.Since(r.start).Milliseconds() }}
	r.seq.Coalesce()
	r.seq.PruneHistory()
	return r.Store.SaveState(st)
}

func (r *Runner) interval() time.Duration {
	if r.Interval < agentproto.MinInterval {
		return agentproto.DefaultInterval
	}
	return r.Interval
}

// Run 一直运行到 ctx 取消，或服务器拒绝密钥（返回 ErrReenroll）。
func (r *Runner) Run(ctx context.Context) error {
	if r.st == nil {
		if err := r.Init(); err != nil {
			return err
		}
	}
	for {
		if err := r.Tick(ctx); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(jitter(r.interval())):
		}
	}
}

// jitter 在间隔上加减最多 10%，避免大量客户端同时上报。
func jitter(d time.Duration) time.Duration {
	n, err := rand.Int(rand.Reader, big.NewInt(int64(d/5)+1))
	if err != nil {
		return d
	}
	return d - d/10 + time.Duration(n.Int64())
}

// Tick 完成一个周期：采集一次、写盘、发送待发送项、补传积压。网络错误只记录，下个周期重试。
func (r *Runner) Tick(ctx context.Context) error {
	if r.st == nil {
		if err := r.Init(); err != nil {
			return err
		}
	}
	// 启动后先按服务器的 last_seq 对账，再分配新序号（本地状态丢失时不会用到已被占用的序号）
	syncErr := r.sync(ctx)
	r.collect(ctx)
	// 每个周期都整理积压（与能否连上服务器无关）：旧上报改为空缺并合并，补传内容限制在 1 小时、1 MB 内
	r.seq.Coalesce()
	r.seq.PruneHistory()
	if err := r.Store.SaveState(r.st); err != nil {
		// 序号必须先写盘才能发送
		return err
	}
	err := syncErr
	if err == nil {
		err = r.flush(ctx)
	}
	if err == nil {
		err = r.uploadHistory(ctx)
	}
	if IsAuth(err) {
		r.st.AuthFailed = true
		_ = r.Store.SaveState(r.st)
		r.Log.Error("需要重新注册：服务器拒绝了客户端密钥")
		return ErrReenroll
	}
	if err != nil && ctx.Err() == nil {
		r.Log.Warn("上报未完成，下个周期重试", "err", err)
	}
	return nil
}

// collect 采集一次并分配序号。采集失败时不产生上报（服务器会按超时判断队列无法连接）。
func (r *Runner) collect(ctx context.Context) {
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	qs, complete, err := r.Collector.Collect(cctx)
	if err != nil {
		r.Log.Warn("读取本机打印队列失败", "err", err)
		return
	}
	mono := r.seq.Mono()
	now := r.nowFunc().UTC()
	for i := range qs {
		qs[i].CapturedMonoMS, qs[i].ObservedAt = mono, now
	}
	if qs == nil {
		qs = []agentproto.Queue{}
	}
	c := agentproto.Content{InventoryComplete: complete, CapturedMonoMS: mono, Queues: qs}
	if fitContent(&c) {
		r.Log.Warn("本机队列信息超过上报大小上限，已省略部分内容")
	}
	r.seq.NewReport(c)
}

// save 写盘；失败时停止本轮发送（未写盘的状态不能发送）。
func (r *Runner) save() error { return r.Store.SaveState(r.st) }

// sync 在本次启动后第一次发送前，按服务器记录的 last_seq 对账（成功一次即可）。
func (r *Runner) sync(ctx context.Context) error {
	if r.synced {
		return nil
	}
	s, err := r.Client.State(ctx)
	if err != nil {
		return err
	}
	if s.IntervalS > 0 {
		r.Interval = time.Duration(s.IntervalS) * time.Second
		r.seq.Interval = r.interval()
	}
	r.seq.Reconcile(s.LastSeq + 1)
	r.synced = true
	return r.save()
}

// flush 依次发送待发送项（空缺和上报），直到全部确认，或遇到网络错误、限流。
func (r *Runner) flush(ctx context.Context) error {
	if err := r.sync(ctx); err != nil {
		return err
	}
	for guard := 0; guard < 1000 && len(r.st.Pending) > 0; guard++ {
		// 发送前整理：积压的旧上报改为空缺，实时数据不排在积压后面
		r.seq.Coalesce()
		if err := r.save(); err != nil {
			return err
		}
		if len(r.st.Pending) == 0 {
			break
		}
		it := r.st.Pending[0]
		var err error
		switch it.Kind {
		case KindGap:
			_, err = r.Client.Gap(ctx, agentproto.Gap{From: it.From, To: it.To})
		case KindReport:
			err = r.sendReport(ctx, it.Content)
		}
		var ae *APIError
		switch {
		case err == nil:
			r.seq.Acked()
		case errors.As(err, &ae) && ae.Status == http.StatusConflict:
			if ae.Code == agentproto.CodeConflict {
				r.Log.Warn("这个序号已用其他内容提交，内容改为补传历史", "seq", it.From)
			}
			r.seq.Reconcile(ae.Expected)
		case errors.As(err, &ae) && permanent(ae) && it.Kind == KindReport:
			// 内容被服务器拒绝（不应出现）：不能一直卡住序号，改为空缺
			r.Log.Error("服务器拒绝了上报内容，改为空缺", "seq", it.From, "err", err)
			r.st.Pending[0] = Item{Kind: KindGap, From: it.From, To: it.To}
		default:
			return err
		}
		if err := r.save(); err != nil {
			return err
		}
	}
	return nil
}

// sendReport 取得新的 nonce 并发送上报；每次发送都按原始采集时间重新计算年龄（同一进程内）。
func (r *Runner) sendReport(ctx context.Context, c *agentproto.Content) error {
	nonce, err := r.Client.Nonce(ctx)
	if err != nil {
		return err
	}
	rep := &agentproto.Report{Content: *c, Nonce: nonce}
	if age, ok := r.seq.ageMS(c, c.CapturedMonoMS); ok {
		rep.InventoryAgeMS = &age
		rep.AgeMS = map[string]int64{}
		for _, q := range c.Queues {
			if a, ok := r.seq.ageMS(c, q.CapturedMonoMS); ok {
				rep.AgeMS[q.Key] = a
			}
		}
	}
	ack, err := r.Client.Report(ctx, rep)
	if err == nil && ack.Ignored > 0 {
		r.Log.Warn("服务器上这个客户端的队列数已达上限，部分新队列没有加入", "ignored", ack.Ignored)
	}
	return err
}

// permanent 判断请求内容本身被拒绝（重发也不会成功）：400 或 413。
func permanent(ae *APIError) bool {
	return ae.Status == http.StatusBadRequest || ae.Status == http.StatusRequestEntityTooLarge
}

// reportBudget 是内容序列化后的上限，给 nonce、年龄等字段和余量留出空间。
const reportBudget = agentproto.MaxReportBytes - 4<<10

// fitContent 让上报（连同按最长计算的 nonce 和年龄）不超过请求大小上限：依次省略 IEEE 1284 ID、
// 与故障无关的状态原因、耗材（标记耗材不完整），最后省略队列（标记清单不完整）。返回是否省略了内容。
func fitContent(c *agentproto.Content) bool {
	size := func() int {
		rep := agentproto.Report{Content: *c, Nonce: strings.Repeat("x", 64), AgeMS: map[string]int64{}}
		age := int64(math.MaxInt64)
		rep.InventoryAgeMS = &age
		for _, q := range c.Queues {
			rep.AgeMS[q.Key] = age
		}
		b, _ := json.Marshal(rep)
		return len(b)
	}
	if size() <= reportBudget {
		return false
	}
	steps := []func(q *agentproto.Queue){
		func(q *agentproto.Queue) { q.IEEE1284ID = "" },
		// 只保留和设备故障有关的原因（服务器靠它们判断卡纸、缺纸等是否已解除），其余省略
		func(q *agentproto.Queue) {
			q.Reasons = slices.DeleteFunc(q.Reasons, func(r string) bool {
				return model.FaultFromReason(r) == "" && r != agentproto.ReasonsIncomplete
			})
		},
		func(q *agentproto.Queue) { q.Supplies, q.SuppliesComplete = nil, false },
	}
	for _, step := range steps {
		for i := range c.Queues {
			step(&c.Queues[i])
		}
		if size() <= reportBudget {
			return true
		}
	}
	c.InventoryComplete = false
	for len(c.Queues) > 0 && size() > reportBudget {
		c.Queues = c.Queues[:len(c.Queues)-1]
	}
	return true
}

// uploadHistory 补传积压的内容（按原序号幂等，确认后删除；超过 1 小时的丢弃）。
func (r *Runner) uploadHistory(ctx context.Context) error {
	r.seq.PruneHistory()
	for len(r.st.History) > 0 {
		c := r.st.History[0]
		h := &agentproto.History{Seq: c.Seq, BootID: c.BootID, Queues: c.Queues}
		if c.BootID == r.seq.BootID {
			h.AgeMS = map[string]int64{}
			for _, q := range c.Queues {
				if a, ok := r.seq.ageMS(&c, q.CapturedMonoMS); ok {
					h.AgeMS[q.Key] = a
				}
			}
		}
		_, err := r.Client.History(ctx, h)
		var ae *APIError
		switch {
		case err == nil:
		case errors.As(err, &ae) && permanent(ae):
			r.Log.Warn("服务器拒绝了补传内容，丢弃", "seq", c.Seq, "err", err)
		default:
			return err
		}
		r.st.History = r.st.History[1:]
		if err := r.save(); err != nil {
			return err
		}
	}
	return nil
}

// Snapshot 返回当前状态的摘要（agent status 命令使用）。
func Summary(st *State) (pendingReports, pendingGaps, history int) {
	for _, it := range st.Pending {
		if it.Kind == KindReport {
			pendingReports++
		} else {
			pendingGaps++
		}
	}
	return pendingReports, pendingGaps, len(st.History)
}
