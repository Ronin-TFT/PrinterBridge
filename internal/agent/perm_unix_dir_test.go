//go:build unix

package agent

import (
	"os"
	"path/filepath"
	"testing"
)

// 系统目录的符号链接和相对路径也要拒绝。
func TestCheckDirOwnerRejectsSystemAliases(t *testing.T) {
	link := filepath.Join(t.TempDir(), "state")
	if err := os.Symlink("/etc", link); err != nil {
		t.Skip(err)
	}
	fi, err := os.Stat(link)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkDirOwner(link, fi); err == nil {
		t.Error("symlink to /etc accepted")
	}
	wd, _ := os.Getwd()
	defer os.Chdir(wd)
	if err := os.Chdir("/"); err != nil {
		t.Fatal(err)
	}
	fi, _ = os.Stat(".")
	if err := checkDirOwner(".", fi); err == nil {
		t.Error("relative path to / accepted")
	}
	own := t.TempDir()
	fi, _ = os.Stat(own)
	if err := checkDirOwner(own, fi); err != nil {
		t.Errorf("own dir rejected: %v", err)
	}
}
