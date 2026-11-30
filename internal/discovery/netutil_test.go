package discovery

import (
	"context"
	"net/netip"
	"testing"
)

func TestHosts(t *testing.T) {
	ps, err := ParsePrefixes([]string{"192.168.1.0/30", "192.168.1.1", "10.0.0.9"})
	if err != nil {
		t.Fatal(err)
	}
	hs, err := Hosts(ps)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, h := range hs {
		got = append(got, h.String())
	}
	// /30 去掉网络号和广播地址，重复的 .1 去重，结果排序
	want := []string{"10.0.0.9", "192.168.1.1", "192.168.1.2"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

func TestHostsLimits(t *testing.T) {
	ps, _ := ParsePrefixes([]string{"10.0.0.0/8"})
	if _, err := Hosts(ps); err == nil {
		t.Error("/8 应被拒绝")
	}
	if _, err := ParsePrefixes([]string{"not-an-ip"}); err == nil {
		t.Error("非法输入应报错")
	}
	ps, _ = ParsePrefixes([]string{"192.168.0.0/24"})
	hs, _ := Hosts(ps)
	if len(hs) != 254 {
		t.Errorf("/24 应有 254 台主机，得到 %d", len(hs))
	}
}

func TestLimiter(t *testing.T) {
	l := newLimiter(2)
	ctx, cancel := context.WithCancel(context.Background())
	if !l.acquire(ctx) || !l.acquire(ctx) {
		t.Fatal("前两次应成功")
	}
	cancel()
	if l.acquire(ctx) {
		t.Error("已满且取消时应返回 false")
	}
	l.release()
	var none limiter
	if !none.acquire(context.Background()) {
		t.Error("nil limiter 不限制")
	}
	none.release()
}

func TestSubnetNarrowed(t *testing.T) {
	s := Subnet{Prefix: netip.MustParsePrefix("10.1.2.0/24"), Full: netip.MustParsePrefix("10.1.0.0/16")}
	if !s.Narrowed() {
		t.Error("应判定为收缩")
	}
}

func TestInPrefixes(t *testing.T) {
	ps := []netip.Prefix{netip.MustParsePrefix("192.168.1.0/24")}
	if !inPrefixes(netip.MustParseAddr("192.168.1.9"), ps) || inPrefixes(netip.MustParseAddr("10.0.0.1"), ps) {
		t.Error("范围判断错误")
	}
}
