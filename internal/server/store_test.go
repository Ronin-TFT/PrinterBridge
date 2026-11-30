package server

import (
	"path/filepath"
	"testing"
)

func TestStoreLock(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.db")
	s, err := OpenStore(p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := OpenStore(p); err == nil {
		t.Fatal("数据库已被占用时应报错")
	}
}
