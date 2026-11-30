//go:build windows

package server

import (
	"log/slog"
	"unsafe"

	"golang.org/x/sys/windows"
)

// 读取数据（FILE_READ_DATA）或包含读取的通用权限
const aclReadMask = 0x1 | windows.GENERIC_READ | windows.GENERIC_ALL

// warnDataDirACL 检查数据目录和主密钥文件的访问控制：Everyone、Users 或 Authenticated Users
// 能读取时记录警告（不阻止启动）。
func warnDataDirACL(log *slog.Logger, paths ...string) {
	var broad []*windows.SID
	for _, t := range []windows.WELL_KNOWN_SID_TYPE{windows.WinWorldSid, windows.WinBuiltinUsersSid, windows.WinAuthenticatedUserSid} {
		if sid, err := windows.CreateWellKnownSid(t); err == nil {
			broad = append(broad, sid)
		}
	}
	for _, p := range paths {
		sd, err := windows.GetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			log.Warn("无法读取访问权限", "path", p, "err", err)
			continue
		}
		dacl, _, err := sd.DACL()
		if err != nil || dacl == nil {
			log.Warn("数据文件没有访问控制列表，所有用户都能读取。请只允许 SYSTEM、Administrators 和运行服务的账号访问", "path", p)
			continue
		}
		for i := uint32(0); i < uint32(dacl.AceCount); i++ {
			var ace *windows.ACCESS_ALLOWED_ACE
			if windows.GetAce(dacl, i, &ace) != nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Mask&aclReadMask == 0 {
				continue
			}
			sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
			for _, b := range broad {
				if sid.Equals(b) {
					log.Warn("数据目录或主密钥可被普通用户读取，凭据可能泄露。请只允许 SYSTEM、Administrators 和运行服务的账号访问",
						"path", p, "group", sid.String())
				}
			}
		}
	}
}
