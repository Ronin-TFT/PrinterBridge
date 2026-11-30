package ipp

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"sync"
	"testing"
)

func TestMarkerInventoryComplete(t *testing.T) {
	str := func(ss ...string) []Value {
		var out []Value
		for _, s := range ss {
			out = append(out, Value{Tag: TagName, Str: s, Valid: true})
		}
		return out
	}
	ints := func(n int) []Value {
		out := make([]Value, n)
		for i := range out {
			out[i] = Value{Tag: TagInteger, Int: 50, Valid: true}
		}
		return out
	}
	cases := []struct {
		name string
		a    Attributes
		want bool
	}{
		{"完整", Attributes{"marker-names": str("K", "C"), "marker-levels": ints(2)}, true},
		{"没有耗材属性", Attributes{"printer-state": ints(1)}, false},
		{"缺少余量", Attributes{"marker-names": str("K")}, false},
		{"数量不一致", Attributes{"marker-names": str("K", "C"), "marker-levels": ints(1)}, false},
		{"带外值 unknown", Attributes{"marker-names": {{Tag: TagUnknown}}, "marker-levels": ints(1)}, false},
		{"带外值 no-value", Attributes{"marker-names": {{Tag: TagNoValue}}, "marker-levels": ints(1)}, false},
		{"类型不对", Attributes{"marker-names": {{Tag: TagInteger, Int: 5, Valid: true}}, "marker-levels": ints(1)}, false},
		{"空名称", Attributes{"marker-names": str(" "), "marker-levels": ints(1)}, false},
		{"余量未知仍算完整", Attributes{"marker-names": str("K"), "marker-levels": {{Tag: TagInteger, Int: -2, Valid: true}}}, true},
	}
	for _, c := range cases {
		if got := MarkerInventoryComplete(c.a); got != c.want {
			t.Errorf("%s：得到 %v", c.name, got)
		}
	}
}

// freeze 之后到达的握手回调（请求已结束）不能再改动结果；并发调用不应有数据竞争
func TestHandshakeSeenFreeze(t *testing.T) {
	st := func(b string) tls.ConnectionState {
		return tls.ConnectionState{PeerCertificates: []*x509.Certificate{{RawSubjectPublicKeyInfo: []byte(b)}}}
	}
	h := &handshakeSeen{}
	h.done(st("a"), nil)
	h.done(st("bad"), errors.New("handshake failed"))
	if got := h.freeze(); got != SPKIHash([]byte("a")) {
		t.Fatalf("应记录成功握手的证书：%s", got)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() { defer wg.Done(); h.done(st("late"), nil) }()
	}
	wg.Wait()
	if got := h.freeze(); got != SPKIHash([]byte("a")) {
		t.Fatalf("冻结后不应再改变：%s", got)
	}
}
