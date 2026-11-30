//go:build !windows

package server

import (
	"log/slog"
	"os"
)

// warnDataDirACL 检查数据目录和主密钥文件的权限：组或其他用户能访问时记录警告（不阻止启动）。
func warnDataDirACL(log *slog.Logger, paths ...string) {
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		if fi.Mode().Perm()&0o077 != 0 {
			log.Warn("数据目录或主密钥可被其他用户访问，凭据可能泄露。建议改为只有运行服务的账号可访问（目录 0700、密钥 0600）",
				"path", p, "mode", fi.Mode().Perm().String())
		}
	}
}
