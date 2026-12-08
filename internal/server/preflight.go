package server

import (
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/profile"
)

// PreflightReport 是启动前检查的结果（serve -check-config）。检查只读，不创建或修改任何文件。
type PreflightReport struct {
	Lines    []string // 检查通过的项目和实际使用的路径
	Warnings []string // 能启动，但建议调整
}

// Preflight 在 Validate 之后检查启动所需的文件是否可用：品牌规则、HTTPS 证书和私钥、数据目录、主密钥。
// 用服务账号运行时，同时能发现权限问题。返回的 error 表示服务无法正常启动。
func Preflight(cfg Config, now time.Time) (PreflightReport, error) {
	var r PreflightReport
	add := func(f string, a ...any) { r.Lines = append(r.Lines, fmt.Sprintf(f, a...)) }
	warn := func(f string, a ...any) { r.Warnings = append(r.Warnings, fmt.Sprintf(f, a...)) }

	add("监听地址：%s", cfg.Server.Listen)

	reg, err := profile.Load(cfg.ProfilesDir)
	if err != nil {
		return r, fmt.Errorf("加载品牌规则失败：%w", err)
	}
	extra := ""
	if cfg.ProfilesDir != "" {
		extra = "（含 " + cfg.ProfilesDir + "）"
	}
	add("品牌规则：%d 条%s", len(reg.Profiles()), extra)

	if cfg.TLS() {
		if _, err := tls.LoadX509KeyPair(cfg.Server.TLSCert, cfg.Server.TLSKey); err != nil {
			return r, fmt.Errorf("无法读取 HTTPS 证书或私钥（%s、%s）：%w", cfg.Server.TLSCert, cfg.Server.TLSKey, err)
		}
		ci, err := ReadCertInfo(cfg.Server.TLSCert)
		if err != nil {
			return r, fmt.Errorf("无法读取证书 %s：%w", cfg.Server.TLSCert, err)
		}
		add("HTTPS 证书：%s（到期 %s）", cfg.Server.TLSCert, ci.NotAfter.Local().Format("2006-01-02"))
		if p := keyFileProblem(cfg.Server.TLSKey); p != "" {
			warn("HTTPS 私钥 %s", p)
		}
		switch left := ci.NotAfter.Sub(now); {
		case left <= 0:
			return r, fmt.Errorf("HTTPS 证书已于 %s 过期，请运行 printerbridge cert renew", ci.NotAfter.Local().Format("2006-01-02"))
		case left < 30*24*time.Hour:
			warn("HTTPS 证书将在 %d 天内到期，请运行 printerbridge cert renew", int(left.Hours()/24)+1)
		}
	}

	dir := cfg.Storage.DataDir
	db := filepath.Join(dir, "printerbridge.db")
	switch fi, err := os.Stat(dir); {
	case errors.Is(err, os.ErrNotExist):
		if err := creatable(dir); err != nil {
			return r, fmt.Errorf("数据目录 %s 不存在，而且无法创建：%w", dir, err)
		}
		add("数据目录：%s（不存在，首次启动时创建）", dir)
	case err != nil:
		return r, fmt.Errorf("无法访问数据目录 %s：%w", dir, err)
	case !fi.IsDir():
		return r, fmt.Errorf("数据目录 %s 不是文件夹", dir)
	default:
		if _, err := os.ReadDir(dir); err != nil {
			return r, fmt.Errorf("无法读取数据目录 %s（服务账号是否有权限？）：%w", dir, err)
		}
		// 服务会在数据目录里新建数据库、设置令牌、备份等文件
		if err := canCreateIn(dir); err != nil {
			return r, fmt.Errorf("不能在数据目录 %s 中新建文件（服务账号是否有写权限？）：%w", dir, err)
		}
		add("数据目录：%s", dir)
	}
	dbExists := false
	if f, err := os.OpenFile(db, os.O_RDWR, 0); err == nil {
		f.Close()
		dbExists = true
		add("数据库：%s", db)
	} else if !errors.Is(err, os.ErrNotExist) {
		return r, fmt.Errorf("无法读写数据库 %s（服务账号是否有权限？）：%w", db, err)
	}

	key := cfg.Storage.KeyFile
	if _, err := os.Stat(pendingKeyPath(key)); err == nil {
		return r, errPendingRotation(key)
	}
	switch _, err := readKeyFile(key); {
	case err == nil:
		add("主密钥：%s", key)
		if p := keyFileProblem(key); p != "" {
			warn("主密钥 %s", p)
		}
	case errors.Is(err, os.ErrNotExist) && dbExists:
		return r, fmt.Errorf("已有数据库 %s，但找不到主密钥 %s：请从备份恢复主密钥，否则已保存的密码和通知地址无法解密", db, key)
	case errors.Is(err, os.ErrNotExist):
		if err := creatable(key); err != nil {
			return r, fmt.Errorf("主密钥 %s 不存在，而且无法生成：%w", key, err)
		}
		add("主密钥：%s（不存在，首次启动时生成，请单独备份）", key)
	default:
		return r, fmt.Errorf("无法读取主密钥：%w", err)
	}

	l := cfg.Limits
	if l.ScanMaxInFlight > 256 || l.ScanWorkers > 256 {
		warn("scan_workers / scan_max_in_flight 较大（%d / %d），扫描时可能占满网络或被交换机限速，一般 32 / 64 即可", l.ScanWorkers, l.ScanMaxInFlight)
	}
	if l.PollWorkers > 32 {
		warn("poll_workers 为 %d，一般 4-16 即可；过大会让打印机同时收到大量请求", l.PollWorkers)
	}
	if d := l.DeviceTimeout.D(); d > 2*time.Minute {
		warn("device_timeout 为 %s，关机的打印机每次都要等这么久才判定失败，一般 30s 即可", d)
	}
	if l.ScanTimeout.D() < 2*l.DeviceTimeout.D() {
		warn("scan_timeout（%s）不到 device_timeout（%s）的两倍，扫描可能在读完设备前超时", l.ScanTimeout.D(), l.DeviceTimeout.D())
	}
	return r, nil
}

// creatable 检查不存在的路径 p 能否被创建：找到最近一级已存在的上级目录，检查能否在其中新建。
func creatable(p string) error {
	dir := filepath.Dir(filepath.Clean(p))
	for {
		fi, err := os.Stat(dir)
		if err == nil {
			if !fi.IsDir() {
				return fmt.Errorf("%s 不是文件夹", dir)
			}
			if err := canCreateIn(dir); err != nil {
				return fmt.Errorf("没有在 %s 中新建文件的权限（服务账号是否有写权限？）：%w", dir, err)
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return err
		}
		dir = parent
	}
}
