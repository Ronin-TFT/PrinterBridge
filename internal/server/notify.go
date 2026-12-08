package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
)

// 重试间隔：10 秒、1 分钟，之后每 5 分钟一次；24 小时后放弃。
// 同一渠道的通知按顺序发送，后面的都等最早的一条：间隔不能太长，否则接收方恢复后还要等很久
// （只有每个渠道最早的一条在重试，请求量很小）。
var retryDelays = []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute}

// retryDelay 返回第 attempts 次失败后的重试间隔，加上 ±10% 的随机抖动：
// 多个通知同时失败（如接收方短暂故障）时，重试不会在同一时刻一起涌向接收方。
func retryDelay(attempts int) time.Duration {
	d := retryDelays[min(max(attempts, 1)-1, len(retryDelays)-1)]
	return d + time.Duration(rand.Int64N(int64(d)/5+1)) - d/10
}

const deliveryExpiry = 24 * time.Hour

// sendError 是一次发送失败；Retry 为 false 表示配置错误等无需重试的失败。
type sendError struct {
	msg   string
	Retry bool
	After time.Duration
}

func (e *sendError) Error() string { return e.msg }

// newWebhookClient 创建发送通知用的 HTTP 客户端：10 秒超时、不跟随重定向、不走代理、
// 拒绝连接链路本地地址（如云主机元数据服务 169.254.169.254）。
//
// rule 不为空时（发送策略要求检查实际连接的地址），每次连接都检查，并且不复用连接：
// 共用的连接池里可能有群机器人或其他请求建立的、没有经过这个检查的连接。
func newWebhookClient(rule dialRule) *http.Client {
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		var allowedTried atomic.Bool // 有符合策略的地址尝试过连接（多个地址可能并发尝试）
		d := &net.Dialer{Timeout: 5 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
				return fmt.Errorf("不允许连接到地址 %s", host)
			}
			if ad, ok := netip.AddrFromSlice(ip); len(rule) > 0 && (!ok || !rule.allows(ad)) {
				return fmt.Errorf("%w：不允许连接到地址 %s", errEgress, host)
			}
			allowedTried.Store(true)
			return nil
		}}
		c, err := d.DialContext(ctx, network, addr)
		return c, dialError(err, allowedTried.Load())
	}
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           dial,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		MaxIdleConns:          8,
		IdleConnTimeout:       30 * time.Second,
		DisableKeepAlives:     len(rule) > 0,
	}
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("通知地址返回了重定向，已拒绝")
		},
	}
}

// dialError 整理连接错误：域名解析出多个地址时，net.Dialer 只返回第一个错误。只要有符合策略的地址
// 尝试过连接，失败就按普通的网络错误处理（可以重试）；所有地址都不符合策略时才是策略错误（不重试）。
func dialError(err error, allowedTried bool) error {
	if err != nil && allowedTried && errors.Is(err, errEgress) {
		return fmt.Errorf("连接失败（部分地址不符合发送策略，其余地址连接失败）：%s", err.Error())
	}
	return err
}

// ValidateWebhookURL 检查通知地址。
func ValidateWebhookURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("通知地址应以 http:// 或 https:// 开头")
	}
	if u.User != nil {
		return nil, fmt.Errorf("通知地址中不要包含用户名和密码")
	}
	return u, nil
}

// WebhookPayload 是通用 Webhook 的请求体（schema_version 1）。
type WebhookPayload struct {
	SchemaVersion int       `json:"schema_version"`
	EventID       string    `json:"event_id"`
	EpisodeID     string    `json:"episode_id,omitempty"`
	State         string    `json:"state"` // firing / reminder / recovered / test
	OccurredAt    time.Time `json:"occurred_at"`
	Printer       struct {
		ID   string `json:"id,omitempty"`
		IP   string `json:"ip,omitempty"`
		Name string `json:"name,omitempty"`
	} `json:"printer"`
	Rule struct {
		ID   string `json:"id,omitempty"`
		Kind string `json:"kind,omitempty"`
	} `json:"rule"`
	Subject *struct {
		SupplyID string `json:"supply_id"`
		Name     string `json:"name"`
		Percent  int    `json:"percent"`
	} `json:"subject,omitempty"`
	Message string `json:"message"`
}

func payloadFor(ev AlertEvent) WebhookPayload {
	p := WebhookPayload{SchemaVersion: 1, EventID: ev.ID, EpisodeID: ev.EpisodeID, State: ev.Kind,
		OccurredAt: ev.At.UTC(), Message: ev.Message}
	p.Printer.ID, p.Printer.IP, p.Printer.Name = ev.PrinterID, ev.PrinterIP, ev.PrinterName
	p.Rule.ID, p.Rule.Kind = ev.RuleID, ev.RuleKind
	if ev.Subject != "" {
		p.Subject = &struct {
			SupplyID string `json:"supply_id"`
			Name     string `json:"name"`
			Percent  int    `json:"percent"`
		}{ev.Subject, ev.SubjectName, ev.Value}
	}
	return p
}

// Sign 计算签名：HMAC-SHA256(secret, timestamp + "." + body)，十六进制。
// 接收方可校验签名、拒绝时间戳过旧的请求，并按 event_id 去重。
func Sign(secret, ts string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts + "."))
	m.Write(body)
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

// sendChannel 按渠道类型发送一条通知。
func (a *App) sendChannel(ctx context.Context, ch Channel, p WebhookPayload) error {
	raw, err := a.sec.Open(ch.URLEnc, "channel/"+ch.ID+"/url")
	if err != nil {
		return &sendError{msg: "读取通知地址失败：" + err.Error()}
	}
	secret, err := a.sec.Open(ch.SecretEn, "channel/"+ch.ID+"/secret")
	if err != nil {
		return &sendError{msg: "读取签名密钥失败：" + err.Error()}
	}
	switch {
	case ch.Kind == ChannelWebhook || ch.Kind == "":
		// 发送策略：每次发送时按当前策略检查（策略可能在添加渠道之后改过）
		pol, err := a.egress()
		if err != nil {
			return &sendError{msg: "读取发送策略失败：" + err.Error(), Retry: true}
		}
		u, err := url.Parse(raw)
		if err != nil {
			return &sendError{msg: "通知地址无效"}
		}
		need, err := pol.check(u)
		if err != nil {
			return &sendError{msg: err.Error()}
		}
		return a.sendWebhook(ctx, raw, secret, p, need)
	case isIM(ch.Kind):
		return a.sendIM(ctx, ch, raw, secret, p)
	}
	return &sendError{msg: "不支持的渠道类型 " + ch.Kind}
}

// sendWebhook 发送一条通用 Webhook 通知。
// need 是发送策略要求的连接时检查（为空时用共用的客户端）。
func (a *App) sendWebhook(ctx context.Context, raw, secret string, p WebhookPayload, need dialRule) error {
	body, _ := json.Marshal(p)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, raw, bytes.NewReader(body))
	if err != nil {
		return &sendError{msg: "通知地址无效"}
	}
	ts := strconv.FormatInt(a.now().Unix(), 10)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", "PrinterBridge")
	req.Header.Set("X-PrinterBridge-Event-ID", p.EventID)
	req.Header.Set("X-PrinterBridge-Timestamp", ts)
	if secret != "" {
		req.Header.Set("X-PrinterBridge-Signature", Sign(secret, ts, body))
	}
	hc := a.webhook
	if len(need) > 0 {
		hc = newWebhookClient(need)
		defer hc.CloseIdleConnections()
	}
	resp, err := hc.Do(req)
	if err != nil {
		// 不把完整地址（可能含密钥）写进错误信息
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		// 连接的地址不符合发送策略：配置问题，重试也不会成功
		return &sendError{msg: "发送失败：" + err.Error(), Retry: !errors.Is(err, errEgress)}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == 429 || resp.StatusCode == 408 || resp.StatusCode >= 500:
		e := &sendError{msg: fmt.Sprintf("对方返回 HTTP %d", resp.StatusCode), Retry: true}
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
			e.After = min(time.Duration(s)*time.Second, time.Hour)
		}
		return e
	default:
		return &sendError{msg: fmt.Sprintf("对方返回 HTTP %d（请检查地址和签名配置）", resp.StatusCode)}
	}
}

// TestChannel 立即发送一条测试通知，返回结果（不经过发件箱）。
func (a *App) TestChannel(ctx context.Context, id string) error {
	var ch Channel
	if err := a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bChannels, id, &ch) }); err != nil {
		return err
	}
	now := a.now()
	p := WebhookPayload{SchemaVersion: 1, EventID: newID("evt"), State: EventTest, OccurredAt: now.UTC(),
		Message: "这是一条来自 PrinterBridge 的测试通知。"}
	if isIM(ch.Kind) && !a.imReserve(ch.ID) {
		return &sendError{msg: "这个群机器人刚刚发送过消息，请过几秒再试（群机器人有发送频率限制）"}
	}
	err := a.sendChannel(ctx, ch, p)
	a.recordTest(id, ch.Revision, a.now(), err) // 按发送完成的时间记录
	return err
}

// noteOutcome 在渠道上记下一次发送（测试或真实通知）的结果和完成时间，用于设置检查。
// rev 是发送时渠道的 Revision：之后渠道被修改或删除时不记录（发送用的是旧的配置）。不改变 Revision。
// 并发的发送可能晚提交：时间只往后更新，较早完成的结果不覆盖较晚的。
func noteOutcome(tx *bolt.Tx, id string, rev uint64, at time.Time, sendErr error, test bool) error {
	var ch Channel
	if getJSON(tx, bChannels, id, &ch) != nil || ch.Revision != rev {
		return nil
	}
	changed := false
	if sendErr == nil && at.After(ch.LastOKAt) {
		ch.LastOKAt, changed = at, true
	} else if sendErr != nil && at.After(ch.LastFailAt) {
		ch.LastFailAt, changed = at, true
	}
	if test && at.After(ch.LastTestAt) {
		changed = true
		ch.LastTestAt, ch.LastTestOK, ch.LastTestErr, ch.LastTestRev = at, sendErr == nil, "", rev
		if sendErr != nil {
			ch.LastTestErr = truncate(sendErr.Error(), 300)
		}
	}
	if !changed {
		return nil
	}
	return putJSON(tx, bChannels, id, ch)
}

// recordTest 记下测试结果。
func (a *App) recordTest(id string, rev uint64, at time.Time, sendErr error) {
	err := a.st.Update(func(tx *bolt.Tx) error { return noteOutcome(tx, id, rev, at, sendErr, true) })
	if err != nil {
		a.log.Warn("保存测试结果失败", "channel", id, "err", err)
	}
}

// imReserve 检查群机器人距上次发送是否已满 imMinGap；满了就记下这次发送并返回 true。
func (a *App) imReserve(id string) bool {
	a.imMu.Lock()
	defer a.imMu.Unlock()
	now := a.now()
	if last, ok := a.imLast[id]; ok && now.Sub(last) < imMinGap && now.Sub(last) >= 0 {
		return false
	}
	if a.imLast == nil {
		a.imLast = map[string]time.Time{}
	}
	a.imLast[id] = now
	return true
}

// imNextAt 返回群机器人下一次可以发送的时间（不早于现在）。
func (a *App) imNextAt(id string) time.Time {
	a.imMu.Lock()
	defer a.imMu.Unlock()
	now := a.now()
	if last, ok := a.imLast[id]; ok && last.Add(imMinGap).After(now) {
		return last.Add(imMinGap)
	}
	return now
}

func (a *App) kickDispatcher() {
	select {
	case a.notify <- struct{}{}:
	default:
	}
}

// runDispatcher 发送发件箱中到期的通知。发送失败不影响轮询。
func (a *App) runDispatcher(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		a.dispatchDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.notify:
		}
	}
}

// dispatchBatch 是每轮最多发送的通知数（其余的下一轮继续，避免一轮占用太久）；每个渠道每轮最多
// dispatchPerChannel 条，积压很多的渠道不会占满整轮的名额。每轮最多检查 dispatchScan 条到期的通知。
const (
	dispatchBatch      = 200
	dispatchPerChannel = 20
	dispatchScan       = 5000
)

// imHeadRecheck：群机器人的队首在等待重试时，排在后面的通知最多隔这么久重新检查一次。
const imHeadRecheck = time.Minute

func (a *App) dispatchDue(ctx context.Context) {
	a.met.beat("dispatcher")
	now := a.now()
	var due []Delivery
	suppressed := map[string]string{} // 本轮不发送、但已不该再发送的通知（如等待重试时进入维护时段）
	_ = a.st.View(func(tx *bolt.Tx) error {
		// 只读待发送索引：工作量与待发通知数成正比，与历史记录多少无关
		var err error
		if due, err = dueFair(tx, now, dispatchBatch, dispatchPerChannel, dispatchScan); err != nil {
			return err
		}
		maint, _ := loadMaint(tx)
		if !slices.ContainsFunc(maint, func(w MaintWindow) bool { return w.ActiveAt(now) }) {
			return nil
		}
		// 维护时段正在生效：全部待发送的通知都检查一遍（包括未到期的、本轮被推迟或排不上的）
		all, err := pendingDeliveries(tx, time.Time{}, 0)
		if err != nil {
			return err
		}
		for _, d := range all {
			var ev AlertEvent
			if findEvent(tx, d.EventID, &ev) != nil {
				continue
			}
			if r := suppressReasonIn(tx, ev, now, maint); r != "" {
				suppressed[d.ID] = r
			}
		}
		return nil
	})
	if len(suppressed) > 0 {
		_ = a.st.Update(func(tx *bolt.Tx) error {
			for id, reason := range suppressed {
				var cur Delivery
				if getJSON(tx, bOutbox, id, &cur) != nil || cur.State != DeliveryPending {
					continue
				}
				cur.State, cur.LastError = DeliveryCancelled, reason
				if err := markUnsent(tx, cur); err != nil {
					return err
				}
				if err := saveDelivery(tx, cur); err != nil {
					return err
				}
			}
			return nil
		})
	}
	due = slices.DeleteFunc(due, func(d Delivery) bool { return suppressed[d.ID] != "" })
	// 按创建时间发送，保证同一告警的“告警”先于“恢复”
	sort.Slice(due, func(i, j int) bool { return due[i].CreatedAt.Before(due[j].CreatedAt) })
	due = a.orderByChannel(due)
	a.deliverByChannel(ctx, due)
}

// 发送时按渠道分组：最多 dispatchWorkers 个渠道同时发送，一个渠道响应慢不会耽误其他渠道；
// 同一渠道内仍按创建顺序逐条发送。每个渠道每轮最多发送 channelRoundBudget，剩下的下一轮继续。
const (
	dispatchWorkers    = 4
	channelRoundBudget = 30 * time.Second
)

// deliverByChannel 按渠道分组并发发送 due（已按创建时间排序），全部发送完才返回。
func (a *App) deliverByChannel(ctx context.Context, due []Delivery) {
	var order []string
	groups := map[string][]Delivery{}
	for _, d := range due {
		if _, ok := groups[d.ChannelID]; !ok {
			order = append(order, d.ChannelID)
		}
		groups[d.ChannelID] = append(groups[d.ChannelID], d)
	}
	work := make(chan []Delivery)
	var wg sync.WaitGroup
	for range min(dispatchWorkers, len(order)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for g := range work {
				a.deliverChannel(ctx, g)
			}
		}()
	}
	for _, id := range order {
		work <- groups[id]
	}
	close(work)
	wg.Wait()
}

// deliverChannel 依次发送同一渠道的通知。某条因网络等原因需要重试时，这个渠道本轮剩下的通知
// 一起推迟到同一时间（不计入发送次数），不会在一个连不上的渠道上逐条等待超时，也不会占满下一轮的名额。
func (a *App) deliverChannel(ctx context.Context, ds []Delivery) {
	start := time.Now()
	for i, d := range ds {
		if ctx.Err() != nil || time.Since(start) > channelRoundBudget {
			return
		}
		retryAt := a.deliver(ctx, d)
		a.met.beat("dispatcher")
		if !retryAt.IsZero() && i+1 < len(ds) {
			a.deferDeliveries(ds[i+1:], retryAt)
			return
		}
	}
}

// deferDeliveries 把仍在等待发送、且 NextAt 早于 next 的通知推迟到 next。
func (a *App) deferDeliveries(ds []Delivery, next time.Time) {
	_ = a.st.Update(func(tx *bolt.Tx) error {
		for _, d := range ds {
			var cur Delivery
			if getJSON(tx, bOutbox, d.ID, &cur) != nil || cur.State != DeliveryPending || !cur.NextAt.Before(next) {
				continue
			}
			cur.NextAt = next
			if err := saveDelivery(tx, cur); err != nil {
				return err
			}
		}
		return nil
	})
}

// orderByChannel 保证同一个渠道的通知严格按创建顺序发送（先“告警”后“恢复”，被推迟或等待重试的旧通知
// 不会被新通知超过）：渠道最早创建的待发送通知（队首）不在本轮时，这个渠道本轮的其余通知一起推迟，
// 等队首可以发送（最多等 imHeadRecheck 就重新检查一次，队首被取消或发出后后面的不会被多耽误）。
// 群机器人还有发送频率限制：每轮最多发一条，其余到期的按发送间隔依次推迟（一个事务写完），
// 让出本轮名额给其他渠道，也不会每轮反复读到同一批发不出去的通知。返回本轮要发送的通知。
func (a *App) orderByChannel(due []Delivery) []Delivery {
	kinds := map[string]string{}
	head := map[string]Delivery{} // 每个渠道最早创建的待发送通知（不论是否到期）
	_ = a.st.View(func(tx *bolt.Tx) error {
		for _, d := range due {
			if _, ok := kinds[d.ChannelID]; ok {
				continue
			}
			var ch Channel
			if getJSON(tx, bChannels, d.ChannelID, &ch) == nil {
				kinds[d.ChannelID] = ch.Kind
			} else {
				kinds[d.ChannelID] = ""
			}
			if h, ok := channelHead(tx, d.ChannelID); ok {
				head[d.ChannelID] = h
			}
		}
		return nil
	})
	if len(head) == 0 {
		return due
	}
	now := a.now()
	inBatch := map[string]bool{}
	for _, d := range due {
		inBatch[d.ID] = true
	}
	out := due[:0:0]
	later := map[string]time.Time{} // 推迟的通知 ID → 新的 NextAt
	slot := map[string]int{}
	for _, d := range due {
		h, ok := head[d.ChannelID]
		im := isIM(kinds[d.ChannelID])
		if !ok || d.ID == h.ID || (!im && inBatch[h.ID]) {
			// 队首本身；或 Webhook 的队首也在本轮（按创建时间排在前面，失败时其余的会一起推迟）
			out = append(out, d)
			continue
		}
		// 排在队首之后：等队首可发送（群机器人还要等发送间隔已满）。队首等待重试的时间可能很长，
		// 最多等 imHeadRecheck 就重新检查一次
		base := now
		if im {
			base = a.imNextAt(d.ChannelID)
		}
		if h.NextAt.After(base) {
			limit := now.Add(imHeadRecheck)
			if limit.Before(base) {
				limit = base
			}
			base = h.NextAt
			if base.After(limit) {
				base = limit
			}
		}
		if im {
			slot[d.ChannelID]++
			base = base.Add(time.Duration(slot[d.ChannelID]) * imMinGap)
		} else if !base.After(now) {
			base = now.Add(time.Second) // 队首马上到期：下一轮和它一起发送
		}
		later[d.ID] = base
	}
	if len(later) > 0 {
		_ = a.st.Update(func(tx *bolt.Tx) error {
			for id, next := range later {
				var cur Delivery
				if getJSON(tx, bOutbox, id, &cur) != nil || cur.State != DeliveryPending || !cur.NextAt.Before(next) {
					continue
				}
				cur.NextAt = next
				if err := saveDelivery(tx, cur); err != nil {
					return err
				}
			}
			return nil
		})
	}
	return out
}

// deliver 发送一条通知并保存结果。发送失败、安排了重试时返回重试时间，否则返回零值。
func (a *App) deliver(ctx context.Context, d Delivery) (retryAt time.Time) {
	var (
		ch       Channel
		ev       AlertEvent
		suppress string // 非空：不再发送的原因
		behind   bool   // 同一渠道还有更早创建、尚未发出的通知
		batch    []batchItem
	)
	err := a.st.View(func(tx *bolt.Tx) error {
		// 发送前再确认一次状态（可能已被“恢复”、确认、暂停或维护时段取消）
		if err := getJSON(tx, bOutbox, d.ID, &d); err != nil {
			return err
		}
		if h, ok := channelHead(tx, d.ChannelID); ok && h.ID != d.ID {
			behind = true
			return nil
		}
		if err := getJSON(tx, bChannels, d.ChannelID, &ch); err != nil {
			return err
		}
		if err := findEvent(tx, d.EventID, &ev); err != nil {
			return err
		}
		suppress = suppressReason(tx, ev, a.now())
		if suppress == "" && ch.Enabled && isIM(ch.Kind) {
			batch = offlineBatch(tx, d, ev, a.now())
		}
		return nil
	})
	if d.State != DeliveryPending {
		return
	}
	if err == nil && behind {
		// 不是渠道最早的待发送通知（本轮没有选中更早的那条）：稍后再发，让更早的先发出
		a.deferDeliveries([]Delivery{d}, a.now().Add(2*time.Second))
		return
	}
	if err == nil && suppress != "" {
		_ = a.st.Update(func(tx *bolt.Tx) error {
			var cur Delivery
			if err := getJSON(tx, bOutbox, d.ID, &cur); err != nil || cur.State != DeliveryPending {
				return nil
			}
			cur.State, cur.LastError = DeliveryCancelled, suppress
			if err := markUnsent(tx, cur); err != nil {
				return err
			}
			return saveDelivery(tx, cur)
		})
		return
	}
	if err == nil && ch.Enabled && isIM(ch.Kind) {
		// 群机器人有频率限制：同一个机器人发送间隔不少于 imMinGap。没到时间的把 NextAt 推迟到下一个可发送的时刻，
		// 让出本轮的名额，避免同一个机器人积压的通知挡住其他渠道
		if !a.imReserve(ch.ID) {
			next := a.imNextAt(ch.ID)
			_ = a.st.Update(func(tx *bolt.Tx) error {
				var cur Delivery
				if err := getJSON(tx, bOutbox, d.ID, &cur); err != nil || cur.State != DeliveryPending || !cur.NextAt.Before(next) {
					return nil
				}
				cur.NextAt = next
				return saveDelivery(tx, cur)
			})
			return
		}
	}
	var sendErr error
	gaveUp := false      // 放弃发送（之后这个渠道也不发恢复通知）
	attempted := false   // 真的向渠道发送了（不是因为过期、已删除、已停用而放弃）
	sendStart := a.now() // 发送途中被取消的通知：恢复事件在这之后创建
	expired := a.now().Sub(d.CreatedAt) > deliveryExpiry
	switch {
	case expired:
		// 停机或积压超过 24 小时：不再发送过时的通知
		sendErr = &sendError{msg: "超过 24 小时未能发送，已放弃"}
	case err != nil:
		sendErr = &sendError{msg: "通知渠道或事件已被删除"}
	case !ch.Enabled:
		sendErr = &sendError{msg: "通知渠道已停用"}
	default:
		sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		p := payloadFor(ev)
		if len(batch) > 0 {
			p.Message = batchMessage(ev, batch)
		}
		sendErr = a.sendChannel(sctx, ch, p)
		cancel()
		if ctx.Err() != nil {
			return // 停机中，下次启动再发
		}
		attempted = true
	}
	now := a.now()
	d.Attempts++
	kind := ch.Kind
	if kind == "" {
		kind = "unknown"
	}
	if sendErr == nil {
		d.State, d.SentAt, d.LastError = DeliverySent, now, ""
		a.met.delivered(kind, "sent")
	} else {
		d.LastError = collector.SanitizeError(sendErr.Error())
		var se *sendError
		retry := errors.As(sendErr, &se) && se.Retry
		next := now.Add(retryDelay(d.Attempts))
		if se != nil && se.After > 0 {
			next = now.Add(se.After)
		}
		if !retry || next.Sub(d.CreatedAt) > deliveryExpiry {
			d.State = DeliveryFailed
			gaveUp = true
			a.met.delivered(kind, "failed")
		} else {
			d.NextAt = next
			retryAt = next
			a.met.delivered(kind, "retry")
		}
		a.log.Warn("通知发送失败", "channel", ch.Name, "attempt", d.Attempts, "err", d.LastError)
	}
	_ = a.st.Update(func(tx *bolt.Tx) error {
		if attempted {
			if err := noteOutcome(tx, ch.ID, ch.Revision, now, sendErr, false); err != nil {
				return err
			}
		}
		if sendErr == nil {
			// 合并发送的其他通知一并标记为已发出（无论这条本身此间是否被取消：文字已经发出去了）
			for _, b := range batch {
				var o Delivery
				if getJSON(tx, bOutbox, b.id, &o) != nil || (o.State != DeliveryPending && o.State != DeliveryCancelled) {
					continue
				}
				wasCancelled := o.State == DeliveryCancelled
				o.Attempts++
				o.State, o.SentAt, o.LastError = DeliverySent, now, ""
				if err := saveDelivery(tx, o); err != nil {
					return err
				}
				if wasCancelled {
					if err := restoreRecovery(tx, o, sendStart, now); err != nil {
						return err
					}
				}
				if err := markReached(tx, o); err != nil {
					return err
				}
			}
			if err := markReached(tx, d); err != nil {
				return err
			}
		}
		var cur Delivery
		if err := getJSON(tx, bOutbox, d.ID, &cur); err != nil {
			retryAt = time.Time{}
			return nil
		}
		if cur.State != DeliveryPending {
			retryAt = time.Time{}
			if sendErr == nil && cur.State == DeliveryCancelled {
				// 发送途中被取消（如告警恰好恢复），但消息其实已经发出：按已发出记录，并补上恢复通知
				if err := saveDelivery(tx, d); err != nil {
					return err
				}
				return restoreRecovery(tx, d, sendStart, now)
			}
			return nil
		}
		if gaveUp {
			if err := markUnsent(tx, d); err != nil {
				return err
			}
		}
		return saveDelivery(tx, d)
	})
	return retryAt
}

// 大面积离线（如交换机或服务器自己的网络故障）时，群机器人每 3 秒只能发一条，几百台打印机的
// 离线和恢复要发很久。同一渠道排在最前面的离线告警或恢复通知，连同紧随其后、同一类型的
// 最多 batchMax 条合并成一条消息。Webhook 不合并（接收方按事件处理）。
const (
	batchMin = 3  // 后面至少有这么多条同类通知才合并
	batchMax = 30 // 一条消息最多合并的通知数（群消息最长 imMaxText 字）
)

// batchTitleRoom 是群消息标题（如“【打印机告警·提醒】”）预留的字节数（imMaxText 按字节计）。
const batchTitleRoom = 40

type batchItem struct {
	id   string
	name string
	ip   string
}

// offlineBatch 返回可以和 d 合并发送的其他待发通知（按创建顺序、连续的同类离线通知）。
func offlineBatch(tx *bolt.Tx, d Delivery, ev AlertEvent, now time.Time) []batchItem {
	if ev.RuleKind != RuleOffline || (ev.Kind != EventFiring && ev.Kind != EventRecovered) {
		return nil
	}
	m, err := loadMaint(tx)
	if err != nil {
		return nil
	}
	var out []batchItem
	prefix := append([]byte(d.ChannelID), 0)
	c := tx.Bucket(bOutboxChan).Cursor()
	for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix) && len(out) < batchMax; k, v = c.Next() {
		var o Delivery
		if getJSON(tx, bOutbox, string(v), &o) != nil || o.State != DeliveryPending || o.ID == d.ID {
			continue
		}
		var oe AlertEvent
		if o.EventKind != ev.Kind || o.NextAt.After(now) || now.Sub(o.CreatedAt) > deliveryExpiry ||
			findEvent(tx, o.EventID, &oe) != nil || oe.RuleKind != RuleOffline || suppressReasonIn(tx, oe, now, m) != "" {
			break // 只合并紧随其后的同类通知，保持顺序
		}
		it := batchItem{id: o.ID, name: oe.PrinterName, ip: oe.PrinterIP}
		// 只合并能完整放进一条群消息的（超长会被截断，截掉的打印机就收不到通知了）
		if len(batchMessage(ev, append(out, it)))+batchTitleRoom > imMaxText {
			break
		}
		out = append(out, it)
	}
	if len(out) < batchMin {
		return nil
	}
	return out
}

// batchMessage 生成合并后的消息正文。
func batchMessage(ev AlertEvent, batch []batchItem) string {
	verb := "无法连接"
	if ev.Kind == EventRecovered {
		verb = "已恢复连接"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d 台打印机%s：\n", len(batch)+1, verb)
	fmt.Fprintf(&b, "%s（%s）", ev.PrinterName, ev.PrinterIP)
	for _, it := range batch {
		fmt.Fprintf(&b, "\n%s（%s）", it.name, it.ip)
	}
	return b.String()
}

// suppressReason 判断一条尚未发出的通知现在是否不该再发：
// 告警已被确认或暂停时不发提醒；打印机处于维护时段时不发离线告警和提醒。恢复通知总是发送。
func suppressReason(tx *bolt.Tx, ev AlertEvent, now time.Time) string {
	m, err := loadMaint(tx)
	if err != nil {
		m = nil
	}
	return suppressReasonIn(tx, ev, now, m)
}

// suppressReasonIn 同 suppressReason，使用已读取的维护时段。
func suppressReasonIn(tx *bolt.Tx, ev AlertEvent, now time.Time, m maintSet) string {
	if ev.Kind != EventReminder && ev.Kind != EventFiring {
		return ""
	}
	if ev.Kind == EventReminder {
		var st AlertState
		if getJSON(tx, bAlerts, alertKey(ev.RuleID, ev.PrinterID, ev.Subject), &st) == nil &&
			st.EpisodeID == ev.EpisodeID && st.remindersMuted(now) {
			if !st.AckedAt.IsZero() {
				return "告警已确认，不再提醒"
			}
			return "告警已暂停提醒"
		}
	}
	if ev.RuleKind == RuleOffline || ev.RuleKind == RuleFault {
		var rec PrinterRecord
		if getJSON(tx, bPrinters, ev.PrinterID, &rec) == nil {
			if m.covers(&rec, now) {
				if ev.RuleKind == RuleFault {
					return "处于维护时段，不发送故障通知"
				}
				return "处于维护时段，不发送离线通知"
			}
		}
	}
	return ""
}

// markUnsent 记录被取消的告警通知所在的渠道（见 AlertState.Unsent），恢复时不再为它发恢复通知。
// markReached 在本次告警的告警或提醒通知送达某渠道后，把该渠道从 Unsent 中去掉：
// 渠道恢复后收到过“仍无法连接”，恢复时也应收到恢复通知。
func markReached(tx *bolt.Tx, d Delivery) error {
	if (d.EventKind != EventFiring && d.EventKind != EventReminder) || d.EpisodeID == "" {
		return nil
	}
	var ev AlertEvent
	if findEvent(tx, d.EventID, &ev) != nil {
		return nil
	}
	key := alertKey(ev.RuleID, ev.PrinterID, ev.Subject)
	var st AlertState
	if getJSON(tx, bAlerts, key, &st) != nil || st.EpisodeID != d.EpisodeID || !slices.Contains(st.Unsent, d.ChannelID) {
		return nil
	}
	st.Unsent = slices.DeleteFunc(st.Unsent, func(c string) bool { return c == d.ChannelID })
	return putJSON(tx, bAlerts, key, st)
}

// restoreRecovery 处理发送途中告警恢复的情况：恢复时这条告警通知还没发完，被取消了，恢复通知因此
// 跳过了这个渠道（以为它没收到告警）；其实消息已经发出，现在为该渠道补建恢复通知。
// 恢复事件和它的通知都在 since（开始发送）之后创建，只需从最新的记录往回查到 since。
func restoreRecovery(tx *bolt.Tx, d Delivery, since, now time.Time) error {
	if d.EventKind != EventFiring || d.EpisodeID == "" {
		return nil
	}
	var ch Channel
	if err := getJSON(tx, bChannels, d.ChannelID, &ch); err != nil || !ch.Enabled {
		return nil
	}
	c := tx.Bucket(bEvents).Cursor()
	for k, v := c.Last(); k != nil && !keyTime(k).Before(since); k, v = c.Prev() {
		var ev AlertEvent
		if jsonUnmarshal(v, &ev) != nil || ev.EpisodeID != d.EpisodeID || ev.Kind != EventRecovered {
			continue
		}
		if hasDeliverySince(tx, ev.ID, d.ChannelID, since) {
			return nil
		}
		return saveDelivery(tx, Delivery{
			ID: newID("dl"), EventID: ev.ID, EpisodeID: ev.EpisodeID, EventKind: EventRecovered, RuleID: ev.RuleID,
			ChannelID: d.ChannelID, State: DeliveryPending, NextAt: now, CreatedAt: now,
		})
	}
	return nil
}

// hasDeliverySince 判断 since 之后是否已为该事件和渠道创建过通知。
func hasDeliverySince(tx *bolt.Tx, eventID, channelID string, since time.Time) bool {
	c := tx.Bucket(bOutboxTime).Cursor()
	for k, v := c.Last(); k != nil && !keyTime(k).Before(since); k, v = c.Prev() {
		var o Delivery
		if getJSON(tx, bOutbox, string(v), &o) == nil && o.EventID == eventID && o.ChannelID == channelID {
			return true
		}
	}
	return false
}

func markUnsent(tx *bolt.Tx, d Delivery) error {
	if d.EventKind != EventFiring || d.EpisodeID == "" {
		return nil
	}
	var ev AlertEvent
	if findEvent(tx, d.EventID, &ev) != nil {
		return nil
	}
	key := alertKey(ev.RuleID, ev.PrinterID, ev.Subject)
	var st AlertState
	if getJSON(tx, bAlerts, key, &st) != nil || st.EpisodeID != d.EpisodeID || slices.Contains(st.Unsent, d.ChannelID) {
		return nil
	}
	st.Unsent = append(st.Unsent, d.ChannelID)
	return putJSON(tx, bAlerts, key, st)
}
