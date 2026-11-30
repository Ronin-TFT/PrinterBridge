package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

// 指定打印机的轮询只读这几台：重复的只算一次，已归档、已删除的跳过，停用的照常轮询。
func TestTargetedPollReadsByID(t *testing.T) {
	a := newTestApp(t)
	recs := []PrinterRecord{
		{ID: "p_on", Address: "10.0.0.1", Enabled: true},
		{ID: "p_off", Address: "10.0.0.2", Enabled: false},
		{ID: "p_arch", Address: "10.0.0.3", Enabled: true, Archived: true},
		{ID: "p_other", Address: "10.0.0.4", Enabled: true},
	}
	if err := a.st.Update(func(tx *bolt.Tx) error {
		for _, r := range recs {
			if err := putJSON(tx, bPrinters, r.ID, r); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rj := &runningJob{job: Job{Kind: JobPoll, PrinterIDs: []string{"p_on", "p_on", "p_off", "p_arch", "p_missing"}}}
	if state, msg := a.runPoll(context.Background(), rj); state == JobFailed {
		t.Fatalf("轮询失败：%s", msg)
	}
	if rj.job.Total != 2 {
		t.Fatalf("应只轮询 p_on 和 p_off，实际 %d 台", rj.job.Total)
	}
	rj = &runningJob{job: Job{Kind: JobPoll}}
	a.runPoll(context.Background(), rj)
	if rj.job.Total != 2 { // p_on、p_other
		t.Fatalf("全部轮询应只包括启用且未归档的打印机，实际 %d 台", rj.job.Total)
	}
}

// 内部错误只返回编号，技术细节写进日志。
func TestInternalErrorHidesDetails(t *testing.T) {
	a := newTestApp(t)
	h := a.public(func(w http.ResponseWriter, r *http.Request) error {
		return errors.New("open /var/lib/printerbridge/secret.db: permission denied")
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/x", nil))
	body := rec.Body.String()
	id := rec.Header().Get("X-Request-ID")
	if rec.Code != 500 || id == "" || !strings.Contains(body, id) || strings.Contains(body, "secret.db") {
		t.Fatalf("内部错误响应不对：%d %q %s", rec.Code, id, body)
	}
	// 普通错误照常返回原因
	h = a.public(func(w http.ResponseWriter, r *http.Request) error { return badRequest("name", "名称不能为空") })
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/v1/x", nil))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "名称不能为空") || rec.Header().Get("X-Request-ID") != "" {
		t.Fatalf("普通错误不应改写：%d %s", rec.Code, rec.Body.String())
	}
}

func TestPreflight(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	r, err := Preflight(cfg, time.Now())
	if err != nil || !strings.Contains(strings.Join(r.Lines, "\n"), "首次启动时") {
		t.Fatalf("全新目录应通过检查：%v %v", err, r.Lines)
	}
	// 启动一次生成数据库和主密钥，再检查
	a, err := New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	if _, err := Preflight(cfg, time.Now()); err != nil {
		t.Fatalf("已初始化的目录应通过检查：%v", err)
	}
	// 主密钥丢失：拒绝
	bad := cfg
	bad.Storage.KeyFile = dir + "/missing.key"
	if _, err := Preflight(bad, time.Now()); err == nil || !strings.Contains(err.Error(), "主密钥") {
		t.Fatalf("有数据库但没有主密钥时应报错：%v", err)
	}
	// 证书过期：拒绝；将要过期：提醒
	tc := cfg
	tc.Server.TLSCert, tc.Server.TLSKey = dir+"/s.crt", dir+"/s.key"
	ci, err := GenerateSelfSigned(tc.Server.TLSCert, tc.Server.TLSKey, []string{"10.0.0.1"}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Preflight(tc, ci.NotAfter.Add(time.Hour)); err == nil {
		t.Fatal("证书过期时应报错")
	}
	r, err = Preflight(tc, ci.NotAfter.Add(-10*24*time.Hour))
	if err != nil || len(r.Warnings) == 0 {
		t.Fatalf("证书将要过期时应提醒：%v %v", err, r.Warnings)
	}
	// 证书和私钥不匹配：拒绝
	tc2 := tc
	if _, err := GenerateSelfSigned(dir+"/o.crt", dir+"/o.key", []string{"10.0.0.1"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	tc2.Server.TLSKey = dir + "/o.key"
	if _, err := Preflight(tc2, time.Now()); err == nil {
		t.Fatal("证书和私钥不匹配时应报错")
	}
}

// 数据目录或主密钥所在目录不可写时，检查应失败（不能等到启动时才发现）。
func TestPreflightNeedsWritableDirs(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("需要非 root 的 Unix 用户")
	}
	base := t.TempDir()
	ro := filepath.Join(base, "ro")
	if err := os.Mkdir(ro, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o700) })
	cases := map[string]Config{}
	c1 := testConfig(ro) // 已存在但不可写
	cases["只读的数据目录"] = c1
	c2 := testConfig(filepath.Join(ro, "sub", "data")) // 不存在，上级不可写
	cases["无法创建的数据目录"] = c2
	c3 := testConfig(filepath.Join(base, "data"))
	c3.Storage.KeyFile = filepath.Join(ro, "master.key") // 主密钥目录不可写
	cases["无法生成的主密钥"] = c3
	for name, c := range cases {
		if err := c.Validate(); err != nil {
			t.Fatal(err)
		}
		if _, err := Preflight(c, time.Now()); err == nil {
			t.Errorf("%s：检查应失败", name)
		}
	}
}
