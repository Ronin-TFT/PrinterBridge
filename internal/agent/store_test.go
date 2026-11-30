package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestStoreKeyPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix 权限")
	}
	s := &Store{Dir: filepath.Join(t.TempDir(), "st")}
	if err := s.SaveEnrollment(Config{Server: "https://h:1", AgentID: "ag_1"}, "secret"); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(filepath.Join(s.Dir, keyFile))
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("密钥文件权限：%o", fi.Mode().Perm())
	}
	if k, err := s.LoadKey(); err != nil || k != "secret" {
		t.Fatal(k, err)
	}
	_ = os.Chmod(filepath.Join(s.Dir, keyFile), 0o644)
	if _, err := s.LoadKey(); err == nil {
		t.Fatal("其他用户可读的密钥文件应拒绝")
	}
	st, err := s.LoadState("ag_other")
	if err != nil || st.NextSeq != 1 || st.AgentID != "ag_other" {
		t.Fatal("其他注册的状态应丢弃")
	}
}
