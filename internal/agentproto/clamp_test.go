package agentproto

import "testing"

func TestClampLevel(t *testing.T) {
	for in, want := range map[int]int{-5: -2, 2147483647: -2, -3: -3, 0: 0, 80: 80, 1 << 30: 1 << 30} {
		if got := ClampLevel(in); got != want {
			t.Errorf("ClampLevel(%d) = %d, want %d", in, got, want)
		}
	}
}
