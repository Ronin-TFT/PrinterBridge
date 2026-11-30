//go:build !windows

package main

import (
	"errors"
	"io"
)

var errNotWindows = errors.New("service 命令只用于 Windows。Linux 请使用安装包里的 scripts/install-linux.sh 安装 systemd 服务")

func serviceInstall(name, role string, inner []string, stdout io.Writer) error { return errNotWindows }
func serviceControl(sub, name string, stdout io.Writer) error                  { return errNotWindows }
func serviceRun(name string, inner []string) error                             { return errNotWindows }
