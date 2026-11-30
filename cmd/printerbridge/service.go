package main

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
)

// Windows 服务：printerbridge service install|uninstall|start|stop|status
//
// 只能把两种命令装成服务：
//
//	printerbridge service install -- serve -config C:\ProgramData\PrinterBridge\serve.yaml
//	printerbridge service install -- agent run
//
// 网页服务以“本地服务”（LocalService）账号运行，只能写自己的配置、数据和日志目录；
// 主机客户端以 LocalSystem 运行（需要读取本机打印队列）。
// 日志写在 %ProgramData%\PrinterBridge\logs\<服务名>\，单个文件超过 10 MB 时轮换。
// 运行失败时 5 秒、30 秒、60 秒后自动重启；客户端需要重新注册时正常停止，不再重启。

const serviceUsage = `用法：printerbridge service <子命令> [选项]

（仅 Windows）把网页服务或主机客户端安装为 Windows 服务，开机自动运行。需要以管理员身份运行。

  install [-name 服务名] -- serve -config <配置文件的完整路径>
  install [-name 服务名] -- agent run [-state-dir <目录>]
  uninstall -name 服务名
  start     -name 服务名
  stop      -name 服务名
  status    -name 服务名

默认服务名：网页服务 PrinterBridge，主机客户端 PrinterBridgeAgent。
Linux 请使用安装包里的 scripts/install-linux.sh（systemd）。
`

var serviceNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// serviceRole 检查要装成服务的命令，返回角色（serve / agent）和默认服务名。
func serviceRole(inner []string) (role, defName string, err error) {
	switch {
	case len(inner) >= 1 && inner[0] == "serve":
		fs := flag.NewFlagSet("serve", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		cfg := fs.String("config", "", "")
		// 其他 serve 选项也允许（如 -v），但必须用配置文件
		fs.Bool("v", false, "")
		if err := fs.Parse(inner[1:]); err != nil || fs.NArg() > 0 {
			return "", "", usageErr("作为服务运行时，serve 只接受 -config <文件> 和 -v；其他设置请写在配置文件里")
		}
		if *cfg == "" || !filepath.IsAbs(*cfg) {
			return "", "", usageErr("请用 -config 指定配置文件的完整路径（可以先运行 printerbridge init 生成）")
		}
		return "serve", "PrinterBridge", nil
	case len(inner) >= 2 && inner[0] == "agent" && inner[1] == "run":
		fs := flag.NewFlagSet("agent run", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		dir := fs.String("state-dir", "", "")
		fs.String("cups", "", "")
		fs.Bool("v", false, "")
		if err := fs.Parse(inner[2:]); err != nil || fs.NArg() > 0 {
			return "", "", usageErr("作为服务运行时，agent run 只接受 -state-dir、-cups 和 -v")
		}
		if slices.Contains(inner, "-once") || slices.Contains(inner, "--once") {
			return "", "", usageErr("服务不能使用 -once")
		}
		if *dir != "" && !filepath.IsAbs(*dir) {
			return "", "", usageErr("-state-dir 必须是完整路径")
		}
		return "agent", "PrinterBridgeAgent", nil
	}
	return "", "", usageErr("只能把 \"serve -config …\" 或 \"agent run\" 安装为服务")
}

// splitServiceArgs 把 "install [-name X] -- 命令…" 拆成选项和要运行的命令。
func splitServiceArgs(args []string) (opts, inner []string) {
	if i := slices.Index(args, "--"); i >= 0 {
		return args[:i], args[i+1:]
	}
	return args, nil
}

func cmdService(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, serviceUsage)
		return &exitError{code: exitUsage}
	}
	sub := args[0]
	if sub == "-h" || sub == "--help" || sub == "help" {
		fmt.Fprint(stdout, serviceUsage)
		return nil
	}
	opts, inner := splitServiceArgs(args[1:])
	fs := flag.NewFlagSet("service "+sub, flag.ContinueOnError)
	name := fs.String("name", "", "服务名")
	if err := parseFlags(fs, opts, stderr); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("多余的参数：%v（要运行的命令请写在 -- 之后）", fs.Args())
	}
	switch sub {
	case "install":
		role, defName, err := serviceRole(inner)
		if err != nil {
			return err
		}
		if *name == "" {
			*name = defName
		}
		if !serviceNameRe.MatchString(*name) {
			return usageErr("服务名只能包含字母、数字、- 和 _")
		}
		return serviceInstall(*name, role, inner, stdout)
	case "run":
		// 由 Windows 服务管理器启动，不要手动运行
		if _, _, err := serviceRole(inner); err != nil {
			return err
		}
		return serviceRun(*name, inner)
	case "uninstall", "start", "stop", "status":
		if len(inner) > 0 {
			return usageErr("%s 不接受 -- 之后的命令", sub)
		}
		if *name == "" {
			return usageErr("请用 -name 指定服务名（网页服务一般是 PrinterBridge，客户端是 PrinterBridgeAgent）")
		}
		if !serviceNameRe.MatchString(*name) {
			return usageErr("服务名只能包含字母、数字、- 和 _")
		}
		return serviceControl(sub, *name, stdout)
	}
	fmt.Fprintf(stderr, "未知的 service 子命令：%s\n\n%s", sub, serviceUsage)
	return &exitError{code: exitUsage}
}
