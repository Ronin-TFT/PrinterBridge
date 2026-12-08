//go:build unix

package server

import (
	"os"
	"path/filepath"
	"testing"
)

func TestKeyFileProblem(t *testing.T) {
	p := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := keyFileProblem(p); got != "" {
		t.Errorf("0600: %q", got)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := keyFileProblem(p); got == "" {
		t.Error("0644 not reported")
	}
	if got := keyFileProblem(filepath.Join(t.TempDir(), "missing")); got != "" {
		t.Errorf("missing: %q", got)
	}
}
