//go:build !unix

package server

// canCreateIn 在 Windows 上不预先检查：目录权限由 service install 设置的访问控制列表决定，
// 无法在不创建文件的情况下可靠判断；有问题时服务启动日志会给出具体原因。
func canCreateIn(string) error { return nil }
