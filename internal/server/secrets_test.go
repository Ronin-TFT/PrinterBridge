package server

import (
	"testing"
)

func TestSecretsKeyMissing(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	a, err := New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	// 密钥文件丢失但数据库已有加密数据：必须报错，不能悄悄生成新密钥
	if err := removeFile(cfg.Storage.KeyFile); err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()}); err == nil {
		t.Fatal("密钥丢失时应报错")
	}
}
