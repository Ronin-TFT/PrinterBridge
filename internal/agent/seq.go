// Package agent 实现主机客户端（printerbridge agent）：读取本机打印队列，按序号向服务器上报
// （见 docs/phase2-design.md 第 4 阶段）。
package agent

import (
	"encoding/json"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
)

// 待发送项的类型
const (
	KindReport = "report"
	KindGap    = "gap"
)

// Item 是一个尚未被服务器确认的实时序号项：一次上报（From == To），或一段空缺 [From, To]。
// 待发送项按序号连续排列，覆盖 [Pending[0].From, NextSeq-1]。
type Item struct {
	Kind    string              `json:"kind"`
	From    uint64              `json:"from"`
	To      uint64              `json:"to"`
	Content *agentproto.Content `json:"content,omitempty"`
}

// State 是需要持久保存的序号状态（每次改动后立即写盘并 fsync）。
type State struct {
	AgentID string `json:"agent_id"`
	// NextSeq 是下一次上报使用的序号（从 1 开始）
	NextSeq uint64 `json:"next_seq"`
	Pending []Item `json:"pending,omitempty"`
	// History 是等待补传的上报内容（不再占用实时序号，只写入服务器的历史）
	History []agentproto.Content `json:"history,omitempty"`
	// AuthFailed：服务器返回密钥无效（已吊销），停止上报，需要重新注册
	AuthFailed bool `json:"auth_failed,omitempty"`
}

// 补传队列的上限：最多保留 1 小时、总计 1 MB。
const (
	maxHistoryBytes = 1 << 20
)

// Seq 管理序号：新建上报、合并积压、按服务器的期望序号对账。所有方法只修改内存中的 State，
// 调用方负责在发送前写盘。
type Seq struct {
	St     *State
	BootID string
	// Mono 返回本进程的单调时钟读数（毫秒），与 Content.CapturedMonoMS 同一时钟
	Mono func() int64
	// Now 返回系统时间（判断补传数据是否超过 1 小时）
	Now      func() time.Time
	Interval time.Duration
}

// NewReport 为一次采集分配序号并加入待发送项。
func (s *Seq) NewReport(c agentproto.Content) {
	if s.St.NextSeq == 0 {
		s.St.NextSeq = 1
	}
	c.Seq = s.St.NextSeq
	c.BootID = s.BootID
	s.St.NextSeq++
	s.St.Pending = append(s.St.Pending, Item{Kind: KindReport, From: c.Seq, To: c.Seq, Content: &c})
}

// ageMS 返回内容在当前进程中的年龄；不是本进程采集的（重启前）返回 false。
func (s *Seq) ageMS(c *agentproto.Content, captured int64) (int64, bool) {
	if c.BootID != s.BootID {
		return 0, false
	}
	age := s.Mono() - captured
	if age < 0 {
		age = 0
	}
	return age, true
}

// stale 判断一次上报是否已不能作为实时数据发送：不是本进程采集的，或年龄超过 2 × 上报间隔。
func (s *Seq) stale(c *agentproto.Content) bool {
	age, ok := s.ageMS(c, c.CapturedMonoMS)
	return !ok || time.Duration(age)*time.Millisecond > agentproto.FreshFactor*s.Interval
}

// Coalesce 在发送前整理积压：除最新的一次上报外，其余未确认的上报都改为空缺（内容转入补传），
// 最新的一次如果已过期也改为空缺。这样重新连上服务器后，实时数据不会排在积压数据后面。
// 重启后（boot_id 变化）调用它，会把上次进程留下的全部上报改为空缺。
func (s *Seq) Coalesce() {
	lastReport := -1
	for i, it := range s.St.Pending {
		if it.Kind == KindReport {
			lastReport = i
		}
	}
	var out []Item
	for i, it := range s.St.Pending {
		convert := it.Kind == KindReport && (i != lastReport || s.stale(it.Content))
		if it.Kind == KindReport && !convert {
			out = append(out, it)
			continue
		}
		if convert {
			s.addHistory(*it.Content)
			it = Item{Kind: KindGap, From: it.From, To: it.To}
		}
		// 相邻的空缺合并（每段最多 MaxGapSpan 个序号），离线期间待发送项不会无限增长
		if n := len(out); n > 0 && out[n-1].Kind == KindGap && out[n-1].To+1 == it.From &&
			it.To-out[n-1].From < agentproto.MaxGapSpan {
			out[n-1].To = it.To
			continue
		}
		out = append(out, it)
	}
	s.St.Pending = out
}

// Reconcile 按服务器期望的下一个序号 expected 对账（409 的 expected，或启动时 state 接口的 last_seq+1）：
//   - 完全低于 expected 的项视为已提交，删除；其中的上报无法确定是内容被提交还是被空缺覆盖，内容转入补传（补传按原序号幂等）；
//   - 跨过 expected 的空缺只保留未提交的后半段；
//   - 第一项从 expected 之后开始时（本地状态丢失），先用空缺补上 [expected, 起点-1]；
//   - 所有空缺按每段最多 MaxGapSpan 个序号切分。
func (s *Seq) Reconcile(expected uint64) {
	if expected == 0 {
		expected = 1
	}
	var out []Item
	for _, it := range s.St.Pending {
		if it.To < expected {
			if it.Kind == KindReport && it.Content != nil {
				s.addHistory(*it.Content)
			}
			continue
		}
		if it.Kind == KindGap && it.From < expected {
			it.From = expected
		}
		out = append(out, it)
	}
	start := s.St.NextSeq
	if len(out) > 0 {
		start = out[0].From
	}
	if start > expected {
		out = append(gapChunks(expected, start-1), out...)
	}
	if s.St.NextSeq < expected {
		s.St.NextSeq = expected
	}
	s.St.Pending = out
}

// gapChunks 把 [from, to] 切成每段最多 MaxGapSpan 个序号的空缺。
func gapChunks(from, to uint64) []Item {
	var out []Item
	for s := from; s <= to; {
		e := to
		if to-s >= agentproto.MaxGapSpan {
			e = s + agentproto.MaxGapSpan - 1
		}
		out = append(out, Item{Kind: KindGap, From: s, To: e})
		if e == to {
			break
		}
		s = e + 1
	}
	return out
}

// Acked 删除已被服务器确认的第一项。
func (s *Seq) Acked() {
	if len(s.St.Pending) > 0 {
		s.St.Pending = s.St.Pending[1:]
	}
}

// addHistory 把内容加入补传队列（同一原序号只保留一份）。
func (s *Seq) addHistory(c agentproto.Content) {
	for _, h := range s.St.History {
		if h.Seq == c.Seq && h.BootID == c.BootID {
			return
		}
	}
	s.St.History = append(s.St.History, c)
	s.PruneHistory()
}

// PruneHistory 丢弃超过 1 小时的补传内容，并把总大小限制在 1 MB 以内（丢弃最旧的）。
func (s *Seq) PruneHistory() {
	now := s.Now()
	var out []agentproto.Content
	for _, h := range s.St.History {
		// 没有队列的内容没有可补传的读数
		if len(h.Queues) == 0 || contentAt(h).Before(now.Add(-agentproto.MaxHistoryAge)) {
			continue
		}
		out = append(out, h)
	}
	size := 0
	sizes := make([]int, len(out))
	for i := range out {
		b, _ := json.Marshal(out[i])
		sizes[i] = len(b)
		size += len(b)
	}
	for len(out) > 0 && size > maxHistoryBytes {
		size -= sizes[0]
		out, sizes = out[1:], sizes[1:]
	}
	s.St.History = out
}

// contentAt 返回内容的采集时间（各队列 observed_at 中最早的）。
func contentAt(c agentproto.Content) time.Time {
	var t time.Time
	for _, q := range c.Queues {
		if t.IsZero() || q.ObservedAt.Before(t) {
			t = q.ObservedAt
		}
	}
	return t
}
