package main

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

var statusNames = map[model.Status]string{
	model.StatusUnknown:  "未知",
	model.StatusIdle:     "空闲",
	model.StatusPrinting: "打印中",
	model.StatusWarmup:   "预热中",
	model.StatusStopped:  "已停止",
	model.StatusOffline:  "离线",
}

var colorNames = map[string]string{
	"black": "黑", "cyan": "青", "magenta": "品红", "yellow": "黄", "multi": "彩色",
}

// writeTable 输出适合终端阅读的列表，每台打印机一段。
func writeTable(w io.Writer, ps []*model.Printer) {
	if len(ps) == 0 {
		fmt.Fprintln(w, "没有发现打印机。可以尝试：-cidr 指定网段；确认打印机已开启 SNMP 或 IPP。")
		return
	}
	for i, p := range ps {
		if i > 0 {
			fmt.Fprintln(w)
		}
		title := displayName(p)
		if p.VendorZH != "" && p.VendorZH != p.Vendor {
			title += "（" + p.VendorZH + "）"
		}
		if title == "" {
			title = "（未识别型号）"
		}
		fmt.Fprintf(w, "■ %s  %s  [%s]\n", p.IP, title, statusNames[p.Status])

		var meta []string
		if p.Hostname != "" {
			meta = append(meta, "名称："+p.Hostname)
		}
		if p.Location != "" {
			meta = append(meta, "位置："+p.Location)
		}
		if p.PageCount > 0 {
			meta = append(meta, "总页数："+strconv.FormatInt(p.PageCount, 10))
		}
		srcs := make([]string, len(p.Sources))
		for i, s := range p.Sources {
			srcs[i] = string(s)
		}
		meta = append(meta, "来源："+strings.Join(srcs, "+"))
		fmt.Fprintf(w, "  %s\n", strings.Join(meta, "  "))

		for _, s := range p.Supplies {
			fmt.Fprintf(w, "  %s %s\n", bar(s.Percent), supplyLabel(s))
		}
		if len(p.Supplies) == 0 {
			msg := "  （读取不到耗材信息"
			if p.CollectError != "" {
				msg += "：" + p.CollectError
			}
			fmt.Fprintln(w, msg+"）")
		}
		if len(p.Alerts) > 0 {
			fmt.Fprintf(w, "  ⚠ %s\n", strings.Join(p.Alerts, "；"))
		}
	}
}

func supplyLabel(s model.Supply) string {
	name := s.Name
	if c, ok := colorNames[s.Color]; ok && !strings.Contains(strings.ToLower(name), s.Color) && !strings.Contains(name, c) {
		name = c + " · " + name
	}
	if name == "" {
		name = "耗材"
	}
	switch {
	case s.Percent >= 0:
		return fmt.Sprintf("%3d%%  %s", s.Percent, name)
	case s.Note != "":
		return fmt.Sprintf("%s  %s", s.Note, name)
	}
	return "未知  " + name
}

// bar 画一个 10 格的进度条；无法计算时显示问号。
func bar(pct int) string {
	if pct < 0 {
		return "[ ? ? ? ? ]"
	}
	n := (pct + 5) / 10
	if pct > 0 && n == 0 {
		n = 1
	}
	return "[" + strings.Repeat("█", n) + strings.Repeat("░", 10-n) + "]"
}

// writeCSV 每个耗材一行，方便导入 Excel。
func writeCSV(w io.Writer, ps []*model.Printer) error {
	// 写入 UTF-8 BOM，避免 Excel 打开中文乱码
	if _, err := w.Write([]byte{0xEF, 0xBB, 0xBF}); err != nil {
		return err
	}
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"IP", "品牌", "型号", "名称", "位置", "状态", "总页数", "耗材", "颜色", "余量%", "备注", "告警", "来源"})
	for _, p := range ps {
		srcs := make([]string, len(p.Sources))
		for i, s := range p.Sources {
			srcs[i] = string(s)
		}
		base := []string{p.IP, cell(p.Vendor), cell(p.Model), cell(p.Hostname), cell(p.Location), statusNames[p.Status], strconv.FormatInt(p.PageCount, 10)}
		tail := []string{cell(strings.Join(p.Alerts, "；")), strings.Join(srcs, "+")}
		if len(p.Supplies) == 0 {
			row := append(append(append([]string{}, base...), "", "", "", cell(p.CollectError)), tail...)
			_ = cw.Write(row)
			continue
		}
		for _, s := range p.Supplies {
			pct := ""
			if s.Percent >= 0 {
				pct = strconv.Itoa(s.Percent)
			}
			row := append(append(append([]string{}, base...), cell(s.Name), cell(s.Color), pct, s.Note), tail...)
			_ = cw.Write(row)
		}
	}
	cw.Flush()
	return cw.Error()
}

// cell 防止 CSV 公式注入：打印机返回的文本（主机名、位置等）可以被任何人设置，
// 以 = + - @ 或制表符、回车开头的内容在 Excel 中会被当作公式执行，前面加单引号使其按文本显示。
func cell(s string) string {
	t := strings.TrimLeft(s, " \u00a0")
	if t == "" {
		return s
	}
	switch t[0] {
	case '=', '+', '-', '@', '\t', '\r', '\n':
		return "'" + s
	}
	return s
}

// displayName 返回“品牌 型号”，型号里已含品牌时不重复。
func displayName(p *model.Printer) string {
	if p.Vendor != "" && strings.HasPrefix(strings.ToLower(p.Model), strings.ToLower(p.Vendor)) {
		return p.Model
	}
	return strings.TrimSpace(p.Vendor + " " + p.Model)
}

func output(w io.Writer, ps []*model.Printer, format string) error {
	switch format {
	case "json":
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if ps == nil {
			ps = []*model.Printer{} // 没有结果时输出 []，而不是 null
		}
		return enc.Encode(ps)
	case "jsonl":
		enc := json.NewEncoder(w)
		for _, p := range ps {
			if err := enc.Encode(p); err != nil {
				return err
			}
		}
		return nil
	case "csv":
		return writeCSV(w, ps)
	default:
		ew := &errWriter{w: w}
		writeTable(ew, ps)
		return ew.err
	}
}

// errWriter 记录第一次写入错误（如输出管道已关闭），之后的写入直接跳过。
type errWriter struct {
	w   io.Writer
	err error
}

func (e *errWriter) Write(b []byte) (int, error) {
	if e.err != nil {
		return 0, e.err
	}
	n, err := e.w.Write(b)
	e.err = err
	return n, err
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
