// printerbridge：局域网打印机发现与耗材监控命令行工具。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// version 在发布构建时通过 -ldflags "-X main.version=..." 注入。
var version = "dev"

const usage = `PrinterBridge - 局域网打印机发现与耗材监控

用法：
  printerbridge scan  [选项]        扫描网段，列出打印机及耗材余量
  printerbridge get   [选项] <IP>   读取单台打印机
  printerbridge dump  [选项] <IP>   导出原始数据（snmprec 格式，默认脱敏），用于提交适配
  printerbridge report [选项] <IP>  采集并打包一份适配数据（脱敏、核对后生成 zip），用于提交适配
  printerbridge parse [选项] <文件>  离线解析 dump 出来的 .snmprec / .ipp.json，调试品牌规则用
  printerbridge profiles [选项]     列出已加载的品牌适配规则
  printerbridge simulate [选项] <文件或目录>  用 .snmprec 录制数据模拟打印机（没有真机时测试用）
  printerbridge init [选项]         安装服务器：生成配置文件和自签名 HTTPS 证书
  printerbridge serve [选项]        启动网页界面和自动化（定时轮询、扫描、告警通知）
  printerbridge cert <info|renew>   查看或续期 HTTPS 证书
  printerbridge service <子命令>    （Windows）安装、启动、停止、卸载 Windows 服务
  printerbridge rotate-key [选项]   更换主密钥并重新加密已保存的凭据（需先停止服务）
  printerbridge reset-password     忘记管理员密码时重设（需先停止服务）
  printerbridge backup [verify|restore]  备份数据库、检查备份、从备份恢复（需先停止服务）
  printerbridge ready [选项]        等待本机服务就绪并确认版本（升级后检查用）
  printerbridge agent <子命令>      主机客户端：上报本机（USB）打印机的状态（enroll / run / status / collect）
  printerbridge version             显示版本

运行 "printerbridge <命令> -h" 查看各命令的选项。

退出码：0 成功（含“没有发现打印机”）；1 运行失败；2 用法错误；
      3 结果不完整（get / dump / report 只读到部分数据）；4 客户端需要重新注册；130 被中断（已输出部分结果）。
`

// 退出码
const (
	exitOK          = 0
	exitFail        = 1
	exitUsage       = 2
	exitPartial     = 3
	exitInterrupted = 130
)

// exitError 携带指定的退出码；msg 为空时不再额外打印错误信息。
type exitError struct {
	code int
	msg  string
}

func (e *exitError) Error() string { return e.msg }

func usageErr(format string, a ...any) error {
	return &exitError{code: exitUsage, msg: fmt.Sprintf(format, a...)}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run 执行一条命令并返回退出码，便于测试。
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		fmt.Fprint(stderr, usage)
		return exitUsage
	}
	var err error
	switch args[0] {
	case "scan":
		err = cmdScan(ctx, args[1:], stdout, stderr)
	case "get":
		err = cmdGet(ctx, args[1:], stdout, stderr)
	case "dump":
		err = cmdDump(ctx, args[1:], stderr)
	case "report":
		err = cmdReport(ctx, args[1:], stdout, stderr)
	case "parse":
		err = cmdParse(args[1:], stdout, stderr)
	case "profiles":
		err = cmdProfiles(args[1:], stdout, stderr)
	case "simulate":
		err = cmdSimulate(ctx, args[1:], stdout, stderr)
	case "init":
		err = cmdInit(args[1:], stdout, stderr)
	case "serve":
		err = cmdServe(ctx, args[1:], stdout, stderr)
	case "cert":
		err = cmdCert(args[1:], stdout, stderr)
	case "service":
		err = cmdService(args[1:], stdout, stderr)
	case "reset-password":
		err = cmdResetPassword(args[1:], stdout, stderr)
	case "rotate-key":
		err = cmdRotateKey(args[1:], stdout, stderr)
	case "backup":
		err = cmdBackup(args[1:], stdout, stderr)
	case "ready":
		err = cmdReady(ctx, args[1:], stdout, stderr)
	case "agent":
		err = cmdAgent(ctx, args[1:], stdout, stderr)
	case "version", "-v", "--version":
		fmt.Fprintln(stdout, "printerbridge", version)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
	default:
		fmt.Fprintf(stderr, "未知命令：%s\n\n%s", args[0], usage)
		return exitUsage
	}
	return exitCode(err, stderr)
}

func exitCode(err error, stderr io.Writer) int {
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	code := exitFail
	var ee *exitError
	switch {
	case errors.As(err, &ee):
		code = ee.code
	case errors.Is(err, context.Canceled):
		code = exitInterrupted
	}
	if msg := err.Error(); msg != "" {
		fmt.Fprintln(stderr, "错误：", msg)
	}
	return code
}
