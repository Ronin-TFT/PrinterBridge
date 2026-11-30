package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	bolt "go.etcd.io/bbolt"
)

func TestRotateKey(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	open := func() *App {
		t.Helper()
		a, err := New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	a := open()
	c := mkCred(t, a, Credential{Name: "e", Kind: CredHTTPBasic, Username: "u"}, map[string]string{"password": "pw-before-rotate"})
	ch := Channel{ID: newID("ch"), Name: "w", Kind: "webhook", Enabled: true}
	var err error
	if ch.URLEnc, err = a.sec.Seal("https://hooks.example/x", "channel/"+ch.ID+"/url"); err != nil {
		t.Fatal(err)
	}
	if err := a.st.Update(func(tx *bolt.Tx) error { return putJSON(tx, bChannels, ch.ID, ch) }); err != nil {
		t.Fatal(err)
	}
	if _, err := RotateKey(cfg); err == nil {
		t.Fatal("服务运行中（数据库被锁）时应拒绝")
	}
	a.Close()
	oldKey, _ := os.ReadFile(cfg.Storage.KeyFile)

	res, err := RotateKey(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if res.Resealed < 2 || res.OldKey == "" {
		t.Fatalf("result: %+v", res)
	}
	if b, _ := os.ReadFile(res.OldKey); string(b) != string(oldKey) {
		t.Fatal("旧密钥备份不对")
	}
	if b, _ := os.ReadFile(cfg.Storage.KeyFile); string(b) == string(oldKey) {
		t.Fatal("密钥未更换")
	}
	a = open()
	var got Credential
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bCreds, c.ID, &got) })
	if v, err := a.openSecret(&got, "password"); err != nil || v != "pw-before-rotate" {
		t.Fatalf("凭据: %q %v", v, err)
	}
	var gch Channel
	_ = a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bChannels, ch.ID, &gch) })
	if v, err := a.sec.Open(gch.URLEnc, "channel/"+ch.ID+"/url"); err != nil || v != "https://hooks.example/x" {
		t.Fatalf("渠道: %q %v", v, err)
	}
	a.Close()

	// 中断在最后改名之前：启动拒绝，再运行一次完成
	pending := pendingKeyPath(cfg.Storage.KeyFile)
	if err := os.Rename(cfg.Storage.KeyFile, pending); err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()}); err == nil || !strings.Contains(err.Error(), "rotate-key") {
		t.Fatalf("应提示完成更换: %v", err)
	}
	res, err = RotateKey(cfg)
	if err != nil || !res.Completed {
		t.Fatalf("完成更换: %+v %v", res, err)
	}
	open().Close()

	// 中断在提交之前：留下的 .new 与数据库不匹配，丢弃后重新更换
	if err := writeKeyFile(pending, make([]byte, 32)); err != nil {
		t.Fatal(err)
	}
	if res, err = RotateKey(cfg); err != nil || res.Completed {
		t.Fatalf("重新更换: %+v %v", res, err)
	}
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Fatal(".new 应已改名")
	}
	if olds, _ := filepath.Glob(cfg.Storage.KeyFile + ".old-*"); len(olds) != 2 {
		t.Fatalf("两次更换应各留一个旧密钥: %v", olds)
	}
	open().Close()

	// 换成错误的密钥：启动拒绝
	olds, _ := filepath.Glob(cfg.Storage.KeyFile + ".old-*")
	if len(olds) == 0 {
		t.Fatal("缺少旧密钥备份")
	}
	os.Remove(cfg.Storage.KeyFile)
	b, _ := os.ReadFile(olds[0])
	_ = os.WriteFile(cfg.Storage.KeyFile, b, 0o600)
	if _, err := New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()}); err == nil || !strings.Contains(err.Error(), "不匹配") {
		t.Fatalf("错误密钥应拒绝启动: %v", err)
	}
}
