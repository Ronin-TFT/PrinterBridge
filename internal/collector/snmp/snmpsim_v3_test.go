package snmp

import (
	"context"
	"encoding/asn1"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/gosnmp/gosnmp"
)

// 集成测试：仅在设置 PB_SNMPSIM_V3=1 时运行，需要本机 snmpsim 以如下参数监听 127.0.0.1:1162：
//
//	snmpsim-command-responder --v3-engine-id=auto --data-dir=testdata/snmprec \
//	  --v3-user=pbtest --v3-auth-key=pbtestauth123 --v3-auth-proto=SHA --agent-udpv4-endpoint=127.0.0.1:1162
//
// 验证：不带凭据发现引擎 ID；固定引擎 ID 后正常读取；密码错误识别为认证失败；引擎 ID 不符时不发送。
func TestV3AgainstSnmpsim(t *testing.T) {
	if os.Getenv("PB_SNMPSIM_V3") == "" {
		t.Skip("需要本机 snmpsim")
	}
	ctx := context.Background()
	eid, err := DiscoverEngineID(ctx, "127.0.0.1", 1162, 2*time.Second)
	t.Logf("engine=%s err=%v", eid, err)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Version: "3", Port: 1162, Timeout: 2 * time.Second, Retries: 1, User: "pbtest",
		AuthProtocol: "SHA", AuthPass: "pbtestauth123", ContextName: "hp-color-laser", EngineID: eid}
	v, err := GetScalars(ctx, "127.0.0.1", cfg, OIDSysDescr)
	t.Logf("pinned ok: %d vars %v", len(v), err)
	if err != nil {
		t.Fatal(err)
	}
	bad := cfg
	bad.AuthPass = "wrongpassword"
	_, err = GetScalars(ctx, "127.0.0.1", bad, OIDSysDescr)
	t.Logf("wrong pass: %v auth=%v", err, IsAuthFailure(err))
	if !IsAuthFailure(err) {
		t.Fatal("应识别为认证失败")
	}
	other := cfg
	other.EngineID = "8000000001020304"
	_, err = GetScalars(ctx, "127.0.0.1", other, OIDSysDescr)
	t.Logf("other pin: %v", err)
	if err == nil {
		t.Fatal("引擎 ID 不同应失败")
	}
}

// v3Packet 构造一个明文 scopedPDU 的 SNMPv3 报文，PDU 为 [tag] 且只有一个变量。
func v3Packet(t *testing.T, flags byte, pduTag int, oid asn1.ObjectIdentifier) []byte {
	t.Helper()
	type varBind struct {
		Name  asn1.ObjectIdentifier
		Value asn1.RawValue
	}
	type pdu struct {
		RequestID   int64
		ErrorStatus int
		ErrorIndex  int
		VarBinds    []varBind
	}
	counter := asn1.RawValue{Class: asn1.ClassApplication, Tag: 1, Bytes: []byte{3}}
	pb, err := asn1.MarshalWithParams(pdu{RequestID: 7, VarBinds: []varBind{{oid, counter}}}, "tag:"+strconv.Itoa(pduTag))
	if err != nil {
		t.Fatal(err)
	}
	scoped, err := asn1.Marshal(struct {
		EngineID []byte
		Context  []byte
		PDU      asn1.RawValue
	}{[]byte{0x80, 0, 0x1f, 0x88}, []byte{}, asn1.RawValue{FullBytes: pb}})
	if err != nil {
		t.Fatal(err)
	}
	type global struct {
		ID    int64
		Max   int64
		Flags []byte
		Model int
	}
	b, err := asn1.Marshal(struct {
		Version   int
		Global    global
		SecParams []byte
		Scoped    asn1.RawValue
	}{3, global{1, 65507, []byte{flags}, 3}, []byte{0x30, 0}, asn1.RawValue{FullBytes: scoped}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestAuthReport(t *testing.T) {
	wrong := asn1.ObjectIdentifier{1, 3, 6, 1, 6, 3, 15, 1, 1, 5, 0}
	decrypt := asn1.ObjectIdentifier{1, 3, 6, 1, 6, 3, 15, 1, 1, 6, 0}
	if r := authReport(v3Packet(t, 0x00, 8, wrong)); r != "usmStatsWrongDigests" {
		t.Fatalf("未认证的摘要错误报告应识别：%q", r)
	}
	if r := authReport(v3Packet(t, 0x01, 8, decrypt)); r != "usmStatsDecryptionErrors" {
		t.Fatalf("带认证的解密失败报告也应识别：%q", r)
	}
	if r := authReport(v3Packet(t, 0x00, 8, asn1.ObjectIdentifier{1, 3, 6, 1, 6, 3, 15, 1, 1, 2, 0})); r != "" {
		t.Fatal("时间窗口报告不是认证失败")
	}
	if r := authReport(v3Packet(t, 0x01, 2, wrong)); r != "" {
		t.Fatal("普通响应（读到 usmStats 计数器的值）不是报告")
	}
	if authReport([]byte{1, 2, 3}) != "" {
		t.Fatal("无效报文")
	}
}

func TestV3ConnStopsAfterAuthReport(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	c := &v3Conn{Conn: a, usm: &gosnmp.UsmSecurityParameters{}}
	go func() { buf := make([]byte, 8); _, _ = b.Read(buf) }()
	if _, err := c.Write([]byte("x")); err != nil {
		t.Fatalf("报告前应能发送: %v", err)
	}
	c.report = "usmStatsWrongDigests"
	if _, err := c.Write([]byte("x")); !errors.Is(err, errAuthStopped) {
		t.Fatalf("收到认证失败报告后不应再发送: %v", err)
	}
	cl := &Client{v3: c}
	if !IsAuthFailure(cl.classify(errAuthStopped)) {
		t.Fatal("应归类为认证失败")
	}
}

func TestAuthenticatedReportStopsConnection(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	c := &v3Conn{Conn: a, usm: &gosnmp.UsmSecurityParameters{}}
	cl := &Client{v3: c}
	// gosnmp 对带认证的 usmStatsDecryptionErrors 报告返回 ErrDecryption（不经过 authReport）
	err := cl.classify(fmt.Errorf("遍历失败：%w", gosnmp.ErrDecryption))
	if !IsAuthFailure(err) || !cl.authFailed() {
		t.Fatalf("带认证的失败报告也应记为认证失败: %v", err)
	}
	if _, err := c.Write([]byte("x")); !errors.Is(err, errAuthStopped) {
		t.Fatalf("之后不应再发送: %v", err)
	}
	// 超时等错误不算
	cl2 := &Client{v3: &v3Conn{Conn: a, usm: &gosnmp.UsmSecurityParameters{}}}
	if IsAuthFailure(cl2.classify(context.DeadlineExceeded)) || cl2.authFailed() {
		t.Fatal("超时不应记为认证失败")
	}
}
