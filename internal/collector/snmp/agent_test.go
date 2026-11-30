package snmp

import (
	"context"
	"net"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"
)

// fakeAgent 是一个最小的 UDP SNMP 代理：values 中的 OID 正常返回；
// genErr 中的 OID 返回 genErr；其他 OID 在 v1 下返回 noSuchName，在 v2c 下返回 noSuchObject。
func fakeAgent(t *testing.T, version gosnmp.SnmpVersion, values map[string]string, genErr map[string]bool) int {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { pc.Close() })
	dec := &gosnmp.GoSNMP{Version: version, Community: "public", Logger: gosnmp.NewLogger(nil)}
	go func() {
		buf := make([]byte, 65535)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			req, err := dec.SnmpDecodePacket(buf[:n])
			if err != nil {
				continue
			}
			resp := *req
			resp.PDUType = gosnmp.GetResponse
			resp.Variables = nil
			if req.PDUType == gosnmp.GetNextRequest || req.PDUType == gosnmp.GetBulkRequest {
				walkReply(&resp, req, version, values, genErr)
				if out, err := resp.MarshalMsg(); err == nil {
					_, _ = pc.WriteTo(out, addr)
				}
				continue
			}
			for i, vb := range req.Variables {
				oid := strings.TrimPrefix(vb.Name, ".")
				switch {
				case genErr[oid]:
					resp.Error, resp.ErrorIndex = gosnmp.GenErr, uint8(i+1)
				case values[oid] != "":
					resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{Name: vb.Name, Type: gosnmp.OctetString, Value: []byte(values[oid])})
					continue
				case version == gosnmp.Version1:
					resp.Error, resp.ErrorIndex = gosnmp.NoSuchName, uint8(i+1)
				default:
					resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{Name: vb.Name, Type: gosnmp.NoSuchObject})
					continue
				}
				break
			}
			if resp.Error != gosnmp.NoError {
				resp.Variables = req.Variables // 出错时按协议原样带回请求的绑定
			}
			out, err := resp.MarshalMsg()
			if err != nil {
				continue
			}
			_, _ = pc.WriteTo(out, addr)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr).Port
}

func agentCfg(port int, version string) Config {
	c := DefaultConfig()
	c.Port, c.Version, c.Timeout, c.Retries = uint16(port), version, 500*time.Millisecond, 0
	return c
}

// 代理返回 genErr 时必须报错，且不使用该响应中的值。
func TestGetAgentError(t *testing.T) {
	port := fakeAgent(t, gosnmp.Version2c, map[string]string{"1.3.6.1.4.1.9.1": "ok"}, map[string]bool{"1.3.6.1.4.1.9.2": true})
	v, err := GetScalars(context.Background(), "127.0.0.1", agentCfg(port, "2c"), "1.3.6.1.4.1.9.1", "1.3.6.1.4.1.9.2")
	if err == nil || !strings.Contains(err.Error(), "genErr") && !strings.Contains(err.Error(), "GenErr") {
		t.Fatalf("应返回代理错误，err = %v", err)
	}
	if len(v) != 0 {
		t.Errorf("出错的响应中的值不应使用：%v", v)
	}
}

// SNMPv1 下一个 OID 不存在不能让同批其他 OID 一起丢失。
func TestGetV1NoSuchName(t *testing.T) {
	port := fakeAgent(t, gosnmp.Version1, map[string]string{"1.3.6.1.4.1.9.1": "A", "1.3.6.1.4.1.9.3": "C"}, nil)
	v, err := GetScalars(context.Background(), "127.0.0.1", agentCfg(port, "1"),
		"1.3.6.1.4.1.9.1", "1.3.6.1.4.1.9.2", "1.3.6.1.4.1.9.3")
	if err != nil {
		t.Fatalf("不存在的 OID 应跳过，err = %v", err)
	}
	if v.Str("1.3.6.1.4.1.9.1") != "A" || v.Str("1.3.6.1.4.1.9.3") != "C" {
		t.Errorf("v = %v", v)
	}
}

// walkReply 按 OID 顺序返回 values 中位于请求 OID 之后的条目；下一条在 genErr 中时返回 genErr。
func walkReply(resp, req *gosnmp.SnmpPacket, version gosnmp.SnmpVersion, values map[string]string, genErr map[string]bool) {
	var all []string
	for k := range values {
		all = append(all, k)
	}
	for k := range genErr {
		all = append(all, k)
	}
	sort.Slice(all, func(i, j int) bool { return CompareOID(all[i], all[j]) < 0 })
	cur := strings.TrimPrefix(req.Variables[0].Name, ".")
	n := 1
	if req.PDUType == gosnmp.GetBulkRequest {
		n = int(req.MaxRepetitions)
	}
	resp.NonRepeaters, resp.MaxRepetitions = 0, 0
	for _, k := range all {
		if len(resp.Variables) >= n {
			break
		}
		if CompareOID(k, cur) <= 0 {
			continue
		}
		if genErr[k] {
			resp.Error, resp.ErrorIndex = gosnmp.GenErr, 1
			resp.Variables = req.Variables
			return
		}
		resp.Variables = append(resp.Variables, gosnmp.SnmpPDU{Name: "." + k, Type: gosnmp.OctetString, Value: []byte(values[k])})
	}
	if len(resp.Variables) == 0 {
		if version == gosnmp.Version1 {
			resp.Error, resp.ErrorIndex = gosnmp.NoSuchName, 1
			resp.Variables = req.Variables
			return
		}
		resp.Variables = []gosnmp.SnmpPDU{{Name: req.Variables[0].Name, Type: gosnmp.EndOfMibView}}
	}
}

func walkFixture() map[string]string {
	return map[string]string{
		"1.3.6.1.4.1.9.1.1": "a", "1.3.6.1.4.1.9.1.2": "b", "1.3.6.1.4.1.9.1.3": "c",
		"1.3.6.1.4.1.9.2.1": "other subtree",
	}
}

// 正常遍历：v1（GETNEXT）和 v2c（GETBULK）都只取子树内的行，并正常结束。
func TestWalkNormal(t *testing.T) {
	for _, ver := range []struct {
		g gosnmp.SnmpVersion
		s string
	}{{gosnmp.Version1, "1"}, {gosnmp.Version2c, "2c"}} {
		port := fakeAgent(t, ver.g, walkFixture(), nil)
		cl, err := Dial(context.Background(), "127.0.0.1", agentCfg(port, ver.s))
		if err != nil {
			t.Fatal(err)
		}
		v := Vars{}
		err = cl.Walk("1.3.6.1.4.1.9.1", v)
		cl.Close()
		if err != nil || len(v) != 3 || v.Str("1.3.6.1.4.1.9.1.3") != "c" {
			t.Errorf("v%s：err=%v v=%v", ver.s, err, v)
		}
		// 遍历到 MIB 末尾
		v = Vars{}
		cl, _ = Dial(context.Background(), "127.0.0.1", agentCfg(port, ver.s))
		err = cl.Walk("1.3.6.1.4.1.9.2", v)
		cl.Close()
		if err != nil || len(v) != 1 {
			t.Errorf("v%s 末尾：err=%v v=%v", ver.s, err, v)
		}
	}
}

// 遍历中途代理返回 genErr：返回错误，之前读到的行保留。
func TestWalkAgentErrorMidway(t *testing.T) {
	for _, ver := range []struct {
		g gosnmp.SnmpVersion
		s string
	}{{gosnmp.Version1, "1"}, {gosnmp.Version2c, "2c"}} {
		vals := walkFixture()
		delete(vals, "1.3.6.1.4.1.9.1.3")
		port := fakeAgent(t, ver.g, vals, map[string]bool{"1.3.6.1.4.1.9.1.3": true})
		cfg := agentCfg(port, ver.s)
		cl, err := Dial(context.Background(), "127.0.0.1", cfg)
		if err != nil {
			t.Fatal(err)
		}
		cl.g.MaxRepetitions = 1 // 让错误出现在已有数据之后
		v := Vars{}
		err = cl.Walk("1.3.6.1.4.1.9.1", v)
		cl.Close()
		if err == nil {
			t.Errorf("v%s：应返回代理错误", ver.s)
		}
		if len(v) != 2 {
			t.Errorf("v%s：已读到的行应保留，v=%v", ver.s, v)
		}
	}
}

// 第一个请求就出错：返回错误，没有数据。
func TestWalkAgentErrorFirst(t *testing.T) {
	port := fakeAgent(t, gosnmp.Version2c, nil, map[string]bool{"1.3.6.1.4.1.9.1.1": true})
	cl, err := Dial(context.Background(), "127.0.0.1", agentCfg(port, "2c"))
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()
	v := Vars{}
	if err := cl.Walk("1.3.6.1.4.1.9.1", v); err == nil || len(v) != 0 {
		t.Errorf("err=%v v=%v", err, v)
	}
}
