//go:build !windows

package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// protectDir 把状态目录设为只有所有者可访问（0700）。
func protectDir(path string) error { return os.Chmod(path, 0o700) }

// checkDirOwner 检查已有的状态目录属于当前运行的账号，并且不是系统目录。
func checkDirOwner(path string, fi os.FileInfo) error {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("状态目录 %s 已存在且不属于当前运行的账号，请换一个目录或先改正所有者", path)
	}
	// 按绝对路径并解析符号链接后再比较：相对路径（如在 /etc 中用 -state-dir .）和指向系统目录的链接同样拒绝
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	cands := []string{abs}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		cands = append(cands, r)
	}
	for _, c := range cands {
		switch c {
		case "/", "/etc", "/usr", "/var", "/var/lib", "/bin", "/sbin", "/lib", "/lib64", "/opt", "/root", "/home", "/tmp",
			"/boot", "/dev", "/proc", "/sys", "/run", "/srv", "/usr/local", "/usr/local/bin", "/usr/bin", "/usr/lib", "/var/tmp",
			"/private/etc", "/private/var", "/private/tmp":
			return fmt.Errorf("状态目录不能是系统目录 %s", c)
		}
	}
	return nil
}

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
