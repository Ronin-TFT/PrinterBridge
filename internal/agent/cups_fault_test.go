package agent

import (
	"fmt"
	"slices"
	"testing"

	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
)

func reasonAttrs(reasons ...string) ipp.Attributes {
	a := ipp.Attributes{"printer-name": {{Tag: ipp.TagKeyword, Str: "office", Valid: true}}}
	for _, r := range reasons {
		a["printer-state-reasons"] = append(a["printer-state-reasons"], ipp.Value{Tag: ipp.TagKeyword, Str: r, Valid: true})
	}
	return a
}

// 状态原因：读不到这个属性时标记不完整；太多时故障原因优先保留。
func TestCupsReasonsCompleteness(t *testing.T) {
	q, ok := cupsQueue(reasonAttrs())
	if !ok || !slices.Contains(q.Reasons, agentproto.ReasonsIncomplete) {
		t.Fatalf("读不到状态原因应标记不完整：%v", q.Reasons)
	}
	q, _ = cupsQueue(reasonAttrs("none"))
	if len(q.Reasons) != 0 {
		t.Fatalf("none 表示没有问题：%v", q.Reasons)
	}
	var many []string
	for i := range 40 {
		many = append(many, fmt.Sprintf("vendor-%d-warning", i))
	}
	many = append(many, "media-jam-error")
	q, _ = cupsQueue(reasonAttrs(many...))
	if len(q.Reasons) > agentproto.MaxReasons || !slices.Contains(q.Reasons, "media-jam-error") ||
		slices.Contains(q.Reasons, agentproto.ReasonsIncomplete) {
		t.Fatalf("应保留卡纸原因且不标记不完整：%d %v", len(q.Reasons), q.Reasons[:3])
	}
}
