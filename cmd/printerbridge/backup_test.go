package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Ronin-TFT/PrinterBridge/internal/server"
)

func TestBackupCLI(t *testing.T) {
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
	if code, _, e := runArgs("backup", "-config", cfgFile, "-out", filepath.Join(dir, "b")); code == exitOK || !strings.Contains(e, "停止服务") {
		t.Fatalf("服务运行时应失败并提示停止服务：%d %s", code, e)
	}
	a.Close()
	out := filepath.Join(dir, "b")
	if code, o, e := runArgs("backup", "-config", cfgFile, "-out", out); code != exitOK || !strings.Contains(o, "master.key") {
		t.Fatalf("备份失败：%d %s %s", code, o, e)
	}
	if code, o, e := runArgs("backup", "verify", "-config", cfgFile, out); code != exitOK || !strings.Contains(o, "与备份匹配") {
		t.Fatalf("检查失败：%d %s %s", code, o, e)
	}
	old := stdin
	defer func() { stdin = old }()
	stdin = strings.NewReader("no\n")
	if code, _, _ := runArgs("backup", "restore", "-config", cfgFile, out); code == exitOK {
		t.Fatal("没有输入 yes 时不应恢复")
	}
	stdin = strings.NewReader("yes\n")
	if code, o, e := runArgs("backup", "restore", "-config", cfgFile, out); code != exitOK || !strings.Contains(o, "before-restore") {
		t.Fatalf("恢复失败：%d %s %s", code, o, e)
	}
	// 升级脚本用的 -pre-upgrade：标准输出只有备份目录
	code, o, e := runArgs("backup", "-config", cfgFile, "-pre-upgrade")
	if got := strings.TrimSpace(o); code != exitOK || !strings.Contains(got, "pre-upgrade-") || strings.Contains(got, "\n") {
		t.Fatalf("-pre-upgrade 输出不对：%d %q %s", code, o, e)
	} else if _, err := os.Stat(filepath.Join(got, "manifest.json")); err != nil {
		t.Fatal(err)
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "data", "printerbridge.db.before-restore-*"))
	if len(matches) != 1 {
		t.Fatalf("应保留恢复前的数据库：%v", matches)
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "printerbridge.db")); err != nil {
		t.Fatal(err)
	}
}
