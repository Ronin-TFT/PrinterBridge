//go:build windows

package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// openOutput 打开或新建文件，不跟随符号链接等重解析点：路径在检查后被换成链接时，
// 打开的是链接本身，随后由 unsafeHandle 拒绝。
func openOutput(path string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(p,
		windows.GENERIC_READ|windows.GENERIC_WRITE|windows.WRITE_DAC,
		windows.FILE_SHARE_READ, nil, windows.OPEN_ALWAYS,
		windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

// outputSDDL：受保护的访问控制列表，只允许文件所有者、SYSTEM 和 Administrators 访问
// （0600 在 Windows 上不限制读取，导出文件会继承所在目录可能很宽的权限）。
const outputSDDL = "D:P(A;;FA;;;OW)(A;;FA;;;SY)(A;;FA;;;BA)"

// restrictOutput 通过已打开的句柄设置访问控制（不按路径重新查找）。
func restrictOutput(f *os.File) error {
	sd, err := windows.SecurityDescriptorFromString(outputSDDL)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}

// unsafeHandle 判断打开的文件是否有多个硬链接或是重解析点（链接）。
func unsafeHandle(f *os.File) (bool, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info); err != nil {
		return false, err
	}
	return info.NumberOfLinks > 1 || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0, nil
}
