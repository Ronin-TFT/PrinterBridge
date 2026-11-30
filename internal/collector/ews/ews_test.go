package ews

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/netpolicy"
	"github.com/Ronin-TFT/PrinterBridge/internal/redact"
)

var bg = context.Background()

func mustSel(t *testing.T, s string) *Selector {
	t.Helper()
	sel, err := Compile(s)
	if err != nil {
		t.Fatal(err)
	}
	return sel
}

func val(t *testing.T, root *Node, s string) string {
	t.Helper()
	v, _, err := newEvaluator(bg).value(mustSel(t, s), root)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestParseHTML(t *testing.T) {
	root, err := ParseHTML(bg, []byte(`<html><head><script>var x = "<td>evil</td>";</script><style>td{}</style></head>
<body><table id="sup"><tr><td class="n">Black</td><td>40%<br>left</td></tr>
<tr><td class="n">Cyan</td><td>5%</td></table><p>unclosed<div>x</div></body></html>`))
	if err != nil {
		t.Fatal(err)
	}
	if v := val(t, root, "//table[@id='sup']/tr[2]/td[1]/text()"); v != "Cyan" {
		t.Fatalf("第二行：%q", v)
	}
	if v := val(t, root, "//tr[1]/td[2]"); v != "40% left" {
		t.Fatalf("td 文本：%q", v)
	}
	if v := val(t, root, "//script"); v != "" {
		t.Fatalf("脚本内容不应保留：%q", v)
	}
	if v := val(t, root, "//td[@class='n']/@class"); v != "n" {
		t.Fatalf("属性：%q", v)
	}
	ns, _ := newEvaluator(bg).nodes(mustSel(t, "//td"), root)
	if len(ns) != 4 {
		t.Fatalf("td 数量：%d", len(ns))
	}
}

func TestParseXML(t *testing.T) {
	root, err := ParseXML(bg, []byte(`<?xml version="1.0" encoding="UTF-8"?>
<ccdyn:Root xmlns:ccdyn="urn:a" xmlns:dd="urn:b"><ccdyn:Info dd:kind="x"><dd:Level>37</dd:Level></ccdyn:Info></ccdyn:Root>`))
	if err != nil {
		t.Fatal(err)
	}
	if v := val(t, root, "/root/info/dd:level/text()"); v != "37" {
		t.Fatalf("命名空间前缀应被忽略：%q", v)
	}
	if v := val(t, root, "//Info/@kind"); v != "x" {
		t.Fatalf("属性：%q", v)
	}
	for _, bad := range []string{
		`<!DOCTYPE x [<!ENTITY a "b">]><x>&a;</x>`,
		`<a><b></a>`,
		`<a>`,
		`<?xml version="1.0" encoding="ISO-8859-1"?><a/>`,
	} {
		if _, err := ParseXML(bg, []byte(bad)); err == nil {
			t.Errorf("应拒绝：%s", bad)
		}
	}
}

func TestParseJSON(t *testing.T) {
	root, err := ParseJSON(bg, []byte(`{"printer":{"supplies":[{"color":"K","level":42.5,"ok":true},{"color":"C","level":null}],"empty":[]}}`))
	if err != nil {
		t.Fatal(err)
	}
	ns, err := newEvaluator(bg).nodes(mustSel(t, "//supplies"), root)
	if err != nil || len(ns) != 2 {
		t.Fatalf("数组项：%d %v", len(ns), err)
	}
	if v := val(t, ns[0], "level/text()"); v != "42.5" {
		t.Fatalf("数字：%q", v)
	}
	if v := val(t, root, "/json/printer/supplies[2]/color"); v != "C" {
		t.Fatalf("第二项：%q", v)
	}
}

func TestParseLimits(t *testing.T) {
	deep := strings.Repeat("<div>", MaxDepth+2)
	if _, err := ParseHTML(bg, []byte(deep)); !errors.Is(err, ErrLimit) {
		t.Fatalf("HTML 深度：%v", err)
	}
	if _, err := ParseXML(bg, []byte(strings.Repeat("<a>", MaxDepth+2)+strings.Repeat("</a>", MaxDepth+2))); !errors.Is(err, ErrLimit) {
		t.Fatalf("XML 深度：%v", err)
	}
	if _, err := ParseJSON(bg, []byte(strings.Repeat("[", MaxDepth+2)+strings.Repeat("]", MaxDepth+2))); !errors.Is(err, ErrLimit) {
		t.Fatalf("JSON 数组深度：%v", err)
	}
	many := "<r>" + strings.Repeat("<a/>", MaxNodes+1) + "</r>"
	if _, err := ParseXML(bg, []byte(many)); !errors.Is(err, ErrLimit) {
		t.Fatalf("XML 节点数：%v", err)
	}
	if _, err := ParseHTML(bg, []byte(strings.Repeat("<br>", MaxNodes+1))); !errors.Is(err, ErrLimit) {
		t.Fatalf("HTML 节点数：%v", err)
	}
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if _, err := ParseHTML(ctx, []byte(strings.Repeat("<br>", 5000))); !errors.Is(err, context.Canceled) {
		t.Fatalf("应检查 context：%v", err)
	}
}

// 大量文本片段：解析时间应随页面大小线性增长，单个元素保留的文本有上限。
func TestTextAccumulationBounded(t *testing.T) {
	page := []byte("<p>" + strings.Repeat("x<!-- -->", (MaxPageBytes-10)/9) + "</p>")
	start := time.Now()
	root, err := ParseHTML(bg, page)
	if err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("解析太慢：%v", el)
	}
	ns, _ := newEvaluator(bg).nodes(mustSel(t, "//p"), root)
	if len(ns) != 1 || len(ns[0].Text) > maxNodeText {
		t.Fatalf("文本应有上限：%d", len(ns[0].Text))
	}
}

func TestSelectorVisitBudget(t *testing.T) {
	root, err := ParseXML(bg, []byte("<r>"+strings.Repeat("<a><b/></a>", 1000)+"</r>"))
	if err != nil {
		t.Fatal(err)
	}
	e := newEvaluator(bg)
	e.max = 500
	if _, err := e.nodes(mustSel(t, "//a//b"), root); !errors.Is(err, ErrLimit) {
		t.Fatalf("应超过访问预算：%v", err)
	}
	if ns, err := newEvaluator(bg).nodes(mustSel(t, "//a//b"), root); err != nil || len(ns) != 1000 {
		t.Fatalf("默认预算内：%d %v", len(ns), err)
	}
}

func TestSelectorCompile(t *testing.T) {
	for _, ok := range []string{"//a", "/a/b[2]/text()", "a[@x='1'][@y]", "text()", "@class", "./b", "*//c[1]/@id", `x[@k="v"]`} {
		if _, err := Compile(ok); err != nil {
			t.Errorf("%s：%v", ok, err)
		}
	}
	for _, bad := range []string{"", "a/", "a[", "a[0]", "a[x]", "a[@x=1]", "a//text()", "a/text()/b", "../a", "a|b", "contains(a)", "a[@x='1]", strings.Repeat("a/", 200) + "a", "//@x", "a b"} {
		if _, err := Compile(bad); err == nil {
			t.Errorf("应拒绝：%q", bad)
		}
	}
}

func TestCheckPath(t *testing.T) {
	for _, ok := range []string{"/DevMgmt/ConsumableConfigDyn.xml", "/status.html?page=1", "/a/b-c_d.json"} {
		if err := CheckPath(ok); err != nil {
			t.Errorf("%s：%v", ok, err)
		}
	}
	for _, bad := range []string{"", "status", "//evil.example/x", "/a/../b", "/a/%2e%2e/b", "/a/./b", "http://x/y", "/a#f", "/a\\b", "/{model}", "/a b", "/a\x00", "/$x", "/é"} {
		if err := CheckPath(bad); err == nil {
			t.Errorf("应拒绝：%q", bad)
		}
	}
}

func cfgFrom(t *testing.T, y string) *Config {
	t.Helper()
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(y))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		t.Fatal(err)
	}
	return &c
}

const ledmYAML = `
enabled: true
models: '(?i)^HP OfficeJet'
pages:
  - path: /DevMgmt/ConsumableConfigDyn.xml
    format: xml
    supplies:
      - row: //ConsumableInfo
        name: { select: ConsumableLabelCode/text(), map: { K: 'Black Cartridge', CMY: 'Tri-color Cartridge' } }
        color: { select: ConsumableLabelCode/text(), map: { K: black, CMY: multi }, required: true }
        type: { select: ConsumableTypeEnum/text(), map: { ink: ink }, required: true }
        level: ConsumablePercentageLevelRemaining/text()
        level_is_percent: true
`

const ledmXML = `<?xml version="1.0" encoding="UTF-8"?>
<ccdyn:ConsumableConfigDyn xmlns:ccdyn="urn:c" xmlns:dd="urn:d">
 <ccdyn:ConsumableInfo><dd:ConsumableTypeEnum>ink</dd:ConsumableTypeEnum><dd:ConsumableLabelCode>K</dd:ConsumableLabelCode>
  <dd:ConsumablePercentageLevelRemaining>60</dd:ConsumablePercentageLevelRemaining></ccdyn:ConsumableInfo>
 <ccdyn:ConsumableInfo><dd:ConsumableTypeEnum>ink</dd:ConsumableTypeEnum><dd:ConsumableLabelCode>CMY</dd:ConsumableLabelCode>
  <dd:ConsumablePercentageLevelRemaining>15</dd:ConsumablePercentageLevelRemaining></ccdyn:ConsumableInfo>
 <ccdyn:ConsumableInfo><dd:ConsumableTypeEnum>printhead</dd:ConsumableTypeEnum><dd:ConsumableLabelCode>K</dd:ConsumableLabelCode>
  <dd:ConsumablePercentageLevelRemaining>100</dd:ConsumablePercentageLevelRemaining></ccdyn:ConsumableInfo>
</ccdyn:ConsumableConfigDyn>`

func TestConfigCompile(t *testing.T) {
	c := cfgFrom(t, ledmYAML)
	if err := c.Compile(); err != nil {
		t.Fatal(err)
	}
	if c.Port != 80 || !c.ModelMatches("HP OfficeJet Pro 9010") || c.ModelMatches("Canon") || c.ModelMatches(strings.Repeat("HP OfficeJet ", 30)) {
		t.Fatalf("默认端口或型号限定：%+v", c)
	}
	bad := map[string]string{
		"启用但没有型号":        "enabled: true\npages: [{path: /a, format: xml, supplies: [{row: //a, name: n, level: l}]}]",
		"格式":             "pages: [{path: /a, format: yaml, supplies: []}]",
		"路径":             "pages: [{path: '../a', format: xml}]",
		"没有页面":           "enabled: false",
		"缺少 level":       "pages: [{path: /a, format: xml, supplies: [{row: //a, name: n}]}]",
		"row 以结尾项结束":     "pages: [{path: /a, format: xml, supplies: [{row: //a/text(), name: n, level: l}]}]",
		"select 和 value": "pages: [{path: /a, format: xml, supplies: [{row: //a, name: {select: n, value: x}, level: l}]}]",
		"端口":             "port: 70000\npages: [{path: /a, format: xml, supplies: []}]",
		"正则过长":           "models: '" + strings.Repeat("a", 300) + "'\npages: [{path: /a, format: xml, supplies: []}]",
	}
	for name, y := range bad {
		if err := cfgFrom(t, y).Compile(); err == nil {
			t.Errorf("%s：应报错", name)
		}
	}
	var pages []string
	for i := 0; i < MaxPages+1; i++ {
		pages = append(pages, "{path: /p"+strconv.Itoa(i)+", format: xml}")
	}
	if err := cfgFrom(t, "pages: ["+strings.Join(pages, ",")+"]").Compile(); err == nil {
		t.Error("页面过多应报错")
	}
	rules := strings.Repeat("{row: //a, name: n, level: l},", MaxSupplyRules+1)
	if err := cfgFrom(t, "pages: [{path: /a, format: xml, supplies: ["+rules+"]}]").Compile(); err == nil {
		t.Error("规则过多应报错")
	}
}

func TestExtractLEDM(t *testing.T) {
	c := cfgFrom(t, ledmYAML)
	if err := c.Compile(); err != nil {
		t.Fatal(err)
	}
	root, err := ParseXML(bg, []byte(ledmXML))
	if err != nil {
		t.Fatal(err)
	}
	rs, complete, err := c.Pages[0].Extract(bg, root, "ews:hp")
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 2 || !complete {
		t.Fatalf("打印头应被跳过：%+v", rs)
	}
	k, cmy := rs[0].Supply, rs[1].Supply
	if k.Name != "Black Cartridge" || k.Color != "black" || k.Type != "ink" || k.Percent != 60 || k.Source != model.SourceEWS || k.Scope != "ews:hp" {
		t.Fatalf("黑色：%+v", k)
	}
	if cmy.Color != "multi" || cmy.Percent != 15 {
		t.Fatalf("三色：%+v", cmy)
	}

	// 结构与规则不符的页面：不能算完整清单
	for name, page := range map[string]string{
		"错误提示":   `<Error>Unavailable</Error>`,
		"缺少颜色":   `<r><ConsumableInfo><ConsumableTypeEnum>ink</ConsumableTypeEnum><ConsumablePercentageLevelRemaining>5</ConsumablePercentageLevelRemaining></ConsumableInfo></r>`,
		"缺少余量元素": `<r><ConsumableInfo><ConsumableTypeEnum>ink</ConsumableTypeEnum><ConsumableLabelCode>K</ConsumableLabelCode></ConsumableInfo></r>`,
		"全部被过滤":  `<r><ConsumableInfo><ConsumableTypeEnum>printhead</ConsumableTypeEnum><ConsumableLabelCode>K</ConsumableLabelCode><ConsumablePercentageLevelRemaining>100</ConsumablePercentageLevelRemaining></ConsumableInfo></r>`,
	} {
		root, err := ParseXML(bg, []byte(page))
		if err != nil {
			t.Fatal(err)
		}
		if _, complete, err := c.Pages[0].Extract(bg, root, "ews:hp"); err != nil || complete {
			t.Errorf("%s：不应算完整（%v）", name, err)
		}
	}
}

func TestParseLevel(t *testing.T) {
	for in, want := range map[string]int{"42": 42, " 37.9 % ": 37, "": model.LevelUnknown, "-5": model.LevelUnknown, "abc": model.LevelUnknown, "NaN": model.LevelUnknown, "1e20": model.LevelUnknown} {
		if got := parseLevel(in); got != want {
			t.Errorf("%q：%d，应为 %d", in, got, want)
		}
	}
}

func TestRun(t *testing.T) {
	var hdr http.Header
	var method string
	mux := http.NewServeMux()
	mux.HandleFunc("/DevMgmt/ConsumableConfigDyn.xml", func(w http.ResponseWriter, r *http.Request) {
		hdr, method = r.Header.Clone(), r.Method
		_, _ = w.Write([]byte(ledmXML))
	})
	mux.HandleFunc("/big", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("<a>" + strings.Repeat("x", MaxPageBytes) + "</a>"))
	})
	mux.HandleFunc("/away", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://other.invalid/DevMgmt/ConsumableConfigDyn.xml", http.StatusFound)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	port, _ := strconv.Atoi(u.Port())
	o := netpolicy.Origin{Scheme: "http", Host: "127.0.0.1", Port: port}
	sess, err := netpolicy.ForTesting().NewSession(bg, o, 2*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}

	c := cfgFrom(t, ledmYAML)
	if err := c.Compile(); err != nil {
		t.Fatal(err)
	}
	res, err := Run(bg, c, sess.Client, o.String(), netpolicy.NewBudget(netpolicy.DefaultPollBudget), "ews:hp")
	if err != nil || len(res.Readings) != 2 {
		t.Fatalf("读取：%v %+v", err, res)
	}
	if method != http.MethodGet {
		t.Fatalf("只能用 GET：%s", method)
	}
	for k := range hdr {
		switch k {
		case "User-Agent":
		default:
			t.Errorf("不应发送请求头 %s", k)
		}
	}

	check := func(path, code string) {
		t.Helper()
		c.Pages[0].Path = path
		_, err := Run(bg, c, sess.Client, o.String(), netpolicy.NewBudget(netpolicy.DefaultPollBudget), "ews:hp")
		if Code(err) != code {
			t.Errorf("%s：%v（%s），应为 %s", path, err, Code(err), code)
		}
	}
	check("/missing", "http_status")
	check("/big", "limit")
	check("/away", "error") // 跳转到其他主机不跟随
	// 预算用完
	c.Pages[0].Path = "/DevMgmt/ConsumableConfigDyn.xml"
	if _, err := Run(bg, c, sess.Client, o.String(), netpolicy.NewBudget(100), "ews:hp"); Code(err) != "limit" {
		t.Errorf("总量预算：%v", err)
	}
}

func TestDumpRedaction(t *testing.T) {
	root, err := ParseHTML(bg, []byte(`<html><body>
<div class="status">Toner 40% at 192.168.1.20, serial CN12345678AB, mail admin@example.com token=abcdef</div>
<table id="addressBook"><tr><td>Alice 13800138000</td></tr></table>
<form action="/login"><input name="password" value="hunter2"></form>
<div data-x="secret-value" class="ok">session id 3f9a8b7c6d5e4f3a2b1c</div>
<p>Call 010-12345678</p>
</body></html>`))
	if err != nil {
		t.Fatal(err)
	}
	var sc redact.Scrubber
	b, _ := json.Marshal(Redacted(root, &sc))
	out := string(b)
	for _, leak := range []string{"192.168.1.20", "CN12345678AB", "admin@example.com", "abcdef", "Alice", "13800138000", "hunter2", "/login", "secret-value", "3f9a8b7c6d5e4f3a2b1c", "12345678"} {
		if strings.Contains(out, leak) {
			t.Errorf("导出中不应出现 %q：%s", leak, out)
		}
	}
	if !strings.Contains(out, "Toner 40%") {
		t.Errorf("普通文本应保留：%s", out)
	}
	fp := PageFingerprint(root, &sc)
	fb, _ := json.Marshal(fp)
	if strings.Contains(string(fb), "Toner") || len(fp.Hash) != 64 || len(fp.Paths) == 0 {
		t.Fatalf("指纹只应包含结构：%s", fb)
	}
	j, _ := ParseJSON(bg, []byte(`{"CN12345678AB":{"level":1},"alice":{"x":2},"hostname":"h"}`))
	var sc2 redact.Scrubber
	sc2.AddIdentifier("alice")
	fb, _ = json.Marshal(PageFingerprint(j, &sc2))
	rb, _ := json.Marshal(Redacted(j, &sc2))
	for _, out := range []string{string(fb), string(rb)} {
		if strings.Contains(strings.ToLower(out), "cn123") {
			t.Fatalf("JSON 键名可能含设备数据，导出中不应原样出现：%s", out)
		}
		if !strings.Contains(out, "level") {
			t.Fatalf("像字段名的键应保留：%s", out)
		}
	}
	for _, out := range []string{string(fb), string(rb)} {
		if strings.Contains(out, "alice") {
			t.Fatalf("已登记的标识作为键名时应替换：%s", out)
		}
	}
}
