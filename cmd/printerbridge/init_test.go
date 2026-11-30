package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/server"
)

func TestInitAndCert(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "etc", "serve.yaml")
	data := filepath.Join(dir, "data")
	code, out, errOut := runArgs("init", "-config", cfgFile, "-data-dir", data, "-hosts", "192.168.1.10,Printers.School.LAN")
	if code != exitOK {
		t.Fatalf("init 失败：%d %s", code, errOut)
	}
	if !strings.Contains(out, "https://192.168.1.10:8787") || !strings.Contains(out, "sha256:") {
		t.Fatalf("输出里应有访问地址和指纹：%s", out)
	}
	cfg, err := server.LoadConfigFile(cfgFile, server.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil || !cfg.TLS() || cfg.Storage.DataDir != data || cfg.Server.Listen != "0.0.0.0:8787" {
		t.Fatalf("生成的配置不对：%v %+v", err, cfg)
	}
	ci, err := server.ReadCertInfo(cfg.Server.TLSCert)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(ci.Hosts, ",") != "printers.school.lan,192.168.1.10" {
		t.Fatalf("证书地址不对：%v", ci.Hosts)
	}
	if fi, _ := os.Stat(cfg.Server.TLSKey); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("私钥权限应为 0600：%v", fi.Mode())
	}
	before, _ := os.ReadFile(cfgFile)

	// 再次运行：不覆盖任何文件
	if code, out, _ = runArgs("init", "-config", cfgFile, "-hosts", "10.0.0.1"); code != exitOK || !strings.Contains(out, "不会修改") {
		t.Fatalf("重复 init 应只检查：%d %s", code, out)
	}
	after, _ := os.ReadFile(cfgFile)
	ci2, _ := server.ReadCertInfo(cfg.Server.TLSCert)
	if string(before) != string(after) || ci2.Fingerprint != ci.Fingerprint {
		t.Fatal("重复 init 不应修改配置或证书")
	}

	// 续期：指纹不变，换地址，保留旧证书
	if code, out, errOut = runArgs("cert", "renew", "-config", cfgFile, "-hosts", "192.168.1.11"); code != exitOK {
		t.Fatalf("续期失败：%d %s", code, errOut)
	}
	ci3, _ := server.ReadCertInfo(cfg.Server.TLSCert)
	if ci3.Fingerprint != ci.Fingerprint || strings.Join(ci3.Hosts, ",") != "192.168.1.11" {
		t.Fatalf("续期后指纹应不变、地址应更新：%+v", ci3)
	}
	baks, _ := filepath.Glob(cfg.Server.TLSCert + ".*.bak")
	if len(baks) != 1 {
		t.Fatalf("应保留旧证书：%v", baks)
	}
	if code, out, _ = runArgs("cert", "info", "-config", cfgFile); code != exitOK || !strings.Contains(out, ci.Fingerprint) {
		t.Fatalf("cert info 不对：%d %s", code, out)
	}

	// 只剩私钥：拒绝生成新证书
	if err := os.Remove(cfg.Server.TLSCert); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut = runArgs("init", "-config", cfgFile); code == exitOK || !strings.Contains(errOut, "只找到一个") {
		t.Fatalf("证书和私钥只剩一个时应报错：%d %s", code, errOut)
	}
}

func TestInitRefusesOrphanDatabase(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "printerbridge.db"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := runArgs("init", "-config", filepath.Join(dir, "etc", "serve.yaml"), "-data-dir", data, "-hosts", "10.0.0.1")
	if code == exitOK || !strings.Contains(errOut, "主密钥") {
		t.Fatalf("已有数据库但没有主密钥时应拒绝：%d %s", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "etc", "serve.yaml")); err == nil {
		t.Fatal("拒绝时不应生成配置文件")
	}
}

func TestRenewRejectsMismatchedKey(t *testing.T) {
	dir := t.TempDir()
	c1, k1 := filepath.Join(dir, "a.crt"), filepath.Join(dir, "a.key")
	c2, k2 := filepath.Join(dir, "b.crt"), filepath.Join(dir, "b.key")
	now := time.Now()
	if _, err := server.GenerateSelfSigned(c1, k1, []string{"10.0.0.1"}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := server.GenerateSelfSigned(c2, k2, []string{"10.0.0.2"}, now); err != nil {
		t.Fatal(err)
	}
	if _, _, err := server.RenewCert(c1, k2, nil, now); err == nil {
		t.Fatal("私钥和证书不匹配时应拒绝续期")
	}
	if _, err := server.GenerateSelfSigned(c1, filepath.Join(dir, "new.key"), []string{"10.0.0.1"}, now); err == nil {
		t.Fatal("不应覆盖已有证书")
	}
}

func TestServiceArgs(t *testing.T) {
	abs := filepath.Join(t.TempDir(), "serve.yaml")
	ok := [][]string{
		{"serve", "-config", abs},
		{"serve", "-config", abs, "-v"},
		{"agent", "run"},
		{"agent", "run", "-state-dir", abs},
	}
	for _, a := range ok {
		if _, _, err := serviceRole(a); err != nil {
			t.Errorf("%v 应允许：%v", a, err)
		}
	}
	bad := [][]string{
		nil,
		{"scan"},
		{"serve"},
		{"serve", "-config", "serve.yaml"},
		{"serve", "-config", abs, "-listen", "0.0.0.0:1"},
		{"agent", "run", "-once"},
		{"agent", "enroll"},
		{"agent", "run", "-state-dir", "rel"},
		{"serve", "-config", abs, "extra"},
	}
	for _, a := range bad {
		if _, _, err := serviceRole(a); err == nil {
			t.Errorf("%v 应拒绝", a)
		}
	}
	if code, _, _ := runArgs("service", "install", "-name", "bad name", "--", "agent", "run"); code != exitUsage {
		t.Errorf("非法服务名应为用法错误，得到 %d", code)
	}
	if code, _, _ := runArgs("service", "status"); code != exitUsage {
		t.Errorf("缺少服务名应为用法错误，得到 %d", code)
	}
}

func TestResetPasswordCLI(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "serve.yaml")
	if code, _, e := runArgs("init", "-config", cfgFile, "-data-dir", filepath.Join(dir, "data"), "-hosts", "10.0.0.1"); code != exitOK {
		t.Fatal(e)
	}
	cfg, _ := server.LoadConfigFile(cfgFile, server.DefaultConfig())
	a, err := server.New(cfg, server.Options{})
	if err != nil {
		t.Fatal(err)
	}
	tok, _ := a.SetupInfo()
	if _, err := a.Setup(tok, "admin", "0123456789ab"); err != nil {
		t.Fatal(err)
	}
	a.Close()
	old := stdin
	defer func() { stdin = old }()
	stdin = strings.NewReader("new-password-1\nother-password\n")
	if code, _, _ := runArgs("reset-password", "-config", cfgFile); code != exitUsage {
		t.Fatalf("两次输入不一致应为用法错误，得到 %d", code)
	}
	if code, _, _ := runArgs("reset-password", "-config", cfgFile, "new-password-1"); code != exitUsage {
		t.Fatalf("密码写在命令行里应拒绝，得到 %d", code)
	}
	stdin = strings.NewReader("new-password-1\nnew-password-1\n")
	if code, out, e := runArgs("reset-password", "-config", cfgFile); code != exitOK || !strings.Contains(out, "admin") {
		t.Fatalf("重设失败：%d %s %s", code, out, e)
	}
}

func TestServeCheckConfig(t *testing.T) {
	dir := t.TempDir()
	cfgFile := filepath.Join(dir, "serve.yaml")
	if code, _, e := runArgs("init", "-config", cfgFile, "-data-dir", filepath.Join(dir, "data"), "-hosts", "10.0.0.1"); code != exitOK {
		t.Fatal(e)
	}
	code, out, e := runArgs("serve", "-config", cfgFile, "-check-config")
	if code != exitOK || !strings.Contains(out, "配置检查通过") || !strings.Contains(out, "HTTPS 证书") {
		t.Fatalf("检查应通过：%d %s %s", code, out, e)
	}
	if err := os.Remove(filepath.Join(dir, "tls", "server.key")); err != nil {
		t.Fatal(err)
	}
	if code, _, e = runArgs("serve", "-config", cfgFile, "-check-config"); code == exitOK || !strings.Contains(e, "检查未通过") {
		t.Fatalf("私钥缺失时检查应失败：%d %s", code, e)
	}
}
