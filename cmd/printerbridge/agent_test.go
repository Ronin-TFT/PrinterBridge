package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentCLI(t *testing.T) {
	dir := t.TempDir()
	if code, _, _ := runArgs("agent"); code != exitUsage {
		t.Errorf("没有子命令：%d", code)
	}
	if code, _, e := runArgs("agent", "enroll", "-state-dir", dir, "-server", "http://h:8787"); code != exitUsage || !strings.Contains(e, "HTTPS") {
		t.Errorf("非 HTTPS 服务器应拒绝：%d %s", code, e)
	}
	if code, _, e := runArgs("agent", "enroll", "-state-dir", dir, "-server", "https://h:8787", "abcd-1234"); code != exitUsage || !strings.Contains(e, "命令行参数") {
		t.Errorf("注册码不能来自命令行：%d %s", code, e)
	}
	if code, _, e := runArgs("agent", "enroll", "-state-dir", dir, "-server", "https://h:8787", "-server-fingerprint", "sha256:00"); code != exitUsage || !strings.Contains(e, "指纹") {
		t.Errorf("指纹格式错误：%d %s", code, e)
	}
	if code, _, e := runArgs("agent", "status", "-state-dir", filepath.Join(dir, "none")); code != exitFail || !strings.Contains(e, "还没有注册") {
		t.Errorf("未注册：%d %s", code, e)
	}
	if code, _, e := runArgs("agent", "run", "-state-dir", dir, "-cups", "http://192.168.1.2:631"); code != exitUsage || !strings.Contains(e, "本机地址") {
		t.Errorf("CUPS 只能是本机地址：%d %s", code, e)
	}
}
