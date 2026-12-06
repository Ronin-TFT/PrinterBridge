// Package redact 提供 dump 导出时的通用脱敏：去掉 IP、MAC、URL 中的主机名，
// 以及已知的设备标识（序列号、主机名、位置等）在任意文本中的出现。
package redact

import (
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// Placeholder 是替换后的占位文本。
const Placeholder = "REDACTED"

var (
	macRe  = regexp.MustCompile(`(?i)\b(?:[0-9a-f]{2}[:-]){5}[0-9a-f]{2}\b`)
	ipv4Re = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	// IPv6 候选：由十六进制、冒号、点（IPv4 映射）和 %zone 组成、至少含两个冒号的片段，
	// 再用 netip 校验是否真的是地址，整段替换（避免只替换一部分而泄露前缀）
	ipv6CandRe = regexp.MustCompile(`(?i)[0-9a-f:.]*:[0-9a-f:.]*:[0-9a-f:.]*(?:%[0-9a-z_.-]+)?`)
	// URL：主机、路径和查询参数都可能含标识或密钥，只保留协议
	urlRe         = regexp.MustCompile(`(?i)\b((?:ipps?|https?|socket|lpd)://)[^\s"<>]+`)
	placeholderRe = regexp.MustCompile(`(?i)` + Placeholder)
	// 邮箱地址：本地部分可以是带引号的字符串，或 RFC 5322 允许的字符（含非 ASCII 字母数字）
	emailRe = regexp.MustCompile("(?i)(?:\"(?:[^\"\\\\\\r\\n]|\\\\.)*\"|[\\p{L}\\p{N}!#$%&'*+/=?^_\x60{|}~.-]+)@[\\p{L}\\p{N}-]+(?:\\.[\\p{L}\\p{N}-]+)+")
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
	// short 是登记过的短严格标识（2–3 字节），只按整词匹配，避免误伤
	short map[string]bool
	// keep 是整段内容等于它时不去掉名称的型号文本（小写）
	keep map[string]bool
	// keepVar 是保留型号经模式脱敏后的样子（小写），只用于 ModelText，不在 Kept 中列出
	keepVar map[string]bool
	// strict 是登记过的严格标识（小写）：不论登记先后，都不能作为型号保留
	strict map[string]bool
}

// AddIdentifier 登记一个标识（如序列号、主机名）。太短的值容易误伤正常文本，会被忽略。
func (s *Scrubber) AddIdentifier(id string) { s.add(id, false) }

// add 登记标识。strict 为 true 时（联系人、位置等），2–3 字节的短值也登记，按整词匹配。
func (s *Scrubber) add(id string, strict bool) {
	// 文本会先按模式脱敏（IP、URL 等）再匹配标识，调用方也可能把控制字符换成空格，
	// 所以也登记标识的这些变体，否则 “Alice 10.0.0.5” 先变成 “Alice 0.0.0.0” 就匹配不上了
	for _, v := range variants(id) {
		s.addOne(v, strict)
	}
}

// variants 返回标识规范化后的形式，以及控制字符换成空格、经模式脱敏后的不同变体。
func variants(id string) []string {
	t := normalize(id)
	out := []string{t}
	seen := map[string]bool{t: true}
	for _, base := range []string{t, normalize(ControlToSpace(t))} {
		for _, v := range []string{base, scrubPatterns(base)} {
			v = normalize(v)
			if !seen[v] && hasOwnText(v) {
				seen[v] = true
				out = append(out, v)
			}
		}
	}
	return out
}

// ControlToSpace 把控制字符换成空格（换行、回车和制表符保留）。
func ControlToSpace(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\r' && r != '\t' && unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// foldKey 返回不区分大小写的比较键：每个字符取其简单大小写折叠集合中最小的那个，
// 与 strings.EqualFold 和正则 (?i) 的规则一致（如 Σ、σ、ς 得到同一个键）。
func foldKey(s string) string {
	return strings.Map(func(r rune) rune {
		min := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < min {
				min = f
			}
		}
		return min
	}, s)
}

// hasOwnText 判断模式脱敏后的文本是否还剩下占位符和标点以外的内容。
func hasOwnText(v string) bool {
	for _, p := range []string{Placeholder, "0.0.0.0", "000000000000", "00:00:00:00:00:00"} {
		v = strings.ReplaceAll(v, p, "")
	}
	return strings.IndexFunc(v, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) >= 0
}

func (s *Scrubber) addOne(id string, strict bool) {
	// 打印机可能返回非法 UTF-8；非法字节统一换成 U+FFFD 再编译正则，
	// Go 正则在匹配原文时也把非法字节当作 U+FFFD，因此仍能命中原文
	// 用 []rune 转换：每个非法字节各变成一个 U+FFFD，与正则逐字节解码的方式一致
	// （strings.ToValidUTF8 会把连续的非法字节合并成一个，导致匹配不上）
	id = normalize(id)
	if len(id) < 2 || (len(id) < 4 && !strict) || strings.EqualFold(id, Placeholder) {
		return
	}
	if len(id) < 4 {
		if s.short == nil {
			s.short = map[string]bool{}
		}
		s.short[id] = true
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
		re, err := regexp.Compile("(?i)" + wordBound(x, s.short[x]))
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
		s.keep, s.keepVar, s.strict = map[string]bool{}, map[string]bool{}, map[string]bool{}
	}
	for _, id := range ids.Strict {
		s.add(id, true)
		for _, f := range forms(id) {
			s.strict[f] = true
			delete(s.keep, f)
			delete(s.keepVar, f)
		}
	}
	for _, id := range ids.Names {
		fs := forms(id)
		isStrict := false
		for _, f := range fs {
			isStrict = isStrict || s.strict[f]
		}
		for _, m := range models {
			if !isStrict && looksLikeModel(m) && strings.EqualFold(normalize(m), normalize(id)) {
				s.keep[fs[0]] = true
				// 型号的变体（如 IPP 导出的结果再次经过 ModelText）仍保留
				for _, f := range fs[1:] {
					s.keepVar[f] = true
				}
			}
		}
		s.AddIdentifier(id)
	}
}

// normalize 去掉首尾空白和 NUL，非法 UTF-8 字节各换成 U+FFFD（见 addOne）。
// 登记、严格标识判断和型号保留都用同一个形式，避免键对不上。
func normalize(id string) string {
	return string([]rune(strings.TrimFunc(id, func(r rune) bool { return r == 0 || unicode.IsSpace(r) })))
}

// forms 返回标识各个变体（见 variants）的比较键，第一个是规范化后的原文。
func forms(id string) []string {
	vs := variants(id)
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = foldKey(v)
	}
	return out
}

// wordBound 返回标识的正则；短标识在以字母数字开头、结尾的一侧加整词边界。
func wordBound(x string, short bool) string {
	q := regexp.QuoteMeta(x)
	if !short {
		return q
	}
	isWord := func(b byte) bool {
		return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
	}
	if isWord(x[0]) {
		q = `\b` + q
	}
	if isWord(x[len(x)-1]) {
		q += `\b`
	}
	return q
}

var vendorRe = regexp.MustCompile(`(?i)\b(hp|hewlett|canon|epson|brother|ricoh|kyocera|konica|minolta|lexmark|xerox|fuji\w*|samsung|sharp|toshiba|oki|dell|zebra|tsc|pantum|lenovo|deli|toec|aurora|lanxum|utax|develop)\b|奔图|联想|得力|光电通|汉光|立思辰|震旦|惠普|佳能|爱普生|兄弟|理光|京瓷|施乐`)

func looksLikeModel(s string) bool {
	return strings.ContainsAny(s, "0123456789") && vendorRe.MatchString(s)
}

// Text 对一段文本脱敏。
func (s *Scrubber) Text(t string) string { return s.scrub(t, nil) }

// ModelText 对型号字段脱敏：整段内容就是保留的型号时，只去掉其中的其他标识（见 AddIDs）。
func (s *Scrubber) ModelText(t string) string {
	fs := forms(t)
	if !s.keep[fs[0]] && !s.keepVar[fs[0]] {
		return s.scrub(t, nil)
	}
	// 同时跳过型号经模式脱敏后登记的那一份（见 add）；严格标识永远不跳过
	skip := map[string]bool{}
	for _, f := range fs {
		if !s.strict[f] {
			skip[f] = true
		}
	}
	return s.scrub(t, skip)
}

// Kept 返回与打印机名称相同、但作为型号保留的文字，供用户确认。
func (s *Scrubber) Kept() []string {
	var out []string
	for _, id := range s.ids {
		if s.keep[foldKey(id)] {
			out = append(out, id)
		}
	}
	return out
}

func (s *Scrubber) scrub(t string, skip map[string]bool) string {
	// 先按模式去掉 URL、邮箱、序列号等，再去掉已知标识，最后再按模式检查一遍：
	// 已知标识（如联系人 “SN”、“https”）先被替换会破坏后面的模式匹配
	t = scrubPatterns(t)
	for i, re := range s.res {
		if !skip[foldKey(s.ids[i])] {
			t = replaceOutside(re, t)
		}
	}
	return scrubPatterns(t)
}

// replaceOutside 把 re 的匹配替换为占位符，但跳过切开已有占位符的匹配（只覆盖占位符的一部分），
// 保证再脱敏一次结果不变（如标识 “ACTED” 不会把 “REDACTED” 改成 “REDREDACTED”）；
// 完整包含占位符的匹配照常替换（如 “Alice REDACTED”）。
func replaceOutside(re *regexp.Regexp, t string) string {
	ms := re.FindAllStringIndex(t, -1)
	if ms == nil {
		return t
	}
	ph := placeholderRe.FindAllStringIndex(t, -1)
	var b strings.Builder
	last := 0
	for _, m := range ms {
		overlap := false
		for _, p := range ph {
			if m[0] < p[1] && p[0] < m[1] && !(m[0] <= p[0] && p[1] <= m[1]) {
				overlap = true
				break
			}
		}
		if overlap {
			continue
		}
		b.WriteString(t[last:m[0]])
		b.WriteString(Placeholder)
		last = m[1]
	}
	b.WriteString(t[last:])
	return b.String()
}

func scrubPatterns(t string) string {
	t = urlRe.ReplaceAllString(t, "${1}"+Placeholder)
	t = emailRe.ReplaceAllString(t, Placeholder)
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
