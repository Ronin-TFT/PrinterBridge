// Package ews 从打印机自带的管理网页（Embedded Web Server）读取耗材余量，作为 SNMP 和 IPP 都
// 读不到时的兜底。
//
// 安全约束（见 docs/phase2-design.md 第 3 阶段）：
//   - 只按品牌规则中写死的相对路径发 GET 请求，不带自定义请求头，不跟随页面里的链接或表单；
//   - 页面用流式解析器解析（HTML 用 x/net/html Tokenizer，XML 用 encoding/xml，JSON 用 json.Decoder），
//     解析过程中检查深度（64）和节点数（50k），超过即中止；
//   - 提取只用本包自己的受限选择器语言（不支持正则、函数调用），每页最多访问 200k 个节点；
//   - 任何上限被超过时结果为失败（Code = "limit"），不使用截断的数据。
package ews

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html"
)

// 解析与求值上限。
const (
	MaxDepth     = 64
	MaxNodes     = 50_000
	MaxVisits    = 200_000 // 每页选择器访问的节点数
	MaxTextBytes = 256     // 字段值（text() / 属性值）的最大长度
	maxNodeText  = 4096    // 每个元素保留的直接文本（更多的部分丢弃）
	ctxEvery     = 1024    // 每处理这么多个记号检查一次 context
)

// ErrLimit 表示超过解析或求值上限。
var ErrLimit = errors.New("超过解析上限")

// Node 是解析后的元素：HTML/XML 元素，或 JSON 的对象成员/数组元素。
type Node struct {
	Tag      string // 小写；XML 去掉命名空间前缀
	Attrs    map[string]string
	Children []*Node
	Text     string // 直接包含的文本（最多 maxNodeText 字节）
	// Key 表示标签名来自 JSON 的键名：键名可能是设备数据（如以序列号为键），导出时不原样输出
	Key bool

	buf      []byte // 解析过程中累积文本（线性追加，结束时转为 Text）
	textKids int    // 上次追加文本时的子元素数：中间隔着子元素的两段文本用空格分开
}

// 不能有子元素的 HTML 元素。
var voidTags = map[string]bool{
	"area": true, "base": true, "br": true, "col": true, "embed": true, "hr": true, "img": true,
	"input": true, "link": true, "meta": true, "param": true, "source": true, "track": true, "wbr": true,
}

// 内容不作为文本使用的 HTML 元素（脚本、样式）。
var rawTags = map[string]bool{"script": true, "style": true, "noscript": true, "template": true}

type builder struct {
	ctx   context.Context
	root  *Node
	stack []*Node
	nodes int
	toks  int
}

func newBuilder(ctx context.Context) *builder {
	r := &Node{Tag: "#document"}
	return &builder{ctx: ctx, root: r, stack: []*Node{r}}
}

func (b *builder) tick() error {
	b.toks++
	if b.toks%ctxEvery == 0 {
		return b.ctx.Err()
	}
	return nil
}

func (b *builder) top() *Node { return b.stack[len(b.stack)-1] }

// open 创建子元素；push 为 true 时作为新的当前元素。
func (b *builder) open(tag string, attrs map[string]string, push bool) (*Node, error) {
	b.nodes++
	if b.nodes > MaxNodes {
		return nil, fmt.Errorf("%w：节点超过 %d 个", ErrLimit, MaxNodes)
	}
	if len(b.stack) > MaxDepth {
		return nil, fmt.Errorf("%w：嵌套超过 %d 层", ErrLimit, MaxDepth)
	}
	n := &Node{Tag: tag, Attrs: attrs}
	p := b.top()
	p.Children = append(p.Children, n)
	if push {
		b.stack = append(b.stack, n)
	}
	return n, nil
}

// closeTag 关闭最近一个同名元素（HTML 容错：没有对应的开始标签时忽略）。
func (b *builder) closeTag(tag string) {
	for i := len(b.stack) - 1; i > 0; i-- {
		if b.stack[i].Tag == tag {
			b.stack = b.stack[:i]
			return
		}
	}
}

func (b *builder) text(s string) {
	n := b.top()
	if len(n.buf) >= maxNodeText || s == "" {
		return
	}
	if len(n.buf) > 0 && n.textKids != len(n.Children) {
		n.buf = append(n.buf, ' ')
	}
	if room := maxNodeText - len(n.buf); len(s) > room {
		s = s[:max(room, 0)]
	}
	n.buf = append(n.buf, s...)
	n.textKids = len(n.Children)
}

// finish 把累积的文本转为 Text（遍历由节点数上限约束）。
func (b *builder) finish() *Node {
	var walk func(n *Node)
	walk = func(n *Node) {
		if len(n.buf) > 0 {
			n.Text, n.buf = string(n.buf), nil
		}
		for _, c := range n.Children {
			walk(c)
		}
	}
	walk(b.root)
	return b.root
}

// ParseHTML 解析 HTML 页面。脚本、样式的内容被丢弃。
func ParseHTML(ctx context.Context, data []byte) (*Node, error) {
	b := newBuilder(ctx)
	z := html.NewTokenizer(bytes.NewReader(data))
	z.SetMaxBuf(len(data) + 1)
	skip := "" // 正在跳过的脚本/样式元素
	for {
		if err := b.tick(); err != nil {
			return nil, err
		}
		tt := z.Next()
		switch tt {
		case html.ErrorToken:
			if z.Err() == io.EOF {
				return b.finish(), nil
			}
			return nil, z.Err()
		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			tag := strings.ToLower(string(name))
			attrs := map[string]string{}
			for hasAttr {
				var k, v []byte
				k, v, hasAttr = z.TagAttr()
				if len(attrs) < 32 {
					attrs[strings.ToLower(string(k))] = string(v)
				}
			}
			if skip != "" {
				continue
			}
			push := tt == html.StartTagToken && !voidTags[tag]
			if _, err := b.open(tag, attrs, push); err != nil {
				return nil, err
			}
			if push && rawTags[tag] {
				skip = tag
			}
		case html.EndTagToken:
			name, _ := z.TagName()
			tag := strings.ToLower(string(name))
			if skip != "" && tag != skip {
				continue
			}
			skip = ""
			b.closeTag(tag)
		case html.TextToken:
			if skip == "" {
				b.text(string(z.Text()))
			}
		}
	}
}

// ParseXML 解析 XML 页面。元素名、属性名去掉命名空间前缀并转为小写。不处理 DTD 和外部实体。
func ParseXML(ctx context.Context, data []byte) (*Node, error) {
	b := newBuilder(ctx)
	d := xml.NewDecoder(bytes.NewReader(data))
	d.Strict = true
	d.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		switch strings.ToLower(label) {
		case "utf-8", "us-ascii", "ascii":
			return input, nil
		}
		return nil, fmt.Errorf("不支持的字符集 %q", label)
	}
	for {
		if err := b.tick(); err != nil {
			return nil, err
		}
		tok, err := d.RawToken()
		if err == io.EOF {
			if len(b.stack) != 1 {
				return nil, errors.New("XML 不完整")
			}
			return b.finish(), nil
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			attrs := map[string]string{}
			for _, a := range t.Attr {
				if a.Name.Space == "xmlns" || a.Name.Local == "xmlns" {
					continue
				}
				if len(attrs) < 32 {
					attrs[strings.ToLower(a.Name.Local)] = a.Value
				}
			}
			if _, err := b.open(strings.ToLower(t.Name.Local), attrs, true); err != nil {
				return nil, err
			}
		case xml.EndElement:
			tag := strings.ToLower(t.Name.Local)
			if len(b.stack) < 2 || b.top().Tag != tag {
				return nil, fmt.Errorf("XML 结束标签 %q 不匹配", t.Name.Local)
			}
			b.stack = b.stack[:len(b.stack)-1]
		case xml.CharData:
			b.text(string(t))
		case xml.Directive:
			return nil, errors.New("不支持 XML 指令（DTD）")
		}
	}
}

// ParseJSON 把 JSON 转成元素树：根为 json；对象成员成为以键名为标签的子元素；
// 数组的每一项成为与数组同名的子元素（因此 //supplies 依次得到每一项）；标量值是元素的文本。
func ParseJSON(ctx context.Context, data []byte) (*Node, error) {
	b := newBuilder(ctx)
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	// 每层记录：是否对象、当前键名、数组的元素名
	type frame struct {
		obj     bool
		key     string
		arrName string
	}
	var frames []frame
	name := "json" // 下一个值的元素名
	val := func(push bool) (*Node, error) {
		n, err := b.open(strings.ToLower(name), nil, push)
		if n != nil {
			n.Key = len(frames) > 0 // 根元素 json 之外的名字都来自键名
		}
		return n, err
	}
	afterValue := func() {
		if n := len(frames); n > 0 {
			if frames[n-1].obj {
				name = ""
			} else {
				name = frames[n-1].arrName
			}
		}
	}
	for {
		if err := b.tick(); err != nil {
			return nil, err
		}
		tok, err := d.Token()
		if err == io.EOF {
			if len(frames) != 0 {
				return nil, errors.New("JSON 不完整")
			}
			return b.finish(), nil
		}
		if err != nil {
			return nil, err
		}
		inObj := len(frames) > 0 && frames[len(frames)-1].obj
		switch t := tok.(type) {
		case json.Delim:
			if (t == '{' || t == '[') && len(frames) >= MaxDepth {
				return nil, fmt.Errorf("%w：嵌套超过 %d 层", ErrLimit, MaxDepth)
			}
			switch t {
			case '{':
				if _, err := val(true); err != nil {
					return nil, err
				}
				frames = append(frames, frame{obj: true})
				name = ""
			case '[':
				// 数组本身不建元素：每一项都以数组的名字出现在父元素下
				frames = append(frames, frame{arrName: name})
			case '}':
				frames = frames[:len(frames)-1]
				b.stack = b.stack[:len(b.stack)-1]
				afterValue()
			case ']':
				frames = frames[:len(frames)-1]
				afterValue()
			}
			continue
		case string:
			if inObj && name == "" {
				if len(t) > MaxTextBytes {
					return nil, fmt.Errorf("%w：JSON 键名过长", ErrLimit)
				}
				name = t
				continue
			}
			n, err := val(false)
			if err != nil {
				return nil, err
			}
			if len(t) > maxNodeText {
				t = clip(t[:maxNodeText])
			}
			n.Text = t
		case json.Number:
			n, err := val(false)
			if err != nil {
				return nil, err
			}
			n.Text = t.String()
		case bool:
			n, err := val(false)
			if err != nil {
				return nil, err
			}
			n.Text = fmt.Sprint(t)
		case nil:
			if _, err := val(false); err != nil {
				return nil, err
			}
		}
		afterValue()
	}
}

// Parse 按格式解析页面。
func Parse(ctx context.Context, format string, data []byte) (*Node, error) {
	if !utf8.Valid(data) && format != FormatHTML {
		return nil, errors.New("页面不是 UTF-8")
	}
	switch format {
	case FormatHTML:
		return ParseHTML(ctx, data)
	case FormatXML:
		return ParseXML(ctx, data)
	case FormatJSON:
		return ParseJSON(ctx, data)
	}
	return nil, fmt.Errorf("不支持的格式 %q", format)
}

// 页面格式。
const (
	FormatHTML = "html"
	FormatXML  = "xml"
	FormatJSON = "json"
)
