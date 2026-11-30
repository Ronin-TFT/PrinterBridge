package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func runArgs(args ...string) (code int, stdout, stderr string) {
	var o, e bytes.Buffer
	code = run(context.Background(), args, &o, &e)
	return code, o.String(), e.String()
}

func TestExitCodes(t *testing.T) {
	cases := []struct {
		args []string
		want int
	}{
		{nil, exitUsage},
		{[]string{"nope"}, exitUsage},
		{[]string{"version"}, exitOK},
		{[]string{"scan", "-h"}, exitOK},
		{[]string{"scan", "-bogus"}, exitUsage},
		{[]string{"scan", "-json", "-format", "csv"}, exitUsage},
		{[]string{"scan", "-format", "xml"}, exitUsage},
		{[]string{"scan", "-cidr", "10.0.0.0/8", "-dry-run"}, exitUsage},
		{[]string{"scan", "-cidr", "10.0.0.0/24", "-interface", "eth0"}, exitUsage},
		{[]string{"scan", "extra"}, exitUsage},
		{[]string{"get"}, exitUsage},
		{[]string{"get", "-retries", "-1", "1.2.3.4"}, exitUsage},
		{[]string{"parse"}, exitUsage},
		{[]string{"parse", "does-not-exist.snmprec"}, exitFail},
	}
	for _, c := range cases {
		if got, _, errOut := runArgs(c.args...); got != c.want {
			t.Errorf("%v：退出码 %d，期望 %d（%s）", c.args, got, c.want, errOut)
		}
	}
}

func TestDryRun(t *testing.T) {
	code, out, _ := runArgs("scan", "-cidr", "192.168.1.0/24,10.0.0.5", "-dry-run")
	if code != exitOK || !strings.Contains(out, "共 255 台主机") {
		t.Errorf("code=%d out=%q", code, out)
	}
}

func TestParseFormats(t *testing.T) {
	file := "../../testdata/snmprec/hp-color-laser.snmprec"
	code, out, _ := runArgs("parse", "-format", "jsonl", file)
	if code != exitOK || strings.Count(strings.TrimSpace(out), "\n") != 0 {
		t.Fatalf("jsonl：code=%d out=%q", code, out)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("jsonl 不是合法 JSON：%v", err)
	}
	code, out, _ = runArgs("parse", "-csv", file)
	if code != exitOK || !strings.Contains(out, "\n") {
		t.Errorf("csv：code=%d", code)
	}
}

func TestEmptyJSONIsArray(t *testing.T) {
	var b bytes.Buffer
	if err := output(&b, nil, "json"); err != nil || strings.TrimSpace(b.String()) != "[]" {
		t.Errorf("got %q, %v", b.String(), err)
	}
}

// 已中断时 get 返回 130，而不是 1。
func TestGetInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var o, e bytes.Buffer
	if code := run(ctx, []string{"get", "-no-ipp", "127.0.0.1"}, &o, &e); code != exitInterrupted {
		t.Errorf("退出码 %d，期望 %d（%s）", code, exitInterrupted, e.String())
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestTableWriteError(t *testing.T) {
	if err := output(failWriter{}, nil, "table"); err == nil {
		t.Error("写入失败应返回错误")
	}
}
