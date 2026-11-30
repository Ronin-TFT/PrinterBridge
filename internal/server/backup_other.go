//go:build !unix

package server

// chownLike 在 Windows 上不需要：恢复的文件继承数据目录的权限。
func chownLike(path, ref string) {}
