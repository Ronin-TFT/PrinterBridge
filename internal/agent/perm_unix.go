//go:build !windows

package agent

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// protectDir 把状态目录设为只有所有者可访问（0700）。
func protectDir(path string) error { return os.Chmod(path, 0o700) }

// protectKey 把密钥文件设为只有所有者可读写（0600）。
func protectKey(path string) error { return os.Chmod(path, 0o600) }

// checkKey 启动时检查密钥文件：不能被其他用户读写，且属于当前运行的账号。
func checkKey(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return ErrNotEnrolled
	}
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("密钥文件 %s 不是普通文件", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("密钥文件 %s 的权限是 %o，其他用户也能访问。请改为 600（chmod 600 %s）", path, fi.Mode().Perm(), path)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("密钥文件 %s 不属于当前运行的账号", path)
	}
	return nil
}
