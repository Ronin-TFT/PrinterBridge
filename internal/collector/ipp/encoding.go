// Package ipp 实现最小化的 IPP（RFC 8010/8011）客户端，只用于读取打印机属性。
package ipp

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// 分隔标记
const (
	TagOperation   byte = 0x01
	TagJob         byte = 0x02
	TagEnd         byte = 0x03
	TagPrinter     byte = 0x04
	TagUnsupported byte = 0x05
)

// 值标记
const (
	TagInteger     byte = 0x21
	TagBoolean     byte = 0x22
	TagEnum        byte = 0x23
	TagOctetString byte = 0x30
	TagDateTime    byte = 0x31
	TagResolution  byte = 0x32
	TagRange       byte = 0x33
	TagTextLang    byte = 0x35
	TagNameLang    byte = 0x36
	TagText        byte = 0x41
	TagName        byte = 0x42
	TagKeyword     byte = 0x44
	TagURI         byte = 0x45
	TagURIScheme   byte = 0x46
	TagCharset     byte = 0x47
	TagLanguage    byte = 0x48
	TagMimeType    byte = 0x49
	TagNoValue     byte = 0x13
	TagUnknown     byte = 0x12
)

// 操作码与状态码
const (
	OpGetPrinterAttributes uint16 = 0x000B
	OpCUPSGetPrinters      uint16 = 0x4002 // CUPS 扩展：列出本机全部队列
	StatusOK               uint16 = 0x0000
)

// Value 是一个属性值：整数类（integer/enum/boolean）放在 Int，其余放在 Str。
// Valid 表示值的标记和长度合法；unknown、no-value 等带外值以及长度不对的整数为 false。
type Value struct {
	Tag   byte
	Int   int
	Str   string
	Valid bool
}

// isIntTag 判断是否是整数类标记。
func isIntTag(t byte) bool { return t == TagInteger || t == TagEnum || t == TagBoolean }

// Attributes 是属性名到值列表的映射（多值属性如 marker-levels）。
type Attributes map[string][]Value

// Strings 返回某属性的全部字符串值。
func (a Attributes) Strings(name string) []string {
	var out []string
	for _, v := range a[name] {
		out = append(out, v.Str)
	}
	return out
}

// String 返回某属性的第一个字符串值。
func (a Attributes) String(name string) string {
	if v := a[name]; len(v) > 0 {
		return v[0].Str
	}
	return ""
}

// Ints 返回某属性的全部整数值；无效值（类型或长度不对、unknown 等）用 invalid 代替，
// 保持和其他多值属性（如 marker-names）一一对应。
func (a Attributes) Ints(name string, invalid int) []int {
	var out []int
	for _, v := range a[name] {
		if v.Valid && isIntTag(v.Tag) {
			out = append(out, v.Int)
		} else {
			out = append(out, invalid)
		}
	}
	return out
}

// Int 返回某属性的第一个整数值；值无效时 ok 为 false。
func (a Attributes) Int(name string) (int, bool) {
	if v := a[name]; len(v) > 0 && v[0].Valid && isIntTag(v[0].Tag) {
		return v[0].Int, true
	}
	return 0, false
}

// Encoder 用于构造 IPP 消息。
type Encoder struct{ buf bytes.Buffer }

// Header 写入版本 2.0、操作码（或状态码）和请求 ID。
func (e *Encoder) Header(opOrStatus uint16, reqID uint32) {
	e.buf.Write([]byte{2, 0})
	_ = binary.Write(&e.buf, binary.BigEndian, opOrStatus)
	_ = binary.Write(&e.buf, binary.BigEndian, reqID)
}

// Group 写入分隔标记。
func (e *Encoder) Group(tag byte) { e.buf.WriteByte(tag) }

// Str 写入字符串类属性；name 为空表示上一个属性的附加值。
func (e *Encoder) Str(tag byte, name, value string) {
	e.buf.WriteByte(tag)
	e.writeLV([]byte(name))
	e.writeLV([]byte(value))
}

// Int 写入整数类属性（integer / enum）。
func (e *Encoder) Int(tag byte, name string, value int) {
	e.buf.WriteByte(tag)
	e.writeLV([]byte(name))
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(int32(value)))
	e.writeLV(b[:])
}

// Buf 写入任意标记和原始值（测试畸形或带外值时使用）。
func (e *Encoder) Buf(tag byte, name string, value []byte) {
	e.buf.WriteByte(tag)
	e.writeLV([]byte(name))
	e.writeLV(value)
}

// Bytes 结束消息并返回内容。
func (e *Encoder) Bytes() []byte {
	e.buf.WriteByte(TagEnd)
	return e.buf.Bytes()
}

func (e *Encoder) writeLV(b []byte) {
	_ = binary.Write(&e.buf, binary.BigEndian, uint16(len(b)))
	e.buf.Write(b)
}

// Response 是解析后的 IPP 响应。
type Response struct {
	Status    uint16
	RequestID uint32
	Printer   Attributes
	Operation Attributes
	// Printers 是每个打印机属性组各自的属性（CUPS-Get-Printers 会返回多组）；Printer 是全部组合并后的结果
	Printers []Attributes
}

// ErrShort 表示消息被截断。
var ErrShort = errors.New("IPP 响应不完整")

// ErrLimit 表示响应中的属性组或值超过上限（异常或恶意的响应）。
var ErrLimit = errors.New("IPP 响应过大")

// 解析上限：防止很小的响应（每个分隔标记 1 字节、每个空名称值 5 字节）放大成大量内存分配。
const (
	maxPrinterGroups = 1024  // CUPS-Get-Printers 最多返回的打印机组
	maxValues        = 65536 // 全部属性值总数
	maxValuesPerAttr = 1024  // 单个属性的值数
)

// Decode 解析 IPP 响应（只关心操作和打印机属性组）。
func Decode(r io.Reader) (*Response, error) {
	data, err := io.ReadAll(io.LimitReader(r, 4<<20))
	if err != nil {
		return nil, err
	}
	if len(data) < 9 {
		return nil, ErrShort
	}
	resp := &Response{
		Status:    binary.BigEndian.Uint16(data[2:4]),
		RequestID: binary.BigEndian.Uint32(data[4:8]),
		Printer:   Attributes{},
		Operation: Attributes{},
	}
	var group, cur Attributes
	lastName := ""
	values := 0
	i := 8
	for i < len(data) {
		tag := data[i]
		i++
		if tag <= 0x0F { // 分隔标记
			if tag == TagEnd {
				return resp, nil
			}
			cur = nil
			switch tag {
			case TagOperation:
				group = resp.Operation
			case TagPrinter:
				group = resp.Printer
				// 空的组不保留（上一个组没有属性时复用它），避免连续的分隔标记各分配一个组
				if n := len(resp.Printers); n > 0 && len(resp.Printers[n-1]) == 0 {
					cur = resp.Printers[n-1]
					break
				}
				if len(resp.Printers) >= maxPrinterGroups {
					return nil, ErrLimit
				}
				cur = Attributes{}
				resp.Printers = append(resp.Printers, cur)
			default:
				group = nil // 其他组忽略
			}
			continue
		}
		if i+2 > len(data) {
			return nil, ErrShort
		}
		nl := int(binary.BigEndian.Uint16(data[i:]))
		i += 2
		if i+nl+2 > len(data) {
			return nil, ErrShort
		}
		name := string(data[i : i+nl])
		i += nl
		vl := int(binary.BigEndian.Uint16(data[i:]))
		i += 2
		if i+vl > len(data) {
			return nil, ErrShort
		}
		raw := data[i : i+vl]
		i += vl
		if tag == 0x7F { // 扩展标记，不支持，跳过
			continue
		}
		if name == "" {
			name = lastName
		} else {
			lastName = name
		}
		if group == nil {
			continue
		}
		values++
		// 单个属性的值数按当前打印机组计算（合并后的 Printer 汇总了 CUPS 的全部队列）
		per := group[name]
		if cur != nil {
			per = cur[name]
		}
		if values > maxValues || len(per) >= maxValuesPerAttr {
			return nil, ErrLimit
		}
		v := decodeValue(tag, raw)
		group[name] = append(group[name], v)
		if cur != nil {
			cur[name] = append(cur[name], v)
		}
	}
	return nil, fmt.Errorf("%w：缺少结束标记", ErrShort)
}

func decodeValue(tag byte, raw []byte) Value {
	v := Value{Tag: tag}
	switch tag {
	case TagInteger, TagEnum:
		if len(raw) == 4 {
			v.Int = int(int32(binary.BigEndian.Uint32(raw)))
			v.Valid = true
		}
	case TagBoolean:
		if len(raw) == 1 {
			v.Valid = true
			if raw[0] != 0 {
				v.Int = 1
			}
		}
	case TagUnknown, TagNoValue, 0x10, 0x11, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1A, 0x1B, 0x1C, 0x1D, 0x1E, 0x1F:
		// 带外值（0x10-0x1F：unsupported、unknown、no-value、not-settable 等），Valid 保持 false
	case TagTextLang, TagNameLang:
		// 结构：语言长度(2) 语言 文本长度(2) 文本
		if len(raw) >= 2 {
			ll := int(binary.BigEndian.Uint16(raw))
			if 2+ll+2 <= len(raw) {
				tl := int(binary.BigEndian.Uint16(raw[2+ll:]))
				if 4+ll+tl <= len(raw) {
					v.Str = string(raw[4+ll : 4+ll+tl])
					v.Valid = true
				}
			}
		}
	case TagDateTime, TagResolution, TagRange:
		// 暂不需要
	default:
		v.Str = string(raw)
		v.Valid = true
	}
	return v
}
