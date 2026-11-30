package ews

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// 选择器语法（XPath 的一个很小的子集，没有函数调用和正则）：
//
//	selector := [ "/" | "//" ] step { ( "/" | "//" ) step } [ "/" terminal ] | terminal
//	step     := ( name | "*" | "." ) { "[" pred "]" }
//	pred     := 整数（第 n 个，从 1 开始） | "@" name [ "=" 引号字符串 ]
//	terminal := "text()" | "@" name
//
// 开头没有斜杠或是单个 "/" 时从当前节点的子元素开始；"//" 表示任意深度的后代。
// [n] 是对同一个上下文节点、这一步得到的结果按文档顺序取第 n 个。
// 名称不区分大小写；XML 命名空间前缀会被忽略（写 dd:Level 与 Level 相同）。
// text() 是元素及其后代的全部文本（合并空白，最长 MaxTextBytes 字节）。

const maxSelectorLen = 256

type predicate struct {
	nth   int    // >0：第 n 个
	attr  string // 属性名
	value string
	eq    bool // 是否比较值
}

type step struct {
	desc  bool   // "//"
	name  string // 小写；"*" 任意；"." 自身
	preds []predicate
}

// Selector 是编译好的选择器。
type Selector struct {
	src      string
	steps    []step
	text     bool   // 以 text() 结尾
	attr     string // 以 @name 结尾
	terminal bool
}

func (s *Selector) String() string { return s.src }

// Compile 编译选择器。
func Compile(src string) (*Selector, error) {
	if len(src) == 0 || len(src) > maxSelectorLen {
		return nil, fmt.Errorf("选择器为空或超过 %d 字节", maxSelectorLen)
	}
	p := &selParser{s: src}
	sel, err := p.parse()
	if err != nil {
		return nil, fmt.Errorf("选择器 %q：%w", src, err)
	}
	sel.src = src
	return sel, nil
}

type selParser struct {
	s string
	i int
}

func (p *selParser) peek(prefix string) bool { return strings.HasPrefix(p.s[p.i:], prefix) }

func isNameByte(c byte, first bool) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
		return true
	case c >= '0' && c <= '9', c == '-', c == '.', c == ':':
		return !first
	}
	return false
}

func (p *selParser) name() (string, error) {
	start := p.i
	for p.i < len(p.s) && isNameByte(p.s[p.i], p.i == start) {
		p.i++
	}
	if p.i == start {
		return "", fmt.Errorf("第 %d 个字符处应为名称", start+1)
	}
	n := strings.ToLower(p.s[start:p.i])
	if k := strings.LastIndexByte(n, ':'); k >= 0 { // 去掉命名空间前缀
		n = n[k+1:]
	}
	if n == "" {
		return "", fmt.Errorf("第 %d 个字符处的名称无效", start+1)
	}
	return n, nil
}

func (p *selParser) parse() (*Selector, error) {
	sel := &Selector{}
	first := true
	for p.i < len(p.s) {
		desc := false
		switch {
		case p.peek("//"):
			desc, p.i = true, p.i+2
		case p.peek("/"):
			p.i++
		case !first:
			return nil, fmt.Errorf("第 %d 个字符处应为 /", p.i+1)
		}
		first = false
		// 结尾项
		if p.peek("text()") {
			if desc {
				return nil, errors.New("text() 前不能是 //")
			}
			p.i += len("text()")
			sel.text, sel.terminal = true, true
			break
		}
		if p.peek("@") {
			if desc {
				return nil, errors.New("@属性 前不能是 //")
			}
			p.i++
			n, err := p.name()
			if err != nil {
				return nil, err
			}
			sel.attr, sel.terminal = n, true
			break
		}
		st := step{desc: desc}
		switch {
		case p.peek("*"):
			st.name, p.i = "*", p.i+1
		case p.peek(".") && !p.peek(".."):
			if desc {
				return nil, errors.New(". 前不能是 //")
			}
			st.name, p.i = ".", p.i+1
		default:
			n, err := p.name()
			if err != nil {
				return nil, err
			}
			st.name = n
		}
		for p.peek("[") {
			p.i++
			pr, err := p.pred()
			if err != nil {
				return nil, err
			}
			st.preds = append(st.preds, pr)
			if !p.peek("]") {
				return nil, fmt.Errorf("第 %d 个字符处应为 ]", p.i+1)
			}
			p.i++
		}
		sel.steps = append(sel.steps, st)
		if len(sel.steps) > 16 {
			return nil, errors.New("步骤过多")
		}
	}
	if p.i != len(p.s) {
		return nil, fmt.Errorf("第 %d 个字符处有多余内容", p.i+1)
	}
	if len(sel.steps) == 0 && !sel.terminal {
		return nil, errors.New("没有内容")
	}
	return sel, nil
}

func (p *selParser) pred() (predicate, error) {
	var pr predicate
	if p.peek("@") {
		p.i++
		n, err := p.name()
		if err != nil {
			return pr, err
		}
		pr.attr = n
		if p.peek("=") {
			p.i++
			if p.i >= len(p.s) || (p.s[p.i] != '\'' && p.s[p.i] != '"') {
				return pr, errors.New("属性值要用引号")
			}
			q := p.s[p.i]
			end := strings.IndexByte(p.s[p.i+1:], q)
			if end < 0 {
				return pr, errors.New("引号没有闭合")
			}
			pr.value, pr.eq = p.s[p.i+1:p.i+1+end], true
			p.i += end + 2
		}
		return pr, nil
	}
	start := p.i
	for p.i < len(p.s) && p.s[p.i] >= '0' && p.s[p.i] <= '9' {
		p.i++
	}
	n, err := strconv.Atoi(p.s[start:p.i])
	if err != nil || n < 1 || n > MaxNodes {
		return pr, fmt.Errorf("第 %d 个字符处应为正整数或 @属性", start+1)
	}
	pr.nth = n
	return pr, nil
}

// evaluator 在一页内共享访问预算。
type evaluator struct {
	ctx    context.Context
	visits int
	max    int
}

func newEvaluator(ctx context.Context) *evaluator { return &evaluator{ctx: ctx, max: MaxVisits} }

func (e *evaluator) visit() error {
	e.visits++
	if e.visits > e.max {
		return fmt.Errorf("%w：选择器访问节点超过 %d 个", ErrLimit, e.max)
	}
	if e.visits%ctxEvery == 0 {
		return e.ctx.Err()
	}
	return nil
}

func (st step) matches(n *Node) bool {
	if st.name != "*" && st.name != "." && n.Tag != st.name {
		return false
	}
	for _, pr := range st.preds {
		if pr.attr == "" {
			continue
		}
		v, ok := n.Attrs[pr.attr]
		if !ok || pr.eq && v != pr.value {
			return false
		}
	}
	return true
}

func (st step) nth() []int {
	var out []int
	for _, pr := range st.preds {
		if pr.nth > 0 {
			out = append(out, pr.nth)
		}
	}
	return out
}

// apply 对一个上下文节点执行一步。
func (e *evaluator) apply(st step, ctx *Node) ([]*Node, error) {
	var out []*Node
	if st.name == "." {
		if st.matches(ctx) {
			out = append(out, ctx)
		}
	} else if st.desc {
		var walk func(n *Node) error
		walk = func(n *Node) error {
			for _, c := range n.Children {
				if err := e.visit(); err != nil {
					return err
				}
				if st.matches(c) {
					out = append(out, c)
				}
				if err := walk(c); err != nil {
					return err
				}
			}
			return nil
		}
		if err := walk(ctx); err != nil {
			return nil, err
		}
	} else {
		for _, c := range ctx.Children {
			if err := e.visit(); err != nil {
				return nil, err
			}
			if st.matches(c) {
				out = append(out, c)
			}
		}
	}
	for _, n := range st.nth() {
		if n > len(out) {
			return nil, nil
		}
		out = out[n-1 : n]
	}
	return out, nil
}

// nodes 返回选择器（不含结尾项）选中的元素，按文档顺序、去重。
func (e *evaluator) nodes(s *Selector, ctx *Node) ([]*Node, error) {
	cur := []*Node{ctx}
	for _, st := range s.steps {
		var next []*Node
		seen := map[*Node]bool{}
		for _, c := range cur {
			r, err := e.apply(st, c)
			if err != nil {
				return nil, err
			}
			for _, n := range r {
				if !seen[n] {
					seen[n] = true
					next = append(next, n)
				}
			}
		}
		cur = next
		if len(cur) == 0 {
			break
		}
	}
	return cur, nil
}

// value 返回第一个选中元素的值：text() 或属性；没有结尾项时为 text()。ok 为 false 表示没有选中。
func (e *evaluator) value(s *Selector, ctx *Node) (string, bool, error) {
	ns, err := e.nodes(s, ctx)
	if err != nil || len(ns) == 0 {
		return "", false, err
	}
	n := ns[0]
	if s.attr != "" {
		v, ok := n.Attrs[s.attr]
		return clip(strings.Join(strings.Fields(v), " ")), ok, nil
	}
	var b strings.Builder
	var walk func(n *Node) error
	walk = func(n *Node) error {
		if err := e.visit(); err != nil {
			return err
		}
		if b.Len() <= MaxTextBytes {
			b.WriteString(n.Text)
			b.WriteByte(' ')
		}
		for _, c := range n.Children {
			if err := walk(c); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(n); err != nil {
		return "", false, err
	}
	return clip(strings.Join(strings.Fields(b.String()), " ")), true, nil
}

// clip 截断到 MaxTextBytes 字节（不截断半个 UTF-8 字符）。
func clip(s string) string {
	if len(s) <= MaxTextBytes {
		return s
	}
	s = s[:MaxTextBytes]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}
