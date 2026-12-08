package snmp

import (
	"slices"
	"testing"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

func TestFaultsFromErrorState(t *testing.T) {
	// 第 1 位缺纸、第 5 位卡纸、第 13 位进纸盒为空（与缺纸合并）、第 3 位墨粉用尽（不算故障）
	b := []byte{0b0101_0100, 0b0000_0100}
	got := FaultsFromErrorState(b)
	want := []string{model.FaultPaperEmpty, model.FaultJam}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if FaultsFromErrorState(nil) != nil {
		t.Fatal("空位图不应有故障")
	}
}
