package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/snmp"
	"github.com/Ronin-TFT/PrinterBridge/internal/device"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/redact"
)

const issueURL = "https://github.com/Ronin-TFT/PrinterBridge/issues/new/choose"

// cmdReport 采集一台打印机、脱敏、请用户对照面板填写实际数值，确认内容后打包成 zip。不上传任何数据。
func cmdReport(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	co, finish := snmpFlags(fs)
	outPath := fs.String("o", "", "输出文件（默认：<品牌>-<型号>-report.zip，不覆盖已有文件）")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法：printerbridge report [选项] <IP>\n\n采集一台打印机并打包成适配数据（总是脱敏）。会请你对照打印机面板填写实际数值，\n列出全部内容供检查，输入 yes 才写入文件。不上传任何数据。")
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args, stderr); err != nil {
		return err
	}
	if err := finish(); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return usageErr("用法：printerbridge report [选项] <IP>")
	}
	ip := fs.Arg(0)

	fmt.Fprintln(stdout, "正在读取打印机，最多需要几分钟……")
	userCtx := ctx
	limit := dumpLimit(fs, co)
	cctx, cancel := ctx, context.CancelFunc(func() {})
	if limit > 0 {
		cctx, cancel = context.WithTimeout(ctx, limit)
	}
	defer cancel()
	v, types, attrs, snmpErr, err := rawCollect(cctx, userCtx, ip, co, stderr)
	ipp.CloseIdleConnections()
	if err != nil {
		return err
	}
	if userCtx.Err() != nil {
		return &exitError{code: exitInterrupted, msg: "已中断，没有写入文件"}
	}
	// 命令行总时限在采集结束时判断，之后等待用户输入不受限制
	incomplete := (snmpErr != nil && len(v) > 0) || cctx.Err() == context.DeadlineExceeded
	cancel()

	// 先收集两种来源的标识，再互相去除
	snmpIDs, ippIDs := snmp.Identifiers(v), ipp.Identifiers(attrs)
	var sc redact.Scrubber
	models := append(snmp.Models(v), ipp.Models(attrs)...)
	sc.AddIDs(snmpIDs, models...)
	sc.AddIDs(ippIDs, models...)
	sc.AddIdentifier(ip)
	n := snmp.Redact(v, types, ippIDs, redact.IDs{Strict: []string{ip}})
	if len(attrs) > 0 {
		attrs = ipp.Redact(attrs, snmpIDs, redact.IDs{Strict: []string{ip}})
	}
	parsed, _ := collector.ParseOffline(co.Profiles, v, attrs)
	if parsed == nil {
		return fmt.Errorf("脱敏后没有可用的数据")
	}

	e, err := askExpected(ctx, stdout, parsed, &sc)
	if err != nil {
		return err
	}
	e.Incomplete = incomplete
	e.ToolVersion = version

	files, err := reportFiles(v, types, attrs, parsed, e)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "\n程序识别到的结果：\n\n")
	parsed.IP = "（已脱敏）"
	writeTable(&cleanWriter{w: stdout}, []*model.Printer{parsed})
	if probs := device.Compare(co.Profiles, parsed, e); len(probs) > 0 {
		fmt.Fprintln(stdout, "\n与面板不一致的地方（这正是需要适配的）：")
		for _, p := range probs {
			fmt.Fprintln(stdout, "  -", p.Msg)
		}
	}
	fmt.Fprintf(stdout, "\n已脱敏 %d 项（序列号、主机名、位置、联系人、IP、MAC 等）。自动脱敏不能保证去掉所有信息，\n请检查将要写入的文字：\n\n", n)
	printTexts(&cleanWriter{w: stdout}, v, attrs, e)

	if kept := sc.Kept(); len(kept) > 0 {
		fmt.Fprintln(stdout, "\n下面的文字与打印机名称相同，因为看起来是型号而保留。如果它是你们自己起的名字，请不要提交：")
		for _, k := range kept {
			fmt.Fprintln(stdout, "  "+clean(k))
		}
	}

	name := *outPath
	if name == "" {
		name = slug(e.Vendor, e.Model) + "-report.zip"
	}
	ans, err := ask(ctx, stdout, fmt.Sprintf("\n将写入 %s。内容没有问题请输入 yes：", name))
	if err != nil {
		return err
	}
	if !strings.EqualFold(ans, "yes") {
		return errors.New("已取消，没有写入文件")
	}
	if err := writeReport(name, slug(e.Vendor, e.Model), files); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "\n已写入 %s（没有上传）。\n请打开 %s，选择“提交设备数据”，把这个文件拖进去。\n提交后任何人都能看到。\n", name, issueURL)
	if incomplete {
		return &exitError{code: exitPartial, msg: "采集不完整，已写入读到的部分"}
	}
	return nil
}

// askExpected 请用户对照面板填写实际数值。先问再显示识别结果，避免照抄程序读到的数字。
func askExpected(ctx context.Context, w io.Writer, p *model.Printer, sc *redact.Scrubber) (device.Expected, error) {
	e := device.Expected{Schema: device.Schema, Source: "device"}
	fmt.Fprintln(w, "\n下面请对照打印机的面板或管理网页填写，不知道的直接按回车跳过。\n不要填写序列号、单位名称、人名等信息。")
	text := func(label, def string) (string, error) {
		if def != "" {
			label += "（回车用 " + clean(def) + "）"
		}
		s, err := ask(ctx, w, label+"：")
		if err != nil {
			return "", err
		}
		if s == "" {
			s = def
		}
		return limitText(sc.ModelText(clean(sc.ModelText(s))), 80), nil
	}
	var err error
	if e.Vendor, err = text("品牌", p.Vendor); err != nil {
		return e, err
	}
	for e.Model == "" {
		if e.Model, err = text("型号", p.Model); err != nil {
			return e, err
		}
		if e.Model == "" {
			fmt.Fprintln(w, "型号必须填写。")
		}
	}
	choice := func(label string, opts map[string]string) (string, error) {
		for {
			s, err := ask(ctx, w, label+"：")
			if err != nil || s == "" {
				return "", err
			}
			if v, ok := opts[s]; ok {
				return v, nil
			}
			fmt.Fprintln(w, "请输入括号里的数字，或直接按回车跳过。")
		}
	}
	if e.Tech, err = choice("类型（1 激光，2 喷墨，3 其他）", map[string]string{"1": "laser", "2": "inkjet", "3": "other"}); err != nil {
		return e, err
	}
	if e.Color, err = choice("颜色（1 彩色，2 黑白）", map[string]string{"1": "color", "2": "mono"}); err != nil {
		return e, err
	}
	number := func(label string, max int64) (*int64, error) {
		for {
			s, err := ask(ctx, w, label+"：")
			if err != nil || s == "" {
				return nil, err
			}
			s = strings.TrimSuffix(strings.TrimSuffix(s, "%"), "％")
			v, perr := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
			if perr == nil && v >= 0 && v <= max {
				return &v, nil
			}
			fmt.Fprintf(w, "请输入 0 到 %d 的整数，或直接按回车跳过。\n", max)
		}
	}
	if e.PageCount, err = number("面板显示的总页数", 1_000_000_000); err != nil {
		return e, err
	}
	type col struct{ id, name string }
	cols := []col{{"black", "黑色"}}
	if e.Color != "mono" {
		cols = append(cols, col{"cyan", "青色"}, col{"magenta", "品红"}, col{"yellow", "黄色"})
	}
	for _, c := range cols {
		pct, err := number(c.name+"余量百分比（0–100）", 100)
		if err != nil {
			return e, err
		}
		if pct != nil {
			e.Supplies = append(e.Supplies, device.Supply{Color: c.id, Percent: int(*pct)})
		}
	}
	notes, err := ask(ctx, w, "补充说明（如面板只显示格数、哪里不对）：")
	// clean 前后各脱敏一次：标识里的制表符等会被 clean 换成空格
	e.Notes = limitText(sc.Text(clean(sc.Text(notes))), 500)
	return e, err
}

// reader 在一次命令里共用，避免缓冲读走后面的输入。
var (
	askReader *bufio.Reader
	askSource io.Reader
)

// ask 显示提示并读取一行；Ctrl-C 时立即返回。输入结束（EOF）视为取消。
func ask(ctx context.Context, w io.Writer, label string) (string, error) {
	if askSource != stdin {
		askSource, askReader = stdin, bufio.NewReader(stdin)
	}
	fmt.Fprint(w, label)
	type result struct {
		line string
		err  error
	}
	ch := make(chan result, 1)
	r := askReader
	go func() {
		line, err := r.ReadString('\n')
		ch <- result{line, err}
	}()
	select {
	case <-ctx.Done():
		return "", &exitError{code: exitInterrupted, msg: "已中断，没有写入文件"}
	case res := <-ch:
		if res.err != nil {
			if errors.Is(res.err, io.EOF) {
				return "", errors.New("输入已结束，没有写入文件")
			}
			return "", res.err
		}
		return strings.TrimSpace(res.line), nil
	}
}

type reportFile struct {
	name string
	data []byte
}

// reportFiles 生成包内的文件；parsed 来自脱敏后的数据，所以识别结果里也没有标识。
func reportFiles(v snmp.Vars, types snmp.Types, attrs ipp.Attributes, parsed *model.Printer, e device.Expected) ([]reportFile, error) {
	var files []reportFile
	if len(v) > 0 {
		var b bytes.Buffer
		fmt.Fprintf(&b, "# PrinterBridge %s report，%d 个 OID\n", version, len(v))
		if err := snmp.WriteSnmprec(&b, v, types); err != nil {
			return nil, err
		}
		files = append(files, reportFile{device.SNMPFile, b.Bytes()})
	}
	if len(attrs) > 0 {
		b, err := json.MarshalIndent(attrs, "", "  ")
		if err != nil {
			return nil, err
		}
		files = append(files, reportFile{device.IPPFile, append(b, '\n')})
	}
	b, err := yaml.Marshal(e)
	if err != nil {
		return nil, err
	}
	// 写出前按读取时的规则检查一遍
	if _, err := device.ParseExpected(b); err != nil {
		return nil, fmt.Errorf("填写的内容有误：%w", err)
	}
	files = append(files, reportFile{device.ExpectedFile, b})
	b, err = json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(files, reportFile{"recognized.json", append(b, '\n')}), nil
}

func writeReport(path, dir string, files []reportFile) (err error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		w, err := zw.Create(dir + "/" + f.name)
		if err != nil {
			return err
		}
		if _, err := w.Write(f.data); err != nil {
			return err
		}
	}
	if err := zw.Close(); err != nil {
		return err
	}
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return fmt.Errorf("%s 已经存在，请用 -o 换一个文件名", path)
		}
		return err
	}
	_, err = out.Write(buf.Bytes())
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}

// printTexts 列出全部会写入的文字（去重），供用户检查。数字不列出。
func printTexts(w io.Writer, v snmp.Vars, attrs ipp.Attributes, e device.Expected) {
	seen := map[string]bool{}
	var list []string
	add := func(s string) {
		s = strings.TrimSpace(clean(s))
		if s != "" && !seen[s] {
			seen[s] = true
			list = append(list, s)
		}
	}
	for oid, x := range v {
		if _, ok := x.([]byte); ok {
			add(v.Str(oid))
		}
	}
	for _, vals := range attrs {
		for _, x := range vals {
			add(x.Str)
		}
	}
	for _, s := range []string{e.Vendor, e.Model, e.Notes} {
		add(s)
	}
	sort.Strings(list)
	for _, s := range list {
		fmt.Fprintln(w, "  "+s)
	}
}

// slug 生成只含小写字母、数字和连字符的目录名（型号由打印机给出，不能直接用作路径）。
func slug(parts ...string) string {
	s := strings.ToLower(strings.Join(parts, " "))
	if len(parts) == 2 && strings.HasPrefix(strings.ToLower(parts[1]), strings.ToLower(parts[0])) {
		s = strings.ToLower(parts[1])
	}
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "-") {
				b.WriteByte('-')
			}
		}
		if b.Len() >= 60 {
			break
		}
	}
	if out := strings.Trim(b.String(), "-"); out != "" {
		return out
	}
	return "printer"
}

// clean 去掉控制字符和不可见的格式字符：打印机返回的文字会显示在终端上。
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
}

func limitText(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return strings.TrimSpace(s)
}

// cleanWriter 按行去掉控制字符。每次 Write 都是完整的文字，不会从字符中间断开。
type cleanWriter struct{ w io.Writer }

func (c *cleanWriter) Write(b []byte) (int, error) {
	lines := strings.Split(string(b), "\n")
	for i := range lines {
		lines[i] = clean(lines[i])
	}
	if _, err := io.WriteString(c.w, strings.Join(lines, "\n")); err != nil {
		return 0, err
	}
	return len(b), nil
}
