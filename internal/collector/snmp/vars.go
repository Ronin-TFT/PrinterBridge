package snmp

import (
	"bytes"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
)

// Vars 是 OID（不带前导点）到值的映射。值的类型只有三种：
// []byte（OctetString）、int64（各类整数）、string（OID / IP 地址）。
type Vars map[string]any

// Str 以字符串形式读取一个值。非 UTF-8 的字节会尝试按 GBK 解码（国产打印机常见）。
func (v Vars) Str(oid string) string {
	switch x := v[oid].(type) {
	case []byte:
		return DecodeText(x)
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	}
	return ""
}

// Int 以整数形式读取一个值，第二个返回值表示是否存在。
func (v Vars) Int(oid string) (int64, bool) {
	switch x := v[oid].(type) {
	case int64:
		return x, true
	case []byte:
		n, err := strconv.ParseInt(strings.TrimSpace(string(x)), 10, 64)
		return n, err == nil
	}
	return 0, false
}

// Bytes 读取原始字节。
func (v Vars) Bytes(oid string) []byte {
	if b, ok := v[oid].([]byte); ok {
		return b
	}
	return nil
}

// Column 返回某一表列下的所有行：行索引（OID 后缀）-> OID 全名。
func (v Vars) Column(col string) map[string]string {
	prefix := col + "."
	out := map[string]string{}
	for oid := range v {
		if strings.HasPrefix(oid, prefix) {
			out[oid[len(prefix):]] = oid
		}
	}
	return out
}

// HasPrefix 判断是否存在某个子树下的任意 OID。
func (v Vars) HasPrefix(root string) bool {
	prefix := root + "."
	for oid := range v {
		if strings.HasPrefix(oid, prefix) {
			return true
		}
	}
	return false
}

// DecodeText 把打印机返回的字节转成可读字符串：去掉结尾的 NUL 和空白，
// 合法 UTF-8 直接返回，否则尝试 GBK（GB18030 兼容）解码。
func DecodeText(b []byte) string {
	b = bytes.TrimRight(b, "\x00 \t\r\n")
	if utf8.Valid(b) {
		return string(b)
	}
	if out, err := simplifiedchinese.GB18030.NewDecoder().Bytes(b); err == nil && utf8.Valid(out) {
		return string(out)
	}
	return strings.ToValidUTF8(string(b), "?")
}
