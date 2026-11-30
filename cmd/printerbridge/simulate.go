package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Ronin-TFT/PrinterBridge/internal/simulate"
)

// cmdSimulate 用 snmprec 录制数据模拟打印机，供没有真机时测试 scan / get / serve。
func cmdSimulate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("simulate", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:1161", "监听的 UDP 地址")
	if err := parseFlags(fs, args, stderr); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return usageErr("用法：printerbridge simulate [-listen 地址:端口] <文件.snmprec 或目录>...")
	}
	var paths []string
	for _, a := range fs.Args() {
		st, err := os.Stat(a)
		if err != nil {
			return err
		}
		if !st.IsDir() {
			paths = append(paths, a)
			continue
		}
		m, err := filepath.Glob(filepath.Join(a, "*.snmprec"))
		if err != nil {
			return err
		}
		paths = append(paths, m...)
	}
	sort.Strings(paths)
	if len(paths) == 0 {
		return fmt.Errorf("没有找到 .snmprec 文件")
	}
	var devs []*simulate.Device
	for _, p := range paths {
		d, err := simulate.Load(p)
		if err != nil {
			fmt.Fprintf(stderr, "跳过：%v\n", err)
			continue
		}
		devs = append(devs, d)
	}
	if len(devs) == 0 {
		return fmt.Errorf("没有可用的录制数据")
	}
	agent, err := simulate.NewAgent(devs)
	if err != nil {
		return err
	}
	addr, err := agent.Listen(*listen)
	if err != nil {
		return err
	}
	udp := addr.(*net.UDPAddr)
	if !udp.IP.IsLoopback() {
		fmt.Fprintln(stderr, "注意：模拟器监听在非本机地址，局域网内的其他设备也能访问这些录制数据。")
	}
	host := udp.IP.String()
	if udp.IP.IsUnspecified() {
		host = "127.0.0.1"
	}
	fmt.Fprintf(stdout, "SNMP 模拟器已启动：%s（v1/v2c，只读），共 %d 台打印机。community 即文件名：\n", addr, len(devs))
	fmt.Fprintf(stdout, "  %s\n", strings.Join(agent.Communities(), "  "))
	fmt.Fprintf(stdout, "\n试试：\n  PB_COMMUNITY=%s printerbridge get -snmp-port %d -no-ipp %s\n", devs[0].Name, udp.Port, host)
	fmt.Fprintln(stdout, "按 Ctrl+C 退出。")
	return agent.Serve(ctx)
}
