//go:build unix

package server

import (
	"fmt"
	"os"
	"syscall"
)

// keyFileProblem 检查密钥文件是否只有所有者能访问、并属于当前运行的账号；没问题时返回空字符串。
// 文件不存在或无法读取状态时也返回空字符串（由其他检查报告）。
func keyFileProblem(path string) string {
	fi, err := os.Stat(path)
	if err != nil || path == "" {
		return ""
	}
	if p := fi.Mode().Perm(); p&0o077 != 0 {
		return fmt.Sprintf("%s 的权限是 %o，其他用户也能读取，请改为 600（chmod 600 %s）", path, p, path)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() {
		return fmt.Sprintf("%s 不属于当前运行的账号", path)
	}
	return ""
}
