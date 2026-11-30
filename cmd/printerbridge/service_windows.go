//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/Ronin-TFT/PrinterBridge/internal/server"
)

// 目录权限（受保护，不继承上级目录）：
//   - 网页服务的配置、数据、日志目录：SYSTEM、Administrators 完全控制，LocalService 修改（0x1301bf）
//   - 客户端的日志目录：只有 SYSTEM、Administrators
const (
	serveDirSDDL = "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1301bf;;;LS)"
	adminDirSDDL = "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
	localService = `NT AUTHORITY\LocalService`
)

func programData() string {
	if pd := os.Getenv("ProgramData"); pd != "" {
		return pd
	}
	return `C:\ProgramData`
}

func serviceLogDir(name string) string {
	return filepath.Join(programData(), "PrinterBridge", "logs", name)
}

func protectDir(path, sddl string) error {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}

// serveDirs 返回网页服务需要读写的目录（配置、数据、主密钥、证书所在目录）。
func serveDirs(inner []string) ([]string, error) {
	var cfgFile string
	for i, a := range inner {
		if (a == "-config" || a == "--config") && i+1 < len(inner) {
			cfgFile = inner[i+1]
		} else if v, ok := strings.CutPrefix(a, "-config="); ok {
			cfgFile = v
		} else if v, ok := strings.CutPrefix(a, "--config="); ok {
			cfgFile = v
		}
	}
	cfg, err := server.LoadConfigFile(cfgFile, server.DefaultConfig())
	if err != nil {
		return nil, fmt.Errorf("读取配置失败：%w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	dirs := []string{filepath.Dir(cfgFile), cfg.Storage.DataDir}
	if cfg.Storage.KeyFile != "" {
		dirs = append(dirs, filepath.Dir(cfg.Storage.KeyFile))
	}
	if cfg.TLS() {
		dirs = append(dirs, filepath.Dir(cfg.Server.TLSCert), filepath.Dir(cfg.Server.TLSKey))
	}
	if cfg.ProfilesDir != "" {
		dirs = append(dirs, cfg.ProfilesDir)
	}
	var out []string
	for _, d := range dirs {
		d = filepath.Clean(d)
		if !filepath.IsAbs(d) {
			return nil, fmt.Errorf("配置里的路径 %s 不是完整路径；服务的工作目录是系统目录，请使用完整路径", d)
		}
		dup := false
		for _, o := range out {
			if strings.EqualFold(o, d) {
				dup = true
			}
		}
		if !dup {
			out = append(out, d)
		}
	}
	return out, nil
}

func serviceInstall(name, role string, inner []string, stdout io.Writer) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return err
	}
	var dirs []string
	if role == "serve" {
		if dirs, err = serveDirs(inner); err != nil {
			return err
		}
	}
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("无法连接服务管理器（请以管理员身份运行）：%w", err)
	}
	defer m.Disconnect()
	if s, err := m.OpenService(name); err == nil {
		s.Close()
		return fmt.Errorf("服务 %s 已经安装。要修改请先运行 printerbridge service uninstall -name %s", name, name)
	}

	// 先设好目录权限，再创建服务
	sddl, account, display, desc := adminDirSDDL, "LocalSystem", "PrinterBridge 主机客户端", "上报本机（USB）打印机的状态到 PrinterBridge 服务器"
	if role == "serve" {
		sddl, account, display, desc = serveDirSDDL, localService, "PrinterBridge 打印机监控", "PrinterBridge 网页界面和自动化（轮询、告警、通知）"
	}
	for _, d := range append(dirs, serviceLogDir(name)) {
		if err := protectDir(d, sddl); err != nil {
			return fmt.Errorf("设置目录 %s 的权限失败：%w", d, err)
		}
	}
	args := append([]string{"service", "run", "-name", name, "--"}, inner...)
	s, err := m.CreateService(name, exe, mgr.Config{
		DisplayName:      display,
		Description:      desc,
		StartType:        mgr.StartAutomatic,
		DelayedAutoStart: true,
		ServiceStartName: account,
	}, args...)
	if err != nil {
		return fmt.Errorf("创建服务失败：%w", err)
	}
	defer s.Close()
	actions := []mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 60 * time.Second},
	}
	if err := s.SetRecoveryActions(actions, 24*3600); err != nil {
		return fmt.Errorf("设置自动重启失败：%w", err)
	}
	if err := s.SetRecoveryActionsOnNonCrashFailures(true); err != nil {
		return fmt.Errorf("设置自动重启失败：%w", err)
	}
	fmt.Fprintf(stdout, "已安装服务 %s（%s，以 %s 运行）。\n程序：%s\n日志：%s\n", name, display, account, exe, serviceLogDir(name))
	if pf := os.Getenv("ProgramFiles"); pf != "" && !strings.HasPrefix(strings.ToLower(exe), strings.ToLower(pf)+`\`) {
		fmt.Fprintf(stdout, "提示：建议把 printerbridge.exe 放在 %s\\PrinterBridge 下（普通用户不能修改的位置），再重新安装服务。\n", pf)
	}
	fmt.Fprintf(stdout, "启动：printerbridge service start -name %s\n", name)
	return nil
}

func serviceControl(sub, name string, stdout io.Writer) error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("无法连接服务管理器（请以管理员身份运行）：%w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		return fmt.Errorf("找不到服务 %s", name)
	}
	defer s.Close()
	switch sub {
	case "start":
		if err := s.Start(); err != nil {
			return fmt.Errorf("启动失败：%w", err)
		}
		fmt.Fprintf(stdout, "已启动 %s。日志：%s\n", name, serviceLogDir(name))
		return waitState(s, svc.Running, 20*time.Second, stdout)
	case "stop":
		if _, err := s.Control(svc.Stop); err != nil {
			return fmt.Errorf("停止失败：%w", err)
		}
		return waitState(s, svc.Stopped, 30*time.Second, stdout)
	case "uninstall":
		if st, err := s.Query(); err == nil && st.State != svc.Stopped {
			_, _ = s.Control(svc.Stop)
			_ = waitState(s, svc.Stopped, 30*time.Second, io.Discard)
		}
		if err := s.Delete(); err != nil {
			return fmt.Errorf("删除服务失败：%w", err)
		}
		fmt.Fprintf(stdout, "已删除服务 %s（配置、数据和日志都保留）。\n", name)
		return nil
	case "status":
		st, err := s.Query()
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "服务 %s：%s\n", name, stateName(st.State))
		if st.State == svc.Stopped {
			if note, err := os.ReadFile(filepath.Join(serviceLogDir(name), "stopped-reason.txt")); err == nil {
				fmt.Fprintf(stdout, "上次停止原因：%s\n", strings.TrimSpace(string(note)))
			}
		}
		fmt.Fprintf(stdout, "日志：%s\n", serviceLogDir(name))
		return nil
	}
	return nil
}

func waitState(s *mgr.Service, want svc.State, timeout time.Duration, stdout io.Writer) error {
	deadline := time.Now().Add(timeout)
	for {
		st, err := s.Query()
		if err != nil {
			return err
		}
		if st.State == want {
			fmt.Fprintf(stdout, "当前状态：%s\n", stateName(st.State))
			return nil
		}
		if want == svc.Running && st.State == svc.Stopped {
			return errors.New("服务启动后又停止了，请查看日志")
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("等待超时，当前状态：%s", stateName(st.State))
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func stateName(s svc.State) string {
	switch s {
	case svc.Stopped:
		return "已停止"
	case svc.StartPending:
		return "正在启动"
	case svc.StopPending:
		return "正在停止"
	case svc.Running:
		return "运行中"
	}
	return fmt.Sprint(s)
}

// serviceRun 在服务管理器中运行命令。
func serviceRun(name string, inner []string) error {
	isSvc, err := svc.IsWindowsService()
	if err != nil {
		return err
	}
	if !isSvc {
		return usageErr("service run 由 Windows 服务管理器调用，请改用 printerbridge service start -name %s", name)
	}
	dir := serviceLogDir(name)
	lw, err := newRotatingLog(filepath.Join(dir, name+".log"), 10<<20, 3)
	if err != nil {
		return err
	}
	defer lw.Close()
	_ = os.Remove(filepath.Join(dir, "stopped-reason.txt"))
	return svc.Run(name, &svcHandler{name: name, inner: inner, log: lw, dir: dir})
}

type svcHandler struct {
	name  string
	inner []string
	log   io.Writer
	dir   string
}

func (h *svcHandler) Execute(_ []string, req <-chan svc.ChangeRequest, st chan<- svc.Status) (bool, uint32) {
	st <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	fmt.Fprintf(h.log, "%s 服务启动：printerbridge %s\n", time.Now().Format(time.DateTime), strings.Join(h.inner, " "))
	go func() { done <- run(ctx, h.inner, h.log, h.log) }()
	st <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				st <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				st <- svc.Status{State: svc.StopPending, WaitHint: 25000}
				cancel()
				select {
				case <-done:
				case <-time.After(20 * time.Second):
					fmt.Fprintln(h.log, "停止超时，强制退出")
				}
				fmt.Fprintf(h.log, "%s 服务已停止\n", time.Now().Format(time.DateTime))
				return false, 0
			}
		case code := <-done:
			switch code {
			case exitOK, exitInterrupted:
				return false, 0
			case exitReenroll:
				// 客户端密钥已被吊销：正常停止，服务管理器不会自动重启
				msg := "客户端密钥已被服务器拒绝，需要重新注册：printerbridge agent enroll -force …，然后启动服务"
				fmt.Fprintln(h.log, msg)
				_ = os.WriteFile(filepath.Join(h.dir, "stopped-reason.txt"), []byte(msg+"\n"), 0o600)
				return false, 0
			default:
				fmt.Fprintf(h.log, "%s 运行失败（退出码 %d），服务管理器将自动重启\n", time.Now().Format(time.DateTime), code)
				return true, uint32(code)
			}
		}
	}
}

// rotatingLog 是按大小轮换的日志文件：超过 max 字节时改名为 .1（原 .1 改为 .2 …），最多保留 keep 个旧文件。
type rotatingLog struct {
	mu   sync.Mutex
	path string
	max  int64
	keep int
	f    *os.File
	size int64
}

func newRotatingLog(path string, max int64, keep int) (*rotatingLog, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	l := &rotatingLog{path: path, max: max, keep: keep}
	return l, l.open()
}

func (l *rotatingLog) open() error {
	f, err := os.OpenFile(l.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	l.f, l.size = f, fi.Size()
	return nil
}

func (l *rotatingLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.size+int64(len(p)) > l.max && l.size > 0 {
		l.f.Close()
		for i := l.keep - 1; i >= 1; i-- {
			_ = os.Rename(fmt.Sprintf("%s.%d", l.path, i), fmt.Sprintf("%s.%d", l.path, i+1))
		}
		_ = os.Rename(l.path, l.path+".1")
		if err := l.open(); err != nil {
			return 0, err
		}
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	return n, err
}

func (l *rotatingLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.Close()
}
