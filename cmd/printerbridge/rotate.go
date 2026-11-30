package main

import (
	"flag"
	"fmt"
	"io"

	"github.com/Ronin-TFT/PrinterBridge/internal/server"
)

// cmdRotateKey 更换主密钥：用新密钥重新加密数据库中的全部密文字段。服务必须先停止。
func cmdRotateKey(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("rotate-key", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgPath := fs.String("config", "", "配置文件（与 serve 相同）")
	dataDir := fs.String("data-dir", "", "数据目录")
	keyFile := fs.String("key-file", "", "主密钥文件，默认 <数据目录>/master.key")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法：printerbridge rotate-key [选项]\n\n先停止服务。生成新主密钥，重新加密全部凭据和通知渠道的密钥字段，旧密钥文件改名保留。")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageErr("rotate-key 不接受参数：%v", fs.Args())
	}
	cfg := server.DefaultConfig()
	if *cfgPath != "" {
		var err error
		if cfg, err = server.LoadConfigFile(*cfgPath, cfg); err != nil {
			return usageErr("读取配置失败：%v", err)
		}
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if set["data-dir"] {
		cfg.Storage.DataDir = *dataDir
	}
	if set["key-file"] {
		cfg.Storage.KeyFile = *keyFile
	}
	res, err := server.RotateKey(cfg)
	if err != nil {
		return err
	}
	if res.Completed {
		fmt.Fprintln(stdout, "已完成上次中断的主密钥更换。")
	} else {
		fmt.Fprintf(stdout, "主密钥已更换，重新加密了 %d 个字段。\n", res.Resealed)
	}
	if res.OldKey != "" {
		fmt.Fprintf(stdout, "旧密钥保存在 %s：之前的数据库备份仍需要它才能解密。确认不再需要旧备份后请删除该文件。\n", res.OldKey)
	}
	fmt.Fprintln(stdout, "请重新备份新的密钥文件。")
	return nil
}
