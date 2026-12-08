package ipp

import (
	"slices"
	"testing"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

func TestFaultsFromReasons(t *testing.T) {
	got := FaultsFromReasons([]string{"media-jam-error", "media-empty-report", "cover-open-warning", "door-open", "toner-low", "none"})
	want := []string{model.FaultJam, model.FaultDoorOpen}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v（-report 只是提示，不算故障）", got, want)
	}
}
