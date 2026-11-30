package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestExpiredDeliveryNotSent(t *testing.T) {
	a := newTestApp(t)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	id, _ := addPrinter(t, a)
	_ = a.st.Update(func(tx *bolt.Tx) error {
		chs, _ := listJSON[Channel](tx, bChannels)
		ch := chs[0]
		ch.URLEnc, _ = a.sec.Seal(srv.URL, "channel/"+ch.ID+"/url")
		ch.SecretEn, _ = a.sec.Seal("", "channel/"+ch.ID+"/secret")
		return putJSON(tx, bChannels, ch.ID, ch)
	})
	t0 := time.Now()
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0)
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0.Add(time.Minute))
	ds := deliveries(a)
	if len(ds) != 1 {
		t.Fatalf("应有 1 条待发通知：%+v", ds)
	}
	_ = a.st.Update(func(tx *bolt.Tx) error {
		d := ds[0]
		d.CreatedAt, d.NextAt = time.Now().Add(-25*time.Hour), time.Now().Add(-time.Second)
		return saveDelivery(tx, d)
	})
	a.dispatchDue(context.Background())
	if hits.Load() != 0 {
		t.Fatal("超过 24 小时的通知不应再发送")
	}
	if ds = deliveries(a); ds[0].State != DeliveryFailed {
		t.Fatalf("过期通知应标记失败：%+v", ds[0])
	}
}

func TestSign(t *testing.T) {
	// 接收方用同样的方法计算即可校验
	if Sign("k", "1", []byte("{}")) != Sign("k", "1", []byte("{}")) || Sign("k", "1", []byte("{}")) == Sign("k", "2", []byte("{}")) {
		t.Fatal("签名应只取决于密钥、时间戳和请求体")
	}
	if !strings.HasPrefix(Sign("k", "1", nil), "sha256=") {
		t.Fatal("签名应以 sha256= 开头")
	}
}

// 真实通知的发送结果记在渠道上（设置检查用它判断渠道是否确认能收到、是否正在失败）；过期放弃的不算发送。
func TestDeliveryRecordsChannelOutcome(t *testing.T) {
	a := newTestApp(t)
	var fail atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(400) // 不重试的错误
		}
	}))
	defer srv.Close()
	id, _ := addPrinter(t, a)
	var chID string
	_ = a.st.Update(func(tx *bolt.Tx) error {
		chs, _ := listJSON[Channel](tx, bChannels)
		ch := chs[0]
		chID = ch.ID
		ch.URLEnc, _ = a.sec.Seal(srv.URL, "channel/"+ch.ID+"/url")
		ch.SecretEn, _ = a.sec.Seal("", "channel/"+ch.ID+"/secret")
		return putJSON(tx, bChannels, ch.ID, ch)
	})
	channel := func() Channel {
		var ch Channel
		_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bChannels, chID, &ch) })
		return ch
	}
	t0 := time.Now().Add(-10 * time.Minute)
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0)
	ingest(t, a, id, snap(toner("Cyan", "cyan", 5)), t0.Add(time.Minute))
	a.dispatchDue(context.Background())
	if ch := channel(); ch.LastOKAt.IsZero() || !ch.LastFailAt.IsZero() {
		t.Fatalf("发送成功应记录：%+v", ch)
	}
	fail.Store(true)
	ingest(t, a, id, snap(toner("Black", "black", 5)), t0.Add(2*time.Minute))
	ingest(t, a, id, snap(toner("Black", "black", 5)), t0.Add(3*time.Minute))
	a.dispatchDue(context.Background())
	if ch := channel(); !ch.LastFailAt.After(ch.LastOKAt) {
		t.Fatalf("发送失败应记录：%+v", ch)
	}
}
