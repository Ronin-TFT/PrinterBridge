//go:build unix

package main

import (
	"os"
	"syscall"
)

func openOutput(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
}

// restrictOutput 在 Unix 上由 0600 权限完成。
func restrictOutput(*os.File) error { return nil }

// unsafeHandle 判断打开的文件是否有多个硬链接。
func unsafeHandle(f *os.File) (bool, error) {
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Nlink > 1, nil
}
