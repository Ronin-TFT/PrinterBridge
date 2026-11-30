// Package simulate 用 snmprec 录制数据模拟 SNMP 打印机（v1/v2c，只读），
// 不需要真机、也不需要安装 Python 的 snmpsim，就能在本机测试扫描、采集和网页界面。
//
// 和 snmpsim 一样，community 就是数据文件名（不含 .snmprec）；
// 只加载一个文件时，"public" 也指向它。
package simulate

import (
	"bufio"
	"context"
	"encoding/asn1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/gosnmp/gosnmp"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector/snmp"
)

// 单次 GetBulk 最多返回的行数、单个响应最多生成的变量数和响应包大小上限，避免构造超大 UDP 包。
const (
	maxRepetitions = 64
	maxBulkVars    = 512
	maxResponse    = 8 * 1024
)

// Device 是一台模拟打印机：按 OID 排好序的变量。
type Device struct {
	Name string
	oids []string
	vals map[string]gosnmp.SnmpPDU
}

// Len 返回变量个数。
func (d *Device) Len() int { return len(d.oids) }

// Load 读取一个 snmprec 文件。无法识别的类型跳过，格式错误的行报错。
func Load(path string) (*Device, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d, err := Read(f)
	if err != nil {
		return nil, fmt.Errorf("%s：%w", path, err)
	}
	d.Name = strings.TrimSuffix(filepath.Base(path), ".snmprec")
	return d, nil
}

// Read 解析 snmprec 数据，保留原始的 SNMP 类型。
func Read(r io.Reader) (*Device, error) {
	d := &Device{vals: map[string]gosnmp.SnmpPDU{}}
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
		if len(parts) != 3 || !validOID(strings.TrimPrefix(parts[0], ".")) {
			return nil, fmt.Errorf("第 %d 行格式错误", line)
		}
		oid := strings.TrimPrefix(parts[0], ".")
		pdu, ok, err := value(parts[1], parts[2])
		if err != nil {
			return nil, fmt.Errorf("第 %d 行：%w", line, err)
		}
		if !ok {
			continue
		}
		pdu.Name = "." + oid
		if _, dup := d.vals[oid]; !dup {
			d.oids = append(d.oids, oid)
		}
		d.vals[oid] = pdu
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	sort.Slice(d.oids, func(i, j int) bool { return snmp.CompareOID(d.oids[i], d.oids[j]) < 0 })
	return d, nil
}

func validOID(s string) bool {
	if s == "" {
		return false
	}
	for _, p := range strings.Split(s, ".") {
		if p == "" {
			return false
		}
		if _, err := strconv.ParseUint(p, 10, 32); err != nil {
			return false
		}
	}
	return true
}

// value 把 snmprec 的类型标记和值转成 SNMP 变量；ok 为 false 表示跳过（不支持的类型）。
func value(tag, val string) (gosnmp.SnmpPDU, bool, error) {
	hexVal := strings.HasSuffix(tag, "x")
	base := strings.TrimSuffix(tag, "x")
	raw := []byte(val)
	if hexVal {
		b, err := hex.DecodeString(val)
		if err != nil {
			return gosnmp.SnmpPDU{}, false, errors.New("十六进制值无效")
		}
		raw = b
	}
	num := func(bits int) (uint64, error) { return strconv.ParseUint(string(raw), 10, bits) }
	switch base {
	case "2":
		n, err := strconv.ParseInt(string(raw), 10, 32)
		if err != nil {
			return gosnmp.SnmpPDU{}, false, errors.New("整数无效")
		}
		return gosnmp.SnmpPDU{Type: gosnmp.Integer, Value: int(n)}, true, nil
	case "4":
		return gosnmp.SnmpPDU{Type: gosnmp.OctetString, Value: raw}, true, nil
	case "5":
		return gosnmp.SnmpPDU{Type: gosnmp.Null}, true, nil
	case "6":
		if !validOID(strings.TrimPrefix(string(raw), ".")) {
			return gosnmp.SnmpPDU{}, false, errors.New("OID 值无效")
		}
		return gosnmp.SnmpPDU{Type: gosnmp.ObjectIdentifier, Value: "." + strings.TrimPrefix(string(raw), ".")}, true, nil
	case "64":
		ip := net.ParseIP(string(raw)).To4()
		if hexVal && len(raw) == 4 {
			ip = net.IP(raw)
		}
		if ip == nil {
			return gosnmp.SnmpPDU{}, false, errors.New("IP 地址无效")
		}
		return gosnmp.SnmpPDU{Type: gosnmp.IPAddress, Value: ip.String()}, true, nil
	case "65", "66", "67":
		n, err := num(32)
		if err != nil {
			return gosnmp.SnmpPDU{}, false, errors.New("计数值无效")
		}
		t := map[string]gosnmp.Asn1BER{"65": gosnmp.Counter32, "66": gosnmp.Gauge32, "67": gosnmp.TimeTicks}[base]
		if t == gosnmp.TimeTicks {
			return gosnmp.SnmpPDU{Type: t, Value: uint32(n)}, true, nil
		}
		return gosnmp.SnmpPDU{Type: t, Value: uint(n)}, true, nil
	case "70":
		n, err := num(64)
		if err != nil {
			return gosnmp.SnmpPDU{}, false, errors.New("计数值无效")
		}
		return gosnmp.SnmpPDU{Type: gosnmp.Counter64, Value: n}, true, nil
	}
	return gosnmp.SnmpPDU{}, false, nil
}

// next 返回第一个大于 oid 的变量下标，没有时返回 -1。
func (d *Device) next(oid string) int {
	i := sort.Search(len(d.oids), func(i int) bool { return snmp.CompareOID(d.oids[i], oid) > 0 })
	if i >= len(d.oids) {
		return -1
	}
	return i
}

// Agent 是一个只读 SNMP 代理，按 community 区分模拟的打印机。
type Agent struct {
	devices map[string]*Device

	mu sync.Mutex
	pc net.PacketConn
}

// NewAgent 创建代理。devices 按 Name 作为 community；只有一台时 "public" 也指向它。
func NewAgent(devices []*Device) (*Agent, error) {
	a := &Agent{devices: map[string]*Device{}}
	for _, d := range devices {
		if _, dup := a.devices[d.Name]; dup {
			return nil, fmt.Errorf("重复的设备名：%s", d.Name)
		}
		a.devices[d.Name] = d
	}
	if len(devices) == 1 {
		if _, ok := a.devices["public"]; !ok {
			a.devices["public"] = devices[0]
		}
	}
	return a, nil
}

// Communities 返回所有可用的 community，按名称排序。
func (a *Agent) Communities() []string {
	out := make([]string, 0, len(a.devices))
	for c := range a.devices {
		out = append(out, c)
	}
	sort.Strings(out)
	return out
}

// Listen 绑定 UDP 地址，返回实际地址（端口为 0 时由系统分配）。
func (a *Agent) Listen(addr string) (net.Addr, error) {
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	a.pc = pc
	a.mu.Unlock()
	return pc.LocalAddr(), nil
}

// Serve 处理请求，直到 ctx 结束或连接关闭。
func (a *Agent) Serve(ctx context.Context) error {
	a.mu.Lock()
	pc := a.pc
	a.mu.Unlock()
	if pc == nil {
		return errors.New("尚未调用 Listen")
	}
	stop := context.AfterFunc(ctx, func() { pc.Close() })
	defer stop()
	buf := make([]byte, 65535)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		if out := a.Handle(buf[:n]); out != nil {
			_, _ = pc.WriteTo(out, addr)
		}
	}
}

// Close 关闭监听。
func (a *Agent) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pc == nil {
		return nil
	}
	return a.pc.Close()
}

var decoder = &gosnmp.GoSNMP{Version: gosnmp.Version2c, Logger: gosnmp.NewLogger(nil)}

// Handle 处理一个请求包，返回响应包；无需响应（无法解析、community 不对、非读请求）时返回 nil。
func (a *Agent) Handle(pkt []byte) (out []byte) {
	defer func() {
		if recover() != nil { // 畸形包不能让模拟器退出
			out = nil
		}
	}()
	req, err := decoder.SnmpDecodePacket(pkt)
	if err != nil || (req.Version != gosnmp.Version1 && req.Version != gosnmp.Version2c) {
		return nil
	}
	d := a.devices[req.Community]
	if d == nil {
		return nil // 和真机一样，community 错误时不回应
	}
	resp := &gosnmp.SnmpPacket{
		Version:   req.Version,
		Community: req.Community,
		PDUType:   gosnmp.GetResponse,
		RequestID: req.RequestID,
	}
	v1 := req.Version == gosnmp.Version1
	fail := func(code gosnmp.SNMPError, idx int) {
		resp.Error, resp.ErrorIndex = code, uint8(min(idx+1, 255))
		resp.Variables = req.Variables
	}
	// 每加入一个变量都先检查预算（个数和估算的字节数），超大的请求在编码前就停下，
	// 不会先构造出巨大的响应再截断
	var bud budget
	tooBig := false
	add := func(pdu gosnmp.SnmpPDU) bool {
		if !bud.take(pdu) {
			return false
		}
		resp.Variables = append(resp.Variables, pdu)
		return true
	}
	switch req.PDUType {
	case gosnmp.GetRequest:
		for i, vb := range req.Variables {
			oid := strings.TrimPrefix(vb.Name, ".")
			pdu, ok := d.vals[oid]
			if !ok && !v1 {
				pdu, ok = gosnmp.SnmpPDU{Name: vb.Name, Type: gosnmp.NoSuchObject}, true
			}
			if ok {
				if tooBig = !add(pdu); tooBig {
					break
				}
			} else {
				fail(gosnmp.NoSuchName, i)
				break
			}
		}
	case gosnmp.GetNextRequest:
		for i, vb := range req.Variables {
			j := d.next(strings.TrimPrefix(vb.Name, "."))
			if j < 0 && v1 {
				fail(gosnmp.NoSuchName, i)
				break
			}
			pdu := gosnmp.SnmpPDU{Name: vb.Name, Type: gosnmp.EndOfMibView}
			if j >= 0 {
				pdu = d.vals[d.oids[j]]
			}
			if tooBig = !add(pdu); tooBig {
				break
			}
		}
	case gosnmp.GetBulkRequest:
		if v1 {
			return nil
		}
		// gosnmp 把 non-repeaters 解码为 uint8（超过 255 会被截断），这里从原始报文重新读取
		nr, mr, ok := bulkFields(pkt)
		if !ok {
			return nil
		}
		nonRep := int(min(max(nr, 0), int64(len(req.Variables))))
		reps := int(min(max(mr, 0), maxRepetitions))
		// RFC 3416 §4.2.3：响应可以在任意位置截断，预算用完就停止
		full := false
		for _, vb := range req.Variables[:nonRep] {
			if full = !add(a.nextOrEnd(d, vb.Name)); full {
				break
			}
		}
		cur := make([]string, 0, len(req.Variables)-nonRep)
		for _, vb := range req.Variables[nonRep:] {
			cur = append(cur, vb.Name)
		}
	rows:
		for r := 0; r < reps && len(cur) > 0 && !full; r++ {
			allEnd := true
			for k, name := range cur {
				pdu := a.nextOrEnd(d, name)
				if !add(pdu) {
					break rows
				}
				if pdu.Type != gosnmp.EndOfMibView {
					allEnd = false
					cur[k] = pdu.Name
				}
			}
			if allEnd {
				break
			}
		}
	default:
		return nil // 只读：不响应 Set 等请求
	}
	if tooBig {
		// RFC 3416 §4.2.1/§4.2.2：放不下时返回 tooBig，error-index 为 0，不带变量
		resp.Error, resp.ErrorIndex, resp.Variables = gosnmp.TooBig, 0, nil
	}
	b, err := resp.MarshalMsg()
	for err == nil && len(b) > maxResponse {
		if req.PDUType == gosnmp.GetBulkRequest && len(resp.Variables) > 0 {
			// RFC 3416 §4.2.3：GetBulk 的响应可以在任意位置截断，直到放得下为止
			resp.Variables = resp.Variables[:len(resp.Variables)/2]
		} else {
			// RFC 3416 §4.2.1/§4.2.2：放不下时返回 tooBig，error-index 为 0，不带变量
			resp.Error, resp.ErrorIndex, resp.Variables = gosnmp.TooBig, 0, nil
		}
		b, err = resp.MarshalMsg()
		if resp.Error == gosnmp.TooBig {
			break
		}
	}
	if err != nil || len(b) > maxResponse {
		return nil
	}
	return b
}

// bulkFields 从原始的 v2c GetBulk 报文中读取 non-repeaters 和 max-repetitions（完整的整数范围）。
func bulkFields(pkt []byte) (nonRep, maxRep int64, ok bool) {
	var msg struct {
		Version   int
		Community []byte
		PDU       asn1.RawValue
	}
	if _, err := asn1.Unmarshal(pkt, &msg); err != nil {
		return 0, 0, false
	}
	if msg.PDU.Class != asn1.ClassContextSpecific || msg.PDU.Tag != int(gosnmp.GetBulkRequest&0x1f) {
		return 0, 0, false
	}
	rest := msg.PDU.Bytes
	var vals [3]int64 // request-id、non-repeaters、max-repetitions
	for i := range vals {
		var err error
		if rest, err = asn1.Unmarshal(rest, &vals[i]); err != nil {
			return 0, 0, false
		}
	}
	return vals[1], vals[2], true
}

func (a *Agent) nextOrEnd(d *Device, name string) gosnmp.SnmpPDU {
	if j := d.next(strings.TrimPrefix(name, ".")); j >= 0 {
		return d.vals[d.oids[j]]
	}
	return gosnmp.SnmpPDU{Name: name, Type: gosnmp.EndOfMibView}
}

// budget 限制单个响应的变量个数和估算字节数（OID 按点分文本长度估算，比 BER 编码更长，偏保守）。
type budget struct{ n, bytes int }

func (b *budget) take(p gosnmp.SnmpPDU) bool {
	size := len(p.Name) + 16
	switch v := p.Value.(type) {
	case []byte:
		size += len(v)
	case string:
		size += len(v)
	}
	if b.n >= maxBulkVars || b.bytes+size > maxResponse {
		return false
	}
	b.n++
	b.bytes += size
	return true
}
