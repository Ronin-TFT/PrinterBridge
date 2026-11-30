package agent

import (
	"os"
	"path/filepath"
	"strings"
)

// sysfsIDs 读取 Linux 的 /sys/class/usbmisc/lp*/device/ieee1284_id（只读元数据，不打开打印数据流）。
// 其他系统或没有这些文件时返回空。
func sysfsIDs(root string) []string {
	if root == "" {
		root = "/sys"
	}
	matches, _ := filepath.Glob(filepath.Join(root, "class", "usbmisc", "lp*", "device", "ieee1284_id"))
	var out []string
	for _, m := range matches {
		if len(out) >= 16 {
			break
		}
		f, err := os.Open(m)
		if err != nil {
			continue
		}
		buf := make([]byte, 1024)
		n, _ := f.Read(buf)
		f.Close()
		if s := strings.TrimSpace(string(buf[:n])); s != "" {
			out = append(out, s)
		}
	}
	return out
}
