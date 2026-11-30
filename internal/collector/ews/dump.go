package ews

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"sort"
	"strings"

	"github.com/Ronin-TFT/PrinterBridge/internal/redact"
)

// Fingerprint 是页面结构的指纹：出现过的元素路径（只有标签名，不含文本和属性值）及其哈希。
// 用于比对不同固件的页面结构，不包含任何设备数据。
type Fingerprint struct {
	Hash  string   `json:"hash"`
	Paths []string `json:"paths"`
}

const maxFingerprintPaths = 2000

// PageFingerprint 计算页面结构指纹。sc 不为 nil 时，含已登记设备标识的 JSON 键名同样替换。
func PageFingerprint(root *Node, sc *redact.Scrubber) Fingerprint {
	set := map[string]bool{}
	var walk func(n *Node, prefix string, depth int)
	walk = func(n *Node, prefix string, depth int) {
		for _, c := range n.Children {
			if len(set) >= maxFingerprintPaths {
				return
			}
			p := prefix + "/" + nodeName(c, sc)
			set[p] = true
			if depth < MaxDepth {
				walk(c, p, depth+1)
			}
		}
	}
	walk(root, "", 0)
	paths := make([]string, 0, len(set))
	for p := range set {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	h := sha256.Sum256([]byte(strings.Join(paths, "\n")))
	return Fingerprint{Hash: hex.EncodeToString(h[:]), Paths: paths}
}

// nodeName 返回导出用的标签名。JSON 键名可能是设备数据（如以序列号、用户名为键），
// 只保留像字段名的键（只有字母和下划线，不超过 32 个字符，且不含已登记的设备标识），其他替换为 #key。
func nodeName(n *Node, sc *redact.Scrubber) string {
	if !n.Key {
		return safeName(n.Tag)
	}
	if len(n.Tag) > 32 {
		return "#key"
	}
	for i := 0; i < len(n.Tag); i++ {
		c := n.Tag[i]
		if !(c >= 'a' && c <= 'z' || c == '_') {
			return "#key"
		}
	}
	if sc != nil && sc.Text(n.Tag) != n.Tag {
		return "#key"
	}
	return n.Tag
}

// safeName 只保留标签名中的安全字符。
func safeName(t string) string {
	if len(t) > 64 {
		return "#long"
	}
	for i := 0; i < len(t); i++ {
		if !isNameByte(t[i], false) {
			return "#key"
		}
	}
	return t
}

// RawNode 是脱敏后的页面元素（--ews-raw 导出）。
type RawNode struct {
	Tag      string            `json:"tag"`
	Attrs    map[string]string `json:"attrs,omitempty"`
	Text     string            `json:"text,omitempty"`
	Children []*RawNode        `json:"children,omitempty"`
	Omitted  string            `json:"omitted,omitempty"`
}

// 导出时保留值的属性（其他属性只保留名称）。
var keepAttrs = map[string]bool{"class": true, "id": true, "type": true, "colspan": true, "rowspan": true}

// 这些元素的文本和属性值一律不导出（表单输入、可能含账号信息的区域）。
var formTags = map[string]bool{"input": true, "textarea": true, "select": true, "option": true, "form": true, "button": true}

var (
	// 可能含个人信息的区域：地址簿、联系人、任务/作业记录、账号、日志
	sensitiveArea = regexp.MustCompile(`(?i)address|contact|phone|fax|email|mail|job|history|log|user|account|login|passw|secret|token|session|cookie|auth|serial|owner|location`)
	emailRe       = regexp.MustCompile(`(?i)[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}`)
	// 形如 key=value / key: value 的凭据
	credRe = regexp.MustCompile(`(?i)(pass(word|wd)?|pwd|secret|token|session|cookie|auth\w*|user(name)?|login|key)\s*[:=]\s*\S+`)
	// 较长的随机串（令牌、序列号、哈希等）
	tokenRe = regexp.MustCompile(`\b[A-Za-z0-9+/_=-]{16,}\b`)
	// 较长的数字串（电话、序列号、账号）
	digitsRe = regexp.MustCompile(`\d[\d\s-]{6,}\d`)
)

const maxRawText = 128

// scrubText 对导出的文本脱敏：IP、MAC、网址主机名、已知设备标识、邮箱、凭据、长随机串、长数字串。
func scrubText(s *redact.Scrubber, t string) string {
	t = strings.Join(strings.Fields(t), " ")
	t = clip(t)
	t = s.Text(t)
	t = emailRe.ReplaceAllString(t, redact.Placeholder)
	t = credRe.ReplaceAllString(t, redact.Placeholder)
	t = tokenRe.ReplaceAllStringFunc(t, func(m string) string {
		if strings.IndexFunc(m, func(r rune) bool { return r >= '0' && r <= '9' }) >= 0 {
			return redact.Placeholder
		}
		return m
	})
	t = digitsRe.ReplaceAllString(t, redact.Placeholder)
	if len(t) > maxRawText {
		t = clip(t[:maxRawText])
	}
	return t
}

// Redacted 返回脱敏后的页面结构（--ews-raw 导出）。scrub 中应已登记设备的序列号、主机名等标识。
// 规则：脚本和样式在解析时已丢弃；表单元素只保留标签名；只保留少数属性的值；
// id/class/name 看起来是地址簿、作业记录、账号等区域时整段省略；文本经过 scrubText。
func Redacted(root *Node, scrub *redact.Scrubber) *RawNode {
	var conv func(n *Node, depth int) *RawNode
	conv = func(n *Node, depth int) *RawNode {
		r := &RawNode{Tag: nodeName(n, scrub)}
		if formTags[n.Tag] {
			r.Omitted = "表单"
			return r
		}
		for k, v := range n.Attrs {
			if sensitiveArea.MatchString(k) || (k == "id" || k == "class" || k == "name") && sensitiveArea.MatchString(v) {
				r.Omitted = "可能含个人信息"
				return r
			}
			if r.Attrs == nil {
				r.Attrs = map[string]string{}
			}
			if keepAttrs[k] {
				r.Attrs[safeName(k)] = scrubText(scrub, v)
			} else {
				r.Attrs[safeName(k)] = ""
			}
		}
		if sensitiveArea.MatchString(n.Tag) {
			r.Omitted = "可能含个人信息"
			return r
		}
		r.Text = scrubText(scrub, n.Text)
		if depth >= MaxDepth {
			return r
		}
		for _, c := range n.Children {
			r.Children = append(r.Children, conv(c, depth+1))
		}
		return r
	}
	return conv(root, 0)
}
