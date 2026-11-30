//go:build unix

package server

import (
	"os"
	"syscall"
)

// chownLike 让 path 的属主与 ref 相同（以 root 运行恢复命令时，服务账号仍能打开恢复的数据库）。失败时忽略。
func chownLike(path, ref string) {
	fi, err := os.Stat(ref)
	if err != nil {
		return
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
		_ = os.Chown(path, int(st.Uid), int(st.Gid))
	}
}
