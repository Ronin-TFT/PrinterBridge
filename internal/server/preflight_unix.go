//go:build unix

package server

import "golang.org/x/sys/unix"

// canCreateIn 检查当前用户能否在目录 dir 中新建文件（只检查权限，不创建任何东西）。
func canCreateIn(dir string) error {
	return unix.Access(dir, unix.W_OK|unix.X_OK)
}
