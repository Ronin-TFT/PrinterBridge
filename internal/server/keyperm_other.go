//go:build !unix

package server

// keyFileProblem 在 Windows 上由安装时设置的 ACL 保护（见 acl_windows.go），这里不检查。
func keyFileProblem(string) string { return "" }
