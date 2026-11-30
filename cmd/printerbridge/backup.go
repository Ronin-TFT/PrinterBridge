package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/server"
)

const backupUsage = `用法：
  printerbridge backup [-config 文件] [-out 目录]        备份数据库（需先停止服务），默认放在 <数据目录>/backups/<时间>
                                                       （-pre-upgrade：升级前备份并检查，供安装脚本使用）
  printerbridge backup verify [-config 文件] <备份目录>  检查备份：校验和、数据库完整性、版本、主密钥是否匹配
  printerbridge backup restore [-config 文件] [-yes] <备份目录>
                                                       用备份替换当前数据库（需先停止服务；当前数据库改名保留）

主密钥（master.key）不在备份里，请另外保存；恢复时需要备份当时使用的主密钥。
`

// backupFlags 是三个子命令共用的选项（与 rotate-key 相同的配置方式）。
func backupConfig(fs *flag.FlagSet) func() (server.Config, error) {
	cfgPath := fs.String("config", "", "配置文件（与 serve 相同）")
	dataDir := fs.String("data-dir", "", "数据目录")
	keyFile := fs.String("key-file", "", "主密钥文件，默认 <数据目录>/master.key")
	return func() (server.Config, error) {
		cfg := server.DefaultConfig()
		if *cfgPath != "" {
			var err error
			if cfg, err = server.LoadConfigFile(*cfgPath, cfg); err != nil {
				return cfg, usageErr("读取配置失败：%v", err)
			}
		}
		set := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
		if set["data-dir"] {
			cfg.Storage.DataDir = *dataDir
			if !set["key-file"] && *cfgPath == "" {
				cfg.Storage.KeyFile = filepath.Join(*dataDir, "master.key")
			}
		}
		if set["key-file"] {
			cfg.Storage.KeyFile = *keyFile
		}
		return cfg, cfg.Validate()
	}
}

func cmdBackup(args []string, stdout, stderr io.Writer) error {
	server.Version = version // 写入 manifest
	sub := "create"
	if len(args) > 0 {
		switch args[0] {
		case "verify", "restore":
			sub, args = args[0], args[1:]
		case "help", "-h", "--help":
			fmt.Fprint(stdout, backupUsage)
			return nil
		}
	}
	fs := flag.NewFlagSet("backup "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, backupUsage); fs.PrintDefaults() }
	loadCfg := backupConfig(fs)
	var out, fromVersion *string
	var yes, preUpgrade *bool
	switch sub {
	case "create":
		out = fs.String("out", "", "备份目录（必须是新目录），默认 <数据目录>/backups/<时间>")
		preUpgrade = fs.Bool("pre-upgrade", false, "升级脚本使用：备份到 <数据目录>/backups/pre-upgrade-<时间> 并检查（含主密钥），只保留最近 5 份；"+
			"标准输出只有备份目录（没有数据库时为空）")
		fromVersion = fs.String("from-version", "", "和 -pre-upgrade 一起使用：升级前正在使用的程序版本（记录在备份中，默认为本程序的版本）")
	case "restore":
		yes = fs.Bool("yes", false, "不询问，直接恢复")
	}
	if err := parseFlags(fs, args, stderr); err != nil {
		return err
	}
	cfg, err := loadCfg()
	if err != nil {
		return err
	}
	now := time.Now()
	switch sub {
	case "create":
		if fs.NArg() > 0 {
			return usageErr("backup 不接受参数：%v（备份目录用 -out 指定）", fs.Args())
		}
		if *preUpgrade {
			if *out != "" {
				return usageErr("-pre-upgrade 不能和 -out 一起使用")
			}
			dir, err := server.PreUpgradeBackup(cfg, now, 5, *fromVersion)
			if err != nil {
				return err
			}
			if dir == "" {
				fmt.Fprintln(stderr, "没有数据库（全新安装），不需要备份。")
				return nil
			}
			fmt.Fprintf(stderr, "升级前备份完成并已检查：%s\n", dir)
			fmt.Fprintln(stdout, dir)
			return nil
		}
		if *fromVersion != "" {
			return usageErr("-from-version 只能和 -pre-upgrade 一起使用")
		}
		dir := *out
		if dir == "" {
			dir = filepath.Join(cfg.Storage.DataDir, "backups", now.Format("20060102-150405"))
		}
		m, err := server.Backup(cfg, dir, now)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "已备份到 %s（版本 %s，数据库版本 %d，%s）\n", dir, m.AppVersion, m.Schema, sizeText(m.Files[0].Size))
		fmt.Fprintf(stdout, "主密钥 %s 不在备份里：请确认它另有一份备份（只需要备份一次，更换主密钥后再备份）。\n", cfg.Storage.KeyFile)
		return nil
	}
	if fs.NArg() != 1 {
		return usageErr("请指定一个备份目录")
	}
	dir := fs.Arg(0)
	if sub == "verify" {
		sec, keyErr := server.ReadKeyFile(cfg.Storage.KeyFile)
		r, err := server.VerifyBackup(dir, sec)
		if err != nil {
			return err
		}
		m := r.Manifest
		fmt.Fprintf(stdout, "备份完好：%s 由 %s 创建，数据库版本 %d。\n", m.CreatedAt.Local().Format("2006-01-02 15:04:05"), m.AppVersion, m.Schema)
		switch {
		case r.KeyChecked:
			fmt.Fprintf(stdout, "主密钥 %s 与备份匹配。\n", cfg.Storage.KeyFile)
		case keyErr != nil:
			fmt.Fprintf(stdout, "没有检查主密钥（读取 %s 失败：%v）。\n", cfg.Storage.KeyFile, keyErr)
		default:
			fmt.Fprintln(stdout, r.KeyNote+"。")
		}
		return nil
	}
	// restore
	if !*yes {
		fmt.Fprintf(stderr, "将用 %s 替换 %s 中的数据库（当前数据库改名保留）。输入 yes 继续：", dir, cfg.Storage.DataDir)
		line, _ := bufio.NewReader(io.LimitReader(stdin, 256)).ReadString('\n')
		if strings.TrimSpace(line) != "yes" {
			return errors.New("已取消")
		}
	}
	res, err := server.RestoreBackup(cfg, dir, now)
	if err != nil {
		return err
	}
	m := res.Report.Manifest
	fmt.Fprintf(stdout, "已恢复 %s 的备份（%s，数据库版本 %d）。\n", m.CreatedAt.Local().Format("2006-01-02 15:04:05"), m.AppVersion, m.Schema)
	if res.Previous != "" {
		fmt.Fprintf(stdout, "原来的数据库保存在 %s，确认恢复无误后可以删除。\n", res.Previous)
	}
	if m.AppVersion != version {
		fmt.Fprintf(stdout, "注意：备份来自 %s，当前程序是 %s。如果是升级失败后回退，请同时换回 %s 的程序。\n", m.AppVersion, version, m.AppVersion)
	}
	fmt.Fprintln(stdout, "现在可以启动服务。")
	return nil
}

func sizeText(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	}
}

// cmdReady 等待本机的服务就绪（升级脚本在重启服务后使用）：/readyz 返回 200，且版本与本程序一致。
func cmdReady(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("ready", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "配置文件（与 serve 相同）")
	timeout := fs.Duration("timeout", time.Minute, "最长等待时间")
	expect := fs.String("expect-version", version, "期望的版本（为空时不检查）")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法：printerbridge ready [-config 文件] [-timeout 1m]\n\n等待本机的 PrinterBridge 服务就绪（数据库可读、后台任务在运行），并确认运行的是本程序的版本。")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args, stderr); err != nil {
		return err
	}
	cfg := server.DefaultConfig()
	if *cfgPath != "" {
		var err error
		if cfg, err = server.LoadConfigFile(*cfgPath, cfg); err != nil {
			return usageErr("读取配置失败：%v", err)
		}
	}
	got, err := server.WaitReady(ctx, cfg, *timeout)
	if err != nil {
		return err
	}
	if *expect != "" && got != *expect {
		return fmt.Errorf("服务已就绪，但运行的版本是 %s，不是 %s（服务没有重启？）", got, *expect)
	}
	fmt.Fprintf(stdout, "服务已就绪（%s）。\n", got)
	return nil
}
