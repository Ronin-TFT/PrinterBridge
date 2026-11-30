package main

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestSimulateCommand(t *testing.T) {
	if code, _, _ := runArgs("simulate"); code != exitUsage {
		t.Fatalf("没有参数应为用法错误：%d", code)
	}
	if code, _, _ := runArgs("simulate", t.TempDir()); code != exitFail {
		t.Fatalf("空目录应失败：%d", code)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var o, e syncBuf
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"simulate", "-listen", "127.0.0.1:0", "../../testdata/snmprec"}, &o, &e)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(o.String(), "SNMP 模拟器已启动") {
		if time.Now().After(deadline) {
			t.Fatalf("模拟器没有启动：%s %s", o.String(), e.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(o.String(), "pantum-mono") || !strings.Contains(o.String(), "hp-color-laser") {
		t.Fatalf("应列出全部 community：%s", o.String())
	}
	cancel()
	select {
	case code := <-done:
		if code != exitOK {
			t.Fatalf("Ctrl+C 后应正常退出：%d %s", code, e.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("取消后没有退出")
	}
}
