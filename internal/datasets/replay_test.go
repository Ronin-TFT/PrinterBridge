package datasets

import (
	"context"
	"encoding/json"
	"net"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/profile"
	"github.com/Ronin-TFT/PrinterBridge/internal/simulate"
)

// TestReplayOverUDP 用内置模拟器把每份录制数据当作一台真机，走完整的网络采集流程
// （SNMP 遍历、GetBulk、品牌私有 OID 读取），结果必须与离线解析一致。
func TestReplayOverUDP(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	reg := profile.MustDefault()
	all, _ := files(t)
	names := make([]string, 0, len(all))
	for n := range all {
		names = append(names, n)
	}
	sort.Strings(names)

	var devs []*simulate.Device
	for _, n := range names {
		d, err := simulate.Load(all[n])
		if err != nil {
			t.Fatal(err)
		}
		devs = append(devs, d)
	}
	agent, err := simulate.NewAgent(devs)
	if err != nil {
		t.Fatal(err)
	}
	addr, err := agent.Listen("127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = agent.Serve(ctx) }()

	for _, n := range names {
		t.Run(n, func(t *testing.T) {
			v := load(t, all[n])
			want := summarize(reg, v)

			o := collector.DefaultOptions()
			o.Profiles = reg
			o.DisableIPP = true
			o.DeviceTimeout = 20 * time.Second
			o.SNMP.Port = uint16(addr.(*net.UDPAddr).Port)
			o.SNMP.Community = n
			o.SNMP.Timeout = 2 * time.Second
			p, err := collector.Collect(ctx, "127.0.0.1", o)
			if !want.IsPrinter {
				if err == nil {
					t.Fatalf("没有打印机 MIB 数据，采集应失败")
				}
				return
			}
			if err != nil {
				t.Fatalf("采集失败：%v", err)
			}
			if p.CollectError != "" {
				t.Fatalf("采集不完整：%s", p.CollectError)
			}
			got := summarizePrinter(true, p)
			if !reflect.DeepEqual(got, want) {
				gb, _ := json.MarshalIndent(got, "", "  ")
				wb, _ := json.MarshalIndent(want, "", "  ")
				t.Errorf("网络采集与离线解析不一致\n网络：%s\n离线：%s", gb, wb)
			}
		})
	}
}
