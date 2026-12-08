//go:build windows

package agent

import (
	"errors"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// keySDDL：受保护的访问控制列表（不继承上级目录的权限），只允许 SYSTEM 和 Administrators 访问。
// 所有者设为 Administrators：普通用户预先创建的目录或文件，所有者仍保留隐含的修改权限（WRITE_DAC），
// 只换访问控制列表不够。
const keySDDL = "O:BAD:P(A;;FA;;;SY)(A;;FA;;;BA)"

// dirSDDL：状态目录同样只允许 SYSTEM 和 Administrators，并由其中新建的文件继承
// （密钥先写入临时文件再改名，改名前也不会被其他用户读取）。
const dirSDDL = "O:BAD:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"

// protectDir 设置状态目录的访问控制。
func protectDir(path string) error { return setDACL(path, dirSDDL) }

// checkDirOwner 在 Windows 上不检查：protectDir 会把所有者改为 Administrators。
func checkDirOwner(string, os.FileInfo) error { return nil }

// protectKey 把密钥文件的访问控制设为只允许 SYSTEM 和 Administrators。
func protectKey(path string) error { return setDACL(path, keySDDL) }

func setDACL(path, sddl string) error {
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		owner, nil, dacl, nil)
}

// checkKey 启动时检查密钥文件的访问控制：必须有受保护的访问控制列表，且只允许 SYSTEM 和 Administrators。
func checkKey(path string) error {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return ErrNotEnrolled
	} else if err != nil {
		return err
	}
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return fmt.Errorf("无法读取密钥文件的访问权限：%w", err)
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return fmt.Errorf("密钥文件 %s 没有访问控制列表，所有用户都能读取", path)
	}
	ctl, _, err := sd.Control()
	if err != nil || ctl&windows.SE_DACL_PROTECTED == 0 {
		return fmt.Errorf("密钥文件 %s 继承了上级目录的权限，请重新注册或只允许 SYSTEM 和 Administrators 访问", path)
	}
	sy, _ := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	ba, _ := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return fmt.Errorf("无法读取密钥文件的访问权限：%w", err)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			continue // 拒绝类条目只会收紧权限
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !(sy != nil && sid.Equals(sy)) && !(ba != nil && sid.Equals(ba)) {
			return fmt.Errorf("密钥文件 %s 允许 %s 访问。只应允许 SYSTEM 和 Administrators", path, sid.String())
		}
	}
	return nil
}
