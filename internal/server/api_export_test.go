package server

import (
	"testing"
)

func TestCSVCell(t *testing.T) {
	for in, want := range map[string]string{"=1+1": "'=1+1", " @cmd": "' @cmd", "-5": "'-5", "HP": "HP", "": ""} {
		if got := csvCell(in); got != want {
			t.Errorf("csvCell(%q)=%q，期望 %q", in, got, want)
		}
	}
}
