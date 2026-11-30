package snmp

import (
	"bufio"
	"encoding/hex"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

// snmprec 是 snmpsim 使用的录制格式，每行 "OID|类型|值"。
// 这样 dump 出来的文件既能直接给 snmpsim 模拟器用，也能用于单元测试。
// 类型：2 Integer、4 OctetString、4x 十六进制 OctetString、5 Null、6 OID、
// 64 IpAddress、65 Counter32、66 Gauge32、67 TimeTicks、70 Counter64。

// ReadSnmprec 解析 snmprec 数据。
func ReadSnmprec(r io.Reader) (Vars, error) {
	v := Vars{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	line := 0
	for sc.Scan() {
		line++
		t := strings.TrimRight(sc.Text(), "\r")
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		parts := strings.SplitN(t, "|", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("第 %d 行格式错误：%q", line, t)
		}
		oid, tag, val := strings.TrimPrefix(parts[0], "."), parts[1], parts[2]
		switch tag {
		case "2", "65", "66", "67", "70":
			n, err := strconv.ParseInt(val, 10, 64)
			if err != nil {
				u, uerr := strconv.ParseUint(val, 10, 64)
				if uerr != nil {
					return nil, fmt.Errorf("第 %d 行整数无效：%q", line, val)
				}
				n = int64(u)
			}
			v[oid] = n
		case "4":
			v[oid] = []byte(val)
		case "4x":
			b, err := hex.DecodeString(val)
			if err != nil {
				return nil, fmt.Errorf("第 %d 行十六进制无效：%q", line, val)
			}
			v[oid] = b
		case "6", "64":
			v[oid] = val
		case "5":
			// Null，忽略
		default:
			// 其他类型按字符串保存，不中断
			v[oid] = val
		}
	}
	return v, sc.Err()
}

// WriteSnmprec 按 OID 顺序输出 snmprec 数据。
func WriteSnmprec(w io.Writer, v Vars, types map[string]string) error {
	oids := make([]string, 0, len(v))
	for k := range v {
		oids = append(oids, k)
	}
	sortOIDSuffixes(oids)
	bw := bufio.NewWriter(w)
	for _, oid := range oids {
		var tag, val string
		switch x := v[oid].(type) {
		case int64:
			tag, val = "2", strconv.FormatInt(x, 10)
			if t, ok := types[oid]; ok {
				tag = t
			}
		case []byte:
			if isPlainText(x) {
				tag, val = "4", string(x)
			} else {
				tag, val = "4x", hex.EncodeToString(x)
			}
		case string:
			tag, val = "6", x
			if t, ok := types[oid]; ok {
				tag = t
			}
		default:
			continue
		}
		if _, err := fmt.Fprintf(bw, "%s|%s|%s\n", oid, tag, val); err != nil {
			return err
		}
	}
	return bw.Flush()
}

// isPlainText：可以原样写入 snmprec 的文本（可打印 ASCII，不含 | 和换行）。
func isPlainText(b []byte) bool {
	if !utf8.Valid(b) {
		return false
	}
	for _, c := range b {
		if c < 0x20 || c >= 0x7f || c == '|' {
			return false
		}
	}
	return true
}
