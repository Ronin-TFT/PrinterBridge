package server

import (
	"net/http/httptest"
	"testing"
)

func init() { checkHost = false } // 其他测试用 httptest 的默认 Host（example.com）

// 只监听本机时，外部名称的 Host（DNS 重绑定）被拒绝。
func TestHostCheckLoopback(t *testing.T) {
	checkHost = true
	defer func() { checkHost = false }()
	a := &App{}
	a.cfg.Server.Listen = "127.0.0.1:8787"
	for host, want := range map[string]bool{
		"127.0.0.1:8787": true, "localhost:8787": true, "[::1]:8787": true, "app.localhost": true,
		"evil.example.com:8787": false, "192.168.1.5:8787": false,
	} {
		if got := a.hostAllowed(host); got != want {
			t.Errorf("hostAllowed(%q) = %v", host, got)
		}
	}
	a.cfg.Server.Listen = "0.0.0.0:8787"
	if !a.hostAllowed("printers.corp.example") {
		t.Error("LAN listen should not restrict Host")
	}
	rec := httptest.NewRecorder()
	a.cfg.Server.Listen = "127.0.0.1:8787"
	a.secure(nil).ServeHTTP(rec, httptest.NewRequest("GET", "http://evil.example/", nil))
	if rec.Code != 421 {
		t.Errorf("status %d", rec.Code)
	}
}
