package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Ronin-TFT/PrinterBridge/internal/server"
)

// cmdResetPassword 忘记管理员密码时，在服务器上重设（先停止服务）。新密码从标准输入读取，不接受命令行参数。
func cmdResetPassword(args []string, stdout, stderr io.Writer) error {
	defCfg, _ := defaultPaths()
	fs := flag.NewFlagSet("reset-password", flag.ContinueOnError)
	cfgPath := fs.String("config", defCfg, "配置文件")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法：printerbridge reset-password [-config 配置文件]\n\n先停止服务。重设管理员密码并退出所有已登录的会话。新密码在提示后输入。")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args, stderr); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("新密码不能写在命令行里（会留在命令历史中），请在提示后输入")
	}
	cfg, err := server.LoadConfigFile(*cfgPath, server.DefaultConfig())
	if err != nil {
		return usageErr("读取配置失败：%v", err)
	}
	r := bufio.NewReader(io.LimitReader(stdin, 1024))
	p1, err := readSecret(r, stderr, "新密码（至少 10 个字符）：")
	if err != nil {
		return err
	}
	p2, err := readSecret(r, stderr, "再次输入新密码：")
	if err != nil {
		return err
	}
	if p1 != p2 {
		return usageErr("两次输入的密码不一致")
	}
	name, err := server.ResetPassword(cfg, p1)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "已重设管理员 %s 的密码，所有已登录的会话都已退出。现在可以启动服务。\n", name)
	return nil
}

// readSecret 读取一行；标准输入是终端时不回显。
func readSecret(r *bufio.Reader, prompt io.Writer, label string) (string, error) {
	fmt.Fprint(prompt, label)
	restore := noEcho(stdin)
	line, err := r.ReadString('\n')
	restore()
	fmt.Fprintln(prompt)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if err != nil && line == "" {
		return "", usageErr("没有读到密码")
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// noEcho 在终端上关闭回显，返回恢复函数；不是终端时什么也不做。
func noEcho(in io.Reader) func() {
	f, ok := in.(*os.File)
	if !ok {
		return func() {}
	}
	return disableEcho(f)
}
