package server

import (
	"bytes"
	"net/http"
	"net/netip"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

type supplyView struct {
	SlotID  string `json:"slot_id,omitempty"`
	Name    string `json:"name"`
	Color   string `json:"color,omitempty"`
	Type    string `json:"type,omitempty"`
	Percent int    `json:"percent"`
	Note    string `json:"note,omitempty"`
	Low     bool   `json:"low"`
	Source  string `json:"source,omitempty"` // 余量来源：snmp / ipp
	Stale   bool   `json:"stale"`            // 余量已过期（不参与告警）
}

type printerView struct {
	ID             string       `json:"id"`
	Address        string       `json:"address"`
	EndpointKind   string       `json:"endpoint_kind"`
	DeviceLink     string       `json:"device_link"` // 共享队列：打印机本身是否连通（unknown/…）；网络打印机为空
	Name           string       `json:"name"`
	DisplayName    string       `json:"display_name"`
	Group          string       `json:"group"`
	Enabled        bool         `json:"enabled"`
	Vendor         string       `json:"vendor"`
	Model          string       `json:"model"`
	Location       string       `json:"location"`
	Serial         string       `json:"serial"`
	Status         model.Status `json:"status"`
	Alerts         []string     `json:"alerts"`
	PageCount      int64        `json:"page_count"`
	Sources        []string     `json:"sources"`
	Supplies       []supplyView `json:"supplies"`
	Reachability   string       `json:"reachability"`
	DataQuality    string       `json:"data_quality"`
	LastSuccessAt  string       `json:"last_success_at"`
	LastAttemptAt  string       `json:"last_attempt_at"`
	LastError      string       `json:"last_error"`
	CollectError   string       `json:"collect_error"`
	IdentityReview bool         `json:"identity_review"`
	PendingSerial  string       `json:"pending_serial,omitempty"`
	ReviewID       string       `json:"review_id,omitempty"`
	FiringAlerts   int          `json:"firing_alerts"`
	InMaintenance  bool         `json:"in_maintenance"` // 此刻处于维护时段（不判定离线）
	Revision       uint64       `json:"revision"`
	// 共享队列：http 或 https；明文 HTTP 队列是否已允许发送账号
	QueueScheme  string        `json:"queue_scheme,omitempty"`
	InsecureAuth *InsecureAuth `json:"insecure_auth,omitempty"`
	// 客户端上报的队列：所属客户端、本机队列名、是否等待批准
	AgentID  string `json:"agent_id,omitempty"`
	QueueKey string `json:"queue_key,omitempty"`
	Pending  bool   `json:"pending,omitempty"`
}

func viewPrinter(p PrinterRecord, firing int, lowAt int, now time.Time, expiry time.Duration) printerView {
	ep := endpointOf(&p)
	v := printerView{
		ID: p.ID, Address: p.Address, EndpointKind: ep.Kind, Name: p.Name(), DisplayName: p.DisplayName, Group: p.Group, Enabled: p.Enabled,
		Status: model.StatusUnknown, Reachability: p.Reachability, DataQuality: p.DataQuality,
		LastSuccessAt: since(p.LastSuccessAt), LastAttemptAt: since(p.LastAttemptAt), LastError: p.LastError,
		IdentityReview: p.IdentityReview, PendingSerial: p.PendingSerial, ReviewID: p.ReviewID, FiringAlerts: firing, Revision: p.Revision,
		Alerts: []string{}, Sources: []string{}, Supplies: []supplyView{},
	}
	if l := p.Latest; l != nil {
		v.Vendor, v.Model, v.Location, v.Serial = l.VendorZH, l.Model, l.Location, l.Serial
		if v.Vendor == "" {
			v.Vendor = l.Vendor
		}
		if v.Serial == "" {
			v.Serial = p.Serial
		}
		v.Status, v.PageCount, v.CollectError = l.Status, l.PageCount, l.CollectError
		if l.Alerts != nil {
			v.Alerts = l.Alerts
		}
		for _, s := range l.Sources {
			v.Sources = append(v.Sources, string(s))
		}
		idx := MatchSlots(p.Slots, l.Supplies)
		for i, s := range l.Supplies {
			sv := supplyView{Name: s.Name, Color: s.Color, Type: s.Type, Percent: s.Percent, Note: s.Note, Source: string(s.Source)}
			if idx[i] >= 0 {
				sl := p.Slots[idx[i]]
				sv.SlotID = sl.ID
				sv.Stale = s.Percent >= 0 && (sl.Expired || sl.ValueAt.IsZero() || now.Sub(sl.ValueAt) > expiry)
			}
			sv.Low = s.Percent >= 0 && !sv.Stale && s.Percent <= lowAt && AlertEligible(s.Type, s.Color)
			v.Supplies = append(v.Supplies, sv)
		}
	}
	if ep.Kind == EndpointIPPQueue {
		v.DeviceLink = queueDeviceLink(p.Latest)
		v.QueueScheme, v.InsecureAuth = ep.Scheme, p.InsecureAuth
	}
	if ep.Kind == EndpointAgentQueue {
		v.AgentID, v.QueueKey, v.Pending = ep.AgentID, ep.QueueKey, p.Pending
	}
	return v
}

// queueDeviceLink 判断共享队列后面的打印机是否连通：队列本身在线不代表打印机已连接，
// 只有队列明确报告了相关状态时才下结论，否则为“未知”。
func queueDeviceLink(l *model.Printer) string {
	if l == nil {
		return "unknown"
	}
	for _, list := range [][]string{l.RawAlerts, l.Alerts} {
		for _, a := range list {
			switch a {
			case "脱机", "正在连接设备", "已关机":
				return "disconnected"
			}
		}
	}
	return "unknown"
}

// expiryFromTx 返回当前设置下余量读数的有效期。
func expiryFromTx(tx *bolt.Tx) time.Duration {
	var s Settings
	if getJSON(tx, bSettings, "main", &s) != nil {
		return ValueExpiry(15 * time.Minute)
	}
	return ValueExpiry(s.PollEvery.D())
}

// lowThreshold 返回按打印机计算“余量不足”阈值的函数（界面上标红用）：取适用于这台打印机的
// 启用规则中最高的阈值，使任何会告警的余量都能标出来；没有适用的规则时用 15%。
func lowThreshold(tx *bolt.Tx) func(*PrinterRecord) int {
	all, _ := listJSON[Rule](tx, bRules)
	var rules []Rule
	for _, r := range all {
		if r.Kind == RuleSupplyLow && r.Enabled {
			rules = append(rules, r)
		}
	}
	return func(p *PrinterRecord) int {
		best := -1
		for _, r := range rules {
			if r.AppliesTo(p) && r.Threshold > best {
				best = r.Threshold
			}
		}
		if best < 0 {
			return 15
		}
		return best
	}
}

func firingByPrinter(tx *bolt.Tx) map[string]int {
	out := map[string]int{}
	states, _ := listJSON[AlertState](tx, bAlerts)
	for _, s := range states {
		if s.State == AlertFiring {
			out[s.PrinterID]++
		}
	}
	return out
}

func (a *App) listPrinters() ([]printerView, error) {
	var out []printerView
	err := a.st.View(func(tx *bolt.Tx) error {
		recs, err := listJSON[PrinterRecord](tx, bPrinters)
		if err != nil {
			return err
		}
		firing, low, exp, now := firingByPrinter(tx), lowThreshold(tx), expiryFromTx(tx), a.now()
		maint, err := loadMaint(tx)
		if err != nil {
			return err
		}
		for _, p := range recs {
			if !p.Archived {
				v := viewPrinter(p, firing[p.ID], low(&p), now, exp)
				v.InMaintenance = maint.covers(&p, now)
				out = append(out, v)
			}
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool {
		x, ex := netip.ParseAddr(out[i].Address)
		y, ey := netip.ParseAddr(out[j].Address)
		if ex == nil && ey == nil {
			return x.Less(y)
		}
		return out[i].Address < out[j].Address
	})
	return out, err
}

func (a *App) hPrinters(w http.ResponseWriter, r *http.Request) error {
	ps, err := a.listPrinters()
	if err != nil {
		return err
	}
	if ps == nil {
		ps = []printerView{}
	}
	writeData(w, 200, ps)
	return nil
}

func (a *App) getPrinter(id string) (PrinterRecord, error) {
	var p PrinterRecord
	err := a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bPrinters, id, &p) })
	if err == nil && p.Archived {
		err = ErrNotFound
	}
	return p, err
}

func (a *App) hPrinter(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	var (
		v      printerView
		alerts []AlertState
		slots  []SupplySlot
	)
	err := a.st.View(func(tx *bolt.Tx) error {
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, id, &p); err != nil {
			return err
		}
		if p.Archived {
			return ErrNotFound
		}
		// 告警状态只读一遍：同时得到这台打印机正在告警的数量和未恢复的告警
		firing := 0
		states, _ := listJSON[AlertState](tx, bAlerts)
		for _, s := range states {
			if s.PrinterID == id && s.State != AlertNormal {
				alerts = append(alerts, s)
				if s.State == AlertFiring {
					firing++
				}
			}
		}
		v = viewPrinter(p, firing, lowThreshold(tx)(&p), a.now(), expiryFromTx(tx))
		if m, err := loadMaint(tx); err == nil {
			v.InMaintenance = m.covers(&p, a.now())
		}
		slots = p.Slots
		return nil
	})
	if err != nil {
		return err
	}
	if alerts == nil {
		alerts = []AlertState{}
	}
	if slots == nil {
		slots = []SupplySlot{}
	}
	writeData(w, 200, map[string]any{"printer": v, "slots": slots, "alerts": alerts})
	return nil
}

func (a *App) hAddPrinter(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Kind    string `json:"kind"` // network_printer（默认）或 ipp_queue
		Address string `json:"address"`
		URI     string `json:"uri"`
		Name    string `json:"name"`
		Group   string `json:"group"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	var ep Endpoint
	switch req.Kind {
	case "", EndpointNetwork:
		ip, err := netip.ParseAddr(strings.TrimSpace(req.Address))
		if err != nil || !ip.Is4() {
			return badRequest("address", "请填写打印机的 IPv4 地址")
		}
		ep = Endpoint{Kind: EndpointNetwork, IP: ip.String()}
	case EndpointIPPQueue:
		var err error
		if ep, err = ParseQueueURI(req.URI); err != nil {
			return badRequest("uri", "%s", err.Error())
		}
	default:
		return badRequest("kind", "不支持的接入方式")
	}
	if err := checkText("name", req.Name, 64); err != nil {
		return err
	}
	if err := checkText("group", req.Group, 32); err != nil {
		return err
	}
	addr := ep.Key()
	now := a.now()
	rec := PrinterRecord{ID: newID("p"), Address: addr, Endpoint: ep, DisplayName: strings.TrimSpace(req.Name),
		Group: strings.TrimSpace(req.Group), Enabled: true, Reachability: ReachUnknown, CreatedAt: now, Revision: 1}
	err := a.st.Update(func(tx *bolt.Tx) error {
		if v := tx.Bucket(bAddr).Get([]byte(addr)); v != nil {
			var old PrinterRecord
			if getJSON(tx, bPrinters, string(v), &old) == nil && !old.Archived {
				field := "address"
				if ep.Kind == EndpointIPPQueue {
					field = "uri"
				}
				return &apiError{Status: 409, Code: "exists", Message: "该地址的打印机已在清单中", Field: field}
			}
		}
		if err := putJSON(tx, bPrinters, rec.ID, rec); err != nil {
			return err
		}
		return tx.Bucket(bAddr).Put([]byte(addr), []byte(rec.ID))
	})
	if err != nil {
		return err
	}
	job, _ := a.Enqueue(Job{Kind: JobPoll, Trigger: "manual", Key: "poll:" + rec.ID, PrinterIDs: []string{rec.ID}})
	writeData(w, 201, map[string]any{"printer": viewPrinter(rec, 0, 15, now, time.Hour), "job": job})
	return nil
}

func checkText(field, s string, n int) error {
	if utf8.RuneCountInString(strings.TrimSpace(s)) > n {
		return badRequest(field, "内容太长（最多 %d 个字符）", n)
	}
	return nil
}

func (a *App) hPatchPrinter(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		DisplayName *string `json:"display_name"`
		Group       *string `json:"group"`
		Enabled     *bool   `json:"enabled"`
		Revision    uint64  `json:"revision"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	var out PrinterRecord
	err := a.st.Update(func(tx *bolt.Tx) error {
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, r.PathValue("id"), &p); err != nil || p.Archived {
			return ErrNotFound
		}
		if req.Revision != p.Revision {
			return ErrConflict
		}
		if req.DisplayName != nil {
			if err := checkText("display_name", *req.DisplayName, 64); err != nil {
				return err
			}
			p.DisplayName = strings.TrimSpace(*req.DisplayName)
		}
		if req.Group != nil {
			if err := checkText("group", *req.Group, 32); err != nil {
				return err
			}
			if g := strings.TrimSpace(*req.Group); g != p.Group {
				// 分组变了：关闭不再适用的分组规则的告警（不算恢复）
				rules, err := listJSON[Rule](tx, bRules)
				if err != nil {
					return err
				}
				if err := regroup(tx, &p, g, rules); err != nil {
					return err
				}
			}
		}
		if req.Enabled != nil {
			p.Enabled = *req.Enabled
		}
		p.Revision++
		out = p
		return putJSON(tx, bPrinters, p.ID, p)
	})
	if err != nil {
		return err
	}
	writeData(w, 200, viewPrinter(out, 0, 15, a.now(), time.Hour))
	return nil
}

// hDeletePrinter 把打印机移出清单（保留记录，扫描时不再自动加入），并关闭它的告警。
func (a *App) hDeletePrinter(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	// 经过策略写入：移除后，正在使用该打印机凭据的请求被取消
	_, err := a.policyWrite(func(tx *bolt.Tx) error {
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, id, &p); err != nil {
			return err
		}
		p.Archived, p.Enabled, p.InsecureAuth = true, false, nil
		p.Revision++
		if err := putJSON(tx, bPrinters, id, p); err != nil {
			return err
		}
		if err := deleteTrust(tx, id); err != nil {
			return err
		}
		return deleteAlertStates(tx, func(s AlertState) bool { return s.PrinterID == id })
	})
	if err != nil {
		return err
	}
	a.authTr.retirePrinter(id)
	w.WriteHeader(204)
	return nil
}

func deleteAlertStates(tx *bolt.Tx, match func(AlertState) bool) error {
	states, err := listJSON[AlertState](tx, bAlerts)
	if err != nil {
		return err
	}
	// 先删状态、收集告警，再一次性取消待发通知（只遍历一次待发送的通知）
	eps := map[string]bool{}
	for _, s := range states {
		if match(s) {
			if err := del(tx, bAlerts, s.Key); err != nil {
				return err
			}
			if s.EpisodeID != "" {
				eps[s.EpisodeID] = true
			}
		}
	}
	return cancelEpisodes(tx, eps)
}

// deleteAlertStatesPrefix 删除键以 prefix 开头的告警状态（如某条规则在某台打印机上的全部告警），
// 只按前缀查找，不读取全部告警状态。
func deleteAlertStatesPrefix(tx *bolt.Tx, prefix string) error {
	var keys []string
	eps := map[string]bool{}
	c := tx.Bucket(bAlerts).Cursor()
	for k, v := c.Seek([]byte(prefix)); k != nil && bytes.HasPrefix(k, []byte(prefix)); k, v = c.Next() {
		var st AlertState
		if jsonUnmarshal(v, &st) == nil && st.EpisodeID != "" {
			eps[st.EpisodeID] = true
		}
		keys = append(keys, string(k))
	}
	if len(keys) == 0 {
		return nil
	}
	for _, k := range keys {
		if err := del(tx, bAlerts, k); err != nil {
			return err
		}
	}
	return cancelEpisodes(tx, eps)
}

// hAcceptIdentity：管理员确认该地址上已换成另一台打印机，清空旧数据和历史，下次采集重新开始。
// 请求必须带上页面显示的待确认序列号：重复确认、或确认的是用户没看到的另一次冲突时返回 409，不删除数据。
func (a *App) hAcceptIdentity(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	var req struct {
		PendingSerial string `json:"pending_serial"`
		ReviewID      string `json:"review_id"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	actor := actorOf(who(r))
	conflict := &apiError{Status: 409, Code: "conflict", Message: "该设备的待确认状态已变化，请刷新页面后再确认"}
	if req.PendingSerial != "" {
		// 先合并失败锁定域（这个序列号已属于另一台设备时），再写入新身份；合并失败则不确认
		var pending bool
		_ = a.st.View(func(tx *bolt.Tx) error {
			var p PrinterRecord
			pending = getJSON(tx, bPrinters, id, &p) == nil && !p.Archived && p.IdentityReview &&
				p.PendingSerial == req.PendingSerial && p.ReviewID == req.ReviewID
			return nil
		})
		if !pending {
			return conflict
		}
		if err := a.linkIdentity(r.Context(), "serial:"+norm(req.PendingSerial), id, actor); err != nil {
			return err
		}
	}
	_, err := a.policyWrite(func(tx *bolt.Tx) error {
		var p PrinterRecord
		if err := getJSON(tx, bPrinters, id, &p); err != nil || p.Archived {
			return ErrNotFound
		}
		if !p.IdentityReview || p.PendingSerial != req.PendingSerial || p.ReviewID != req.ReviewID {
			return conflict
		}
		// 身份变了：旧设备的确认和引擎 ID 不再适用；身份版本递增，使换机前开始的采集结果作废
		ai, err := getAuthIdentity(tx, id)
		if err != nil {
			return err
		}
		ai.AckUnverified, ai.AckBy, ai.AckAt, ai.NeedsAck, ai.NeedsAckAt = false, "", time.Time{}, false, time.Time{}
		ai.EnginePin, ai.PendingEngine, ai.PendingAt = "", "", time.Time{}
		ai.Revision++
		if err := putJSON(tx, bAuthID, id, ai); err != nil {
			return err
		}
		// 被确认的设备成为新的身份基准：之后再换成别的设备仍需确认
		p.Serial = p.PendingSerial
		p.Latest, p.Slots, p.IdentityReview, p.PendingSerial, p.DataQuality, p.ReviewID = nil, nil, false, "", "", ""
		p.Revision++
		if err := deleteHistory(tx, id); err != nil {
			return err
		}
		if err := deleteAlertStates(tx, func(s AlertState) bool { return s.PrinterID == id }); err != nil {
			return err
		}
		if err := addAudit(tx, a.now(), actor, "identity.accept", id, "确认新设备，序列号 "+p.Serial); err != nil {
			return err
		}
		return putJSON(tx, bPrinters, id, p)
	})
	if err != nil {
		return err
	}
	job, _ := a.Enqueue(Job{Kind: JobPoll, Trigger: "manual", Key: "poll:" + id, PrinterIDs: []string{id}})
	writeData(w, 200, map[string]any{"job": job})
	return nil
}

type seriesView struct {
	SlotID string         `json:"slot_id"`
	Name   string         `json:"name"`
	Color  string         `json:"color"`
	Points []HistoryPoint `json:"points"`
}

func (a *App) hHistory(w http.ResponseWriter, r *http.Request) error {
	p, err := a.getPrinter(r.PathValue("id"))
	if err != nil {
		return err
	}
	days := parseDays(r, 30, 365)
	to := a.now()
	from := to.AddDate(0, 0, -days)
	want := r.URL.Query().Get("slot")
	out := []seriesView{}
	for _, sl := range p.Slots {
		if want != "" && sl.ID != want {
			continue
		}
		pts, err := a.st.History(p.ID, sl.ID, from, to, 500)
		if err != nil {
			return err
		}
		if pts == nil {
			pts = []HistoryPoint{}
		}
		out = append(out, seriesView{SlotID: sl.ID, Name: sl.Name, Color: sl.Color, Points: pts})
	}
	writeData(w, 200, out)
	return nil
}
