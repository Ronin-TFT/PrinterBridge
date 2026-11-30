package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ews"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/netpolicy"
	"github.com/Ronin-TFT/PrinterBridge/internal/profile"
	"github.com/Ronin-TFT/PrinterBridge/internal/redact"
)

// stringList 是可以重复给出的选项。
type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

// ewsDumpOpts 是 dump 的管理网页选项。
type ewsDumpOpts struct {
	enabled bool       // -ews：导出提取结果和页面结构指纹
	raw     bool       // -ews-raw：另外导出脱敏后的页面结构（需要检查后再分享）
	paths   stringList // -ews-path：额外读取的页面
	format  string     // -ews-format：额外页面的格式
	port    int        // -ews-port：额外页面的端口
}

func registerEWSDumpFlags(fs *flag.FlagSet) *ewsDumpOpts {
	o := &ewsDumpOpts{}
	fs.BoolVar(&o.enabled, "ews", false, "同时导出打印机管理网页：品牌规则中的页面的提取结果和页面结构指纹（不含页面内容）")
	fs.BoolVar(&o.raw, "ews-raw", false, "另外导出脱敏后的页面结构和文本（分享前请逐项检查）；隐含 -ews")
	fs.Var(&o.paths, "ews-path", "额外读取的管理网页路径（以 / 开头，可重复）；隐含 -ews")
	fs.StringVar(&o.format, "ews-format", "html", "-ews-path 页面的格式：html、xml、json")
	fs.IntVar(&o.port, "ews-port", 80, "-ews-path 页面的端口（只支持 HTTP）")
	return o
}

func (o *ewsDumpOpts) active() bool { return o.enabled || o.raw || len(o.paths) > 0 }

func (o *ewsDumpOpts) check() error {
	if o.port < 1 || o.port > 65535 {
		return usageErr("-ews-port 无效：%d", o.port)
	}
	switch o.format {
	case ews.FormatHTML, ews.FormatXML, ews.FormatJSON:
	default:
		return usageErr("-ews-format 只能是 html、xml 或 json")
	}
	for _, p := range o.paths {
		if err := ews.CheckPath(p); err != nil {
			return usageErr("-ews-path %q：%v", p, err)
		}
	}
	return nil
}

type ewsDumpSupply struct {
	Name    string `json:"name"`
	Color   string `json:"color,omitempty"`
	Type    string `json:"type,omitempty"`
	Level   int    `json:"level"`
	Percent int    `json:"percent"`
}

type ewsDumpPage struct {
	Path        string           `json:"path"`
	Port        int              `json:"port"`
	Format      string           `json:"format"`
	FromProfile bool             `json:"from_profile,omitempty"`
	Bytes       int              `json:"bytes,omitempty"`
	Error       string           `json:"error,omitempty"`
	Code        string           `json:"code,omitempty"`
	Fingerprint *ews.Fingerprint `json:"fingerprint,omitempty"`
	Supplies    []ewsDumpSupply  `json:"supplies,omitempty"`
	Raw         *ews.RawNode     `json:"raw,omitempty"`
}

type ewsDump struct {
	Version string        `json:"printerbridge"`
	Profile string        `json:"profile,omitempty"`
	Model   string        `json:"model,omitempty"`
	Enabled bool          `json:"adapter_enabled"`
	Pages   []ewsDumpPage `json:"pages"`
}

// dumpEWS 读取管理网页并写入 <base>.ews.json。不发送账号，不记录请求头、Cookie 或页面原文。
func dumpEWS(ctx context.Context, ip string, p *model.Printer, reg *profile.Registry, o *ewsDumpOpts, base string, sc *redact.Scrubber, stderr io.Writer) error {
	out := ewsDump{Version: version}
	if p != nil {
		out.Model = sc.Text(p.Model)
	}
	type job struct {
		page ewsDumpPage
		cfg  *ews.PageConfig
	}
	var jobs []job
	if pr := reg.Match(p); pr != nil && pr.EWS != nil {
		out.Profile, out.Enabled = pr.ID, pr.EWS.Enabled
		for i := range pr.EWS.Pages {
			pg := &pr.EWS.Pages[i]
			jobs = append(jobs, job{page: ewsDumpPage{Path: pg.Path, Port: pr.EWS.Port, Format: pg.Format, FromProfile: true}, cfg: pg})
		}
	}
	for _, path := range o.paths {
		jobs = append(jobs, job{page: ewsDumpPage{Path: path, Port: o.port, Format: o.format}})
	}
	if len(jobs) == 0 {
		fmt.Fprintln(stderr, "管理网页：品牌规则中没有 ews 页面，可用 -ews-path 指定要导出的页面")
		return nil
	}
	budget := netpolicy.NewBudget(netpolicy.DefaultPollBudget)
	for _, j := range jobs {
		pg := j.page
		origin := netpolicy.Origin{Scheme: "http", Host: ip, Port: pg.Port}
		sess := netpolicy.DirectSession(origin, collector.EWSStageTimeout)
		pctx, cancel := context.WithTimeout(ctx, collector.EWSStageTimeout)
		page, err := ews.FetchPage(pctx, sess.Client, origin.String(), pg.Path, pg.Format, budget)
		if err == nil && j.cfg != nil {
			var rs []ews.Reading
			if rs, _, err = j.cfg.Extract(pctx, page.Root, ""); err == nil {
				for _, r := range rs {
					s := r.Supply
					pg.Supplies = append(pg.Supplies, ewsDumpSupply{Name: sc.Text(s.Name), Color: s.Color, Type: s.Type, Level: s.Level, Percent: s.Percent})
				}
			}
		}
		cancel()
		sess.Transport.CloseIdleConnections()
		pg.Bytes = page.Bytes
		if page.Root != nil {
			fp := ews.PageFingerprint(page.Root, sc)
			pg.Fingerprint = &fp
			if o.raw {
				pg.Raw = ews.Redacted(page.Root, sc)
			}
		}
		if err != nil {
			pg.Error, pg.Code = sc.Text(collector.SanitizeError(err.Error())), ews.Code(err)
			fmt.Fprintf(stderr, "管理网页 %s 读取失败：%s\n", pg.Path, pg.Error)
		}
		out.Pages = append(out.Pages, pg)
		if ctx.Err() != nil {
			break
		}
	}
	path := strings.TrimSuffix(base, ".snmprec") + ".ews.json"
	b, _ := json.MarshalIndent(out, "", "  ")
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "管理网页数据已写入 %s\n", path)
	if o.raw {
		fmt.Fprintln(stderr, "注意：-ews-raw 导出了脱敏后的页面文本。自动脱敏不能保证去掉所有个人信息（姓名、地址簿等），分享前请逐项检查。")
	}
	return nil
}
