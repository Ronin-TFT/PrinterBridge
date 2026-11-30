// Package redact 提供 dump 导出时的通用脱敏：去掉 IP、MAC、URL 中的主机名，
// 以及已知的设备标识（序列号、主机名、位置等）在任意文本中的出现。
package redact

import (
	"net/netip"
	"regexp"
	"sort"
	"strings"
)

// Placeholder 是替换后的占位文本。
const Placeholder = "REDACTED"

var (
	macRe  = regexp.MustCompile(`(?i)\b(?:[0-9a-f]{2}[:-]){5}[0-9a-f]{2}\b`)
	ipv4Re = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	// IPv6 候选：由十六进制、冒号、点（IPv4 映射）和 %zone 组成、至少含两个冒号的片段，
	// 再用 netip 校验是否真的是地址，整段替换（避免只替换一部分而泄露前缀）
	ipv6CandRe = regexp.MustCompile(`(?i)[0-9a-f:.]*:[0-9a-f:.]*:[0-9a-f:.]*(?:%[0-9a-z_.-]+)?`)
	// URL 中的主机部分（含端口）
	urlRe = regexp.MustCompile(`(?i)\b((?:ipps?|https?|socket|lpd)://)[^/\s"'<>]+`)
	// 文本里带标签的序列号：标签后有分隔符（“S/N: ABC123”“序列号：…”），
	// 或施乐耗材描述里分号后直接相连的 “;SN3A4B5C6D”。值至少 6 位、含数字
	serialRe = regexp.MustCompile(`(?i)((?:\b(?:s/n|sn|serial(?:\s*(?:no|number|num))?\.?)|序列号)[:：#=\s]+|[;,]\s*sn)([a-z0-9-]*[0-9][a-z0-9-]*)`)
	// 没有分隔符的 MAC（12 位十六进制）
	// 标明了是 MAC 的 12 位值，纯数字也替换
	labeledMACRe = regexp.MustCompile(`(?i)(\bmac(?:\s*(?:address|addr))?|地址)([:：=\s]*)[0-9a-f]{12}\b`)
	bareMACRe    = regexp.MustCompile(`(?i)\b[0-9a-f]{12}\b`)
	// mDNS 主机名
	localRe = regexp.MustCompile(`(?i)\b[a-z0-9][a-z0-9-]*\.local\b\.?`)
)

// Scrubber 记录需要从所有文本中去除的标识。
type Scrubber struct {
	ids []string
	res []*regexp.Regexp // 与 ids 一一对应，不区分大小写
	// keep 是整段内容等于它时不去掉名称的型号文本（小写）
	keep map[string]bool
	// strict 是登记过的严格标识（小写）：不论登记先后，都不能作为型号保留
	strict map[string]bool
}

// AddIdentifier 登记一个标识（如序列号、主机名）。太短的值容易误伤正常文本，会被忽略。
func (s *Scrubber) AddIdentifier(id string) {
	// 打印机可能返回非法 UTF-8；非法字节统一换成 U+FFFD 再编译正则，
	// Go 正则在匹配原文时也把非法字节当作 U+FFFD，因此仍能命中原文
	// 用 []rune 转换：每个非法字节各变成一个 U+FFFD，与正则逐字节解码的方式一致
	// （strings.ToValidUTF8 会把连续的非法字节合并成一个，导致匹配不上）
	id = string([]rune(strings.TrimSpace(strings.Trim(id, "\x00"))))
	if len(id) < 4 || strings.EqualFold(id, Placeholder) {
		return
	}
	for _, x := range s.ids {
		if x == id {
			return
		}
	}
	s.ids = append(s.ids, id)
	// 长的先替换，避免短标识先替换后长标识匹配不上
	sort.Slice(s.ids, func(i, j int) bool { return len(s.ids[i]) > len(s.ids[j]) })
	// 用正则做不区分大小写的匹配：它按原文的字节位置返回结果，
	// 不会因为大小写转换改变字节长度（如开尔文符号 K → k）而越界
	s.res = s.res[:0]
	for _, x := range s.ids {
		re, err := regexp.Compile("(?i)" + regexp.QuoteMeta(x))
		if err != nil { // 理论上不会发生；退化为精确字面匹配，绝不跳过
			re = regexp.MustCompile(regexp.QuoteMeta(string([]rune(x))))
		}
		s.res = append(s.res, re)
	}
}

// IDs 是一台设备的标识。Strict（序列号、UUID、联系人、位置）总是去掉；
// Names（打印机名、主机名、描述）的出厂默认值常常就是型号，见 AddIDs。
type IDs struct {
	Strict []string
	Names  []string
}

// AddIDs 登记一组标识；models 是固件给出的型号文本。
// 名称与型号完全相同、并且看起来确实是型号（含品牌和数字）时，型号字段（ModelText）
// 里保留它，否则导出的数据识别不出机型；它在其他文字里出现仍会去掉。
func (s *Scrubber) AddIDs(ids IDs, models ...string) {
	if s.keep == nil {
		s.keep, s.strict = map[string]bool{}, map[string]bool{}
	}
	for _, id := range ids.Strict {
		s.AddIdentifier(id)
		low := strings.ToLower(strings.TrimSpace(id))
		s.strict[low] = true
		delete(s.keep, low)
	}
	for _, id := range ids.Names {
		for _, m := range models {
			low := strings.ToLower(strings.TrimSpace(id))
			if !s.strict[low] && looksLikeModel(m) && strings.EqualFold(strings.TrimSpace(m), strings.TrimSpace(id)) {
				s.keep[low] = true
			}
		}
		s.AddIdentifier(id)
	}
}

var vendorRe = regexp.MustCompile(`(?i)\b(hp|hewlett|canon|epson|brother|ricoh|kyocera|konica|minolta|lexmark|xerox|fuji\w*|samsung|sharp|toshiba|oki|dell|zebra|tsc|pantum|lenovo|deli|toec|aurora|lanxum|utax|develop)\b|奔图|联想|得力|光电通|汉光|立思辰|震旦|惠普|佳能|爱普生|兄弟|理光|京瓷|施乐`)

func looksLikeModel(s string) bool {
	return strings.ContainsAny(s, "0123456789") && vendorRe.MatchString(s)
}

// Text 对一段文本脱敏。
func (s *Scrubber) Text(t string) string { return s.scrub(t, "") }

// ModelText 对型号字段脱敏：整段内容就是保留的型号时，只去掉其中的其他标识（见 AddIDs）。
func (s *Scrubber) ModelText(t string) string {
	low := strings.ToLower(strings.TrimSpace(t))
	if !s.keep[low] {
		low = ""
	}
	return s.scrub(t, low)
}

// Kept 返回与打印机名称相同、但作为型号保留的文字，供用户确认。
func (s *Scrubber) Kept() []string {
	var out []string
	for _, id := range s.ids {
		if s.keep[strings.ToLower(id)] {
			out = append(out, id)
		}
	}
	return out
}

func (s *Scrubber) scrub(t, skip string) string {
	for i, re := range s.res {
		if skip == "" || strings.ToLower(s.ids[i]) != skip {
			t = re.ReplaceAllLiteralString(t, Placeholder)
		}
	}
	t = urlRe.ReplaceAllString(t, "${1}"+Placeholder)
	t = serialRe.ReplaceAllStringFunc(t, scrubSerial)
	t = macRe.ReplaceAllString(t, "00:00:00:00:00:00")
	t = labeledMACRe.ReplaceAllString(t, "${1}${2}000000000000")
	t = bareMACRe.ReplaceAllStringFunc(t, scrubBareMAC)
	t = ipv4Re.ReplaceAllString(t, "0.0.0.0")
	t = ipv6CandRe.ReplaceAllStringFunc(t, scrubIPv6)
	t = localRe.ReplaceAllString(t, Placeholder+".local")
	return t
}

func scrubSerial(m string) string {
	g := serialRe.FindStringSubmatch(m)
	// “;SNMPv2c” 不是序列号
	if len(g[2]) < 6 || strings.HasPrefix(strings.ToLower(g[2]), "mpv") {
		return m
	}
	return g[1] + Placeholder
}

// scrubBareMAC 只替换同时含字母和数字的，避免误伤日期等纯数字。
func scrubBareMAC(m string) string {
	if strings.ContainsAny(m, "0123456789") && strings.ContainsAny(strings.ToLower(m), "abcdef") {
		return "000000000000"
	}
	return m
}

// scrubIPv6 在候选片段中找出所有合法的 IPv6 地址（可带 %zone）并整段替换为 "::"，
// 片段两端粘连的冒号、点等标点原样保留（如 "address:2001:db8::1" → "address:::"）。
func scrubIPv6(tok string) string {
	if len(tok) > 256 { // 异常长的片段不做逐段匹配，整体替换，宁可多删
		return "::"
	}
	var b strings.Builder
	i := 0
	for i < len(tok) {
		end := longestIPv6At(tok, i)
		if end > i {
			b.WriteString("::")
			i = end
			continue
		}
		b.WriteByte(tok[i])
		i++
	}
	return b.String()
}

// longestIPv6At 返回从 start 开始的最长合法 IPv6 地址（含可选 %zone）的结束位置；没有则返回 start。
func longestIPv6At(s string, start int) int {
	for end := len(s); end > start+1; end-- {
		cand := s[start:end]
		addr, _, _ := strings.Cut(cand, "%")
		if strings.Count(addr, ":") < 2 {
			continue
		}
		if a, err := netip.ParseAddr(addr); err == nil && a.Is6() {
			return end
		}
	}
	return start
}

// IP 对一个 IP 地址类型的值脱敏。
func IP(string) string { return "0.0.0.0" }
