package agent

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
)

func newSeq(st *State, mono *int64) *Seq {
	return &Seq{St: st, BootID: "boot", Interval: time.Minute, Now: time.Now, Mono: func() int64 { return *mono }}
}

func content(mono int64) agentproto.Content {
	return agentproto.Content{CapturedMonoMS: mono, Queues: []agentproto.Queue{{Key: "q", Status: "idle", CapturedMonoMS: mono, ObservedAt: time.Now()}}}
}

func kinds(st *State) string {
	var b strings.Builder
	for _, it := range st.Pending {
		b.WriteString(it.Kind[:1])
		b.WriteString(itoa(it.From))
		if it.To != it.From {
			b.WriteString("-" + itoa(it.To))
		}
		b.WriteString(" ")
	}
	return strings.TrimSpace(b.String())
}

func itoa(n uint64) string { return strconv.FormatUint(n, 10) }

func TestSeqCoalesce(t *testing.T) {
	var mono int64
	st := &State{NextSeq: 1}
	s := newSeq(st, &mono)
	for range 3 {
		s.NewReport(content(mono))
		mono += 60_000
	}
	s.NewReport(content(mono))
	s.Coalesce()
	if got := kinds(st); got != "g1-3 r4" {
		t.Fatalf("积压应合并为一段空缺 + 最新上报：%s", got)
	}
	if len(st.History) != 3 {
		t.Fatalf("积压内容应转入补传：%d", len(st.History))
	}
	// 最新的一次也已过期（超过 2 × 间隔）
	mono += 3 * 60_000
	s.Coalesce()
	if got := kinds(st); got != "g1-4" {
		t.Fatalf("过期的最新上报也应改为空缺：%s", got)
	}
	// 重启（boot_id 变化）：全部改为空缺
	st2 := &State{NextSeq: 1}
	s2 := newSeq(st2, &mono)
	s2.NewReport(content(mono))
	s2.BootID = "boot2"
	s2.Coalesce()
	if got := kinds(st2); got != "g1" {
		t.Fatalf("重启后旧上报应改为空缺：%s", got)
	}
}

func TestSeqReconcile(t *testing.T) {
	var mono int64
	st := &State{NextSeq: 1}
	s := newSeq(st, &mono)
	st.Pending = []Item{{Kind: KindGap, From: 1, To: 5}}
	st.NextSeq = 6
	s.NewReport(content(mono)) // 6
	s.NewReport(content(mono)) // 7
	s.Reconcile(4)
	if got := kinds(st); got != "g4-5 r6 r7" {
		t.Fatalf("跨过 expected 的空缺只保留后半段：%s", got)
	}
	s.Reconcile(7)
	if got := kinds(st); got != "r7" || len(st.History) != 1 || st.History[0].Seq != 6 {
		t.Fatalf("低于 expected 的上报视为已提交并转入补传：%s %d", got, len(st.History))
	}
	// 本地状态丢失：服务器期望的比本地第一项更早
	s.Reconcile(3)
	if got := kinds(st); got != "g3-6 r7" {
		t.Fatalf("应补上空缺：%s", got)
	}
	// 服务器已经更靠后：本地序号跟上
	st.Pending = nil
	s.Reconcile(250_000)
	if st.NextSeq != 250_000 || len(st.Pending) != 0 {
		t.Fatalf("应跳到服务器期望的序号：%d %s", st.NextSeq, kinds(st))
	}
	// 大段空缺切分
	st.Pending, st.NextSeq = nil, 250_001
	s.NewReport(content(mono)) // 250001
	s.Reconcile(1)
	if got := kinds(st); got != "g1-100000 g100001-200000 g200001-250000 r250001" {
		t.Fatalf("空缺应按 10 万切分：%s", got)
	}
}

func TestSeqHistoryLimits(t *testing.T) {
	var mono int64
	st := &State{NextSeq: 1}
	s := newSeq(st, &mono)
	old := content(0)
	old.Queues[0].ObservedAt = time.Now().Add(-2 * time.Hour)
	old.Seq = 1
	s.addHistory(old)
	if len(st.History) != 0 {
		t.Fatal("超过 1 小时的内容应丢弃")
	}
	big := content(0)
	big.Queues[0].DisplayName = strings.Repeat("x", 600)
	for i := range 2500 {
		big.Seq = uint64(i + 1)
		s.addHistory(big)
	}
	if n := len(st.History); n == 0 || n >= 2500 || st.History[0].Seq == 1 {
		t.Fatalf("应限制在 1 MB 内并丢弃最旧的：%d", n)
	}
}
