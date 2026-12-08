package agent

import (
	"slices"
	"strings"
	"testing"

	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
)

// 上报太大时省略状态原因，但保留与故障有关的（服务器靠它们判断卡纸是否已解除）。
func TestFitContentKeepsFaultReasons(t *testing.T) {
	var c agentproto.Content
	for i := range 200 {
		q := agentproto.Queue{Key: strings.Repeat("q", 10) + string(rune('A'+i%26)) + string(rune('a'+i/26)), Status: agentproto.StatusIdle,
			Reasons: []string{"media-jam-error", "toner-low-report"}}
		for j := range 20 {
			q.Reasons = append(q.Reasons, strings.Repeat("vendor-noise-", 8)+string(rune('a'+j))+"-warning")
		}
		c.Queues = append(c.Queues, q)
	}
	c.InventoryComplete = true
	fitContent(&c)
	if len(c.Queues) == 0 {
		t.Skip("内容仍然太大，队列被省略（本测试只关心原因的省略方式）")
	}
	for _, q := range c.Queues {
		if !slices.Equal(q.Reasons, []string{"media-jam-error"}) {
			t.Fatalf("应只保留故障原因：%v", q.Reasons)
		}
	}
}
