package main

import (
	"strings"
	"testing"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

func TestCSVCell(t *testing.T) {
	cases := map[string]string{
		"=HYPERLINK(\"http://x\")": "'=HYPERLINK(\"http://x\")",
		"  +cmd":                   "'  +cmd",
		"@SUM(A1)":                 "'@SUM(A1)",
		"-1+2":                     "'-1+2",
		"HP LaserJet":              "HP LaserJet",
		"黑色粉盒":                     "黑色粉盒",
		"":                         "",
	}
	for in, want := range cases {
		if got := cell(in); got != want {
			t.Errorf("cell(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestCSVColorEscaped(t *testing.T) {
	var buf strings.Builder
	ps := []*model.Printer{{IP: "10.0.0.1", Supplies: []model.Supply{{Name: "Toner", Color: "=1+1", Percent: 50}}}}
	if err := writeCSV(&buf, ps); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), ",=1+1,") {
		t.Errorf("颜色列未转义：%s", buf.String())
	}
}
