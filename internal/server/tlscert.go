package server

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// 自签名 HTTPS 证书：局域网里没有正式证书时使用。
//
// 主机客户端固定的是证书的公钥（SPKI），不是证书本身：
// 续期（同一个私钥签发新证书）不影响已注册的客户端；更换私钥则所有客户端都要重新注册。

// CertValidity 是自签名证书的有效期（部分浏览器拒绝有效期超过 825 天的证书）。
const CertValidity = 800 * 24 * time.Hour

// CertInfo 描述一张证书。
type CertInfo struct {
	Hosts       []string  // 证书适用的主机名和 IP
	NotAfter    time.Time // 到期时间
	Fingerprint string    // 公钥指纹 sha256:…（客户端注册时使用；续期后不变）
	CertSHA256  string    // 整张证书的 SHA-256 指纹，格式同浏览器证书详情（AB:CD:…；续期后会变）
}

// SPKIFingerprint 返回证书公钥的指纹，格式与客户端 -server-fingerprint 相同。
func SPKIFingerprint(c *x509.Certificate) string {
	h := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return "sha256:" + hex.EncodeToString(h[:])
}

// ReadCertInfo 读取证书文件的信息。
func ReadCertInfo(certFile string) (CertInfo, error) {
	c, err := readCert(certFile)
	if err != nil {
		return CertInfo{}, err
	}
	return infoOf(c), nil
}

func infoOf(c *x509.Certificate) CertInfo {
	hosts := slices.Clone(c.DNSNames)
	for _, ip := range c.IPAddresses {
		hosts = append(hosts, ip.String())
	}
	sum := sha256.Sum256(c.Raw)
	pairs := make([]string, len(sum))
	for i, b := range sum {
		pairs[i] = fmt.Sprintf("%02X", b)
	}
	return CertInfo{Hosts: hosts, NotAfter: c.NotAfter, Fingerprint: SPKIFingerprint(c), CertSHA256: strings.Join(pairs, ":")}
}

func readCert(certFile string) (*x509.Certificate, error) {
	b, err := os.ReadFile(certFile)
	if err != nil {
		return nil, err
	}
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("%s 不是 PEM 格式的证书", certFile)
	}
	return x509.ParseCertificate(blk.Bytes)
}

// ValidateHosts 检查证书主机列表（IP 或主机名），去掉重复。
func ValidateHosts(hosts []string) ([]string, error) {
	var out []string
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if net.ParseIP(h) == nil {
			if len(h) > 253 || strings.ContainsAny(h, " /:*@") {
				return nil, fmt.Errorf("无效的主机名：%q", h)
			}
			h = strings.ToLower(strings.TrimSuffix(h, "."))
		}
		if !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("至少需要一个主机名或 IP 地址")
	}
	return out, nil
}

// GenerateSelfSigned 生成新的私钥和自签名证书。两个文件都不能已经存在（不会覆盖）。
func GenerateSelfSigned(certFile, keyFile string, hosts []string, now time.Time) (CertInfo, error) {
	hosts, err := ValidateHosts(hosts)
	if err != nil {
		return CertInfo{}, err
	}
	for _, f := range []string{certFile, keyFile} {
		if _, err := os.Lstat(f); err == nil {
			return CertInfo{}, fmt.Errorf("%s 已存在，不会覆盖", f)
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return CertInfo{}, err
	}
	der, err := signCert(key, hosts, now)
	if err != nil {
		return CertInfo{}, err
	}
	kb, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return CertInfo{}, err
	}
	if err := writeExclusive(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return CertInfo{}, err
	}
	if err := writeExclusive(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		_ = os.Remove(keyFile)
		return CertInfo{}, err
	}
	c, _ := x509.ParseCertificate(der)
	return infoOf(c), nil
}

// RenewCert 用原来的私钥重新签发证书（公钥指纹不变，已注册的客户端不受影响）。
// hosts 为空时沿用原证书的主机列表。原证书改名为 <证书>.<日期>.bak 保留。
func RenewCert(certFile, keyFile string, hosts []string, now time.Time) (CertInfo, string, error) {
	old, err := readCert(certFile)
	if err != nil {
		return CertInfo{}, "", err
	}
	if len(hosts) == 0 {
		hosts = infoOf(old).Hosts
	}
	hosts, err = ValidateHosts(hosts)
	if err != nil {
		return CertInfo{}, "", err
	}
	kb, err := os.ReadFile(keyFile)
	if err != nil {
		return CertInfo{}, "", err
	}
	blk, _ := pem.Decode(kb)
	if blk == nil {
		return CertInfo{}, "", fmt.Errorf("%s 不是 PEM 格式的私钥", keyFile)
	}
	var signer crypto.Signer
	if k, err := x509.ParsePKCS8PrivateKey(blk.Bytes); err == nil {
		s, ok := k.(crypto.Signer)
		if !ok {
			return CertInfo{}, "", errors.New("不支持的私钥类型")
		}
		signer = s
	} else if k, err := x509.ParseECPrivateKey(blk.Bytes); err == nil {
		signer = k
	} else if k, err := x509.ParsePKCS1PrivateKey(blk.Bytes); err == nil {
		signer = k
	} else {
		return CertInfo{}, "", fmt.Errorf("无法读取私钥 %s", keyFile)
	}
	pub, err := x509.MarshalPKIXPublicKey(signer.Public())
	if err != nil {
		return CertInfo{}, "", err
	}
	if string(pub) != string(old.RawSubjectPublicKeyInfo) {
		return CertInfo{}, "", errors.New("私钥和现有证书不匹配，请检查 tls_cert 和 tls_key 配置")
	}
	der, err := signCert(signer, hosts, now)
	if err != nil {
		return CertInfo{}, "", err
	}
	backup := fmt.Sprintf("%s.%s.bak", certFile, now.Format("20060102-150405"))
	if err := copyFile(certFile, backup); err != nil {
		return CertInfo{}, "", err
	}
	tmp := certFile + ".tmp"
	_ = os.Remove(tmp)
	if err := writeExclusive(tmp, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return CertInfo{}, "", err
	}
	if err := os.Rename(tmp, certFile); err != nil {
		_ = os.Remove(tmp)
		return CertInfo{}, "", err
	}
	c, _ := x509.ParseCertificate(der)
	return infoOf(c), backup, nil
}

func signCert(key crypto.Signer, hosts []string, now time.Time) ([]byte, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	tpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "PrinterBridge " + hosts[0], Organization: []string{"PrinterBridge (self-signed)"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(CertValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	for _, h := range hosts {
		if ip := net.ParseIP(h); ip != nil {
			tpl.IPAddresses = append(tpl.IPAddresses, ip)
		} else {
			tpl.DNSNames = append(tpl.DNSNames, h)
		}
	}
	return x509.CreateCertificate(rand.Reader, tpl, tpl, key.Public(), key)
}

// writeExclusive 创建新文件并写入（文件已存在时失败），写入失败时删除。
func writeExclusive(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

func copyFile(src, dst string) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return writeExclusive(dst, b, 0o644)
}

// DetectHosts 找出本机适合写进证书的地址：主机名、localhost，以及物理网卡的 IPv4 地址
// （跳过 Docker、虚拟机、VPN 等虚拟网卡）。结果只是建议，安装时应核对。
func DetectHosts() []string {
	hosts := []string{}
	if hn, err := os.Hostname(); err == nil && hn != "" && !strings.ContainsAny(hn, " /:") {
		hosts = append(hosts, strings.ToLower(hn))
	}
	hosts = append(hosts, "localhost", "127.0.0.1")
	ifs, err := net.Interfaces()
	if err != nil {
		return hosts
	}
	skip := []string{"docker", "br-", "veth", "virbr", "vmnet", "vboxnet", "utun", "tun", "tap", "zt", "tailscale", "wg", "lo", "awdl", "llw", "bridge", "vethernet", "hyper-v", "virtualbox", "vmware"}
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		name := strings.ToLower(ifc.Name)
		if slices.ContainsFunc(skip, func(p string) bool { return strings.HasPrefix(name, p) }) {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil || ipn.IP.IsLinkLocalUnicast() {
				continue
			}
			if s := ipn.IP.String(); !slices.Contains(hosts, s) {
				hosts = append(hosts, s)
			}
		}
	}
	return hosts
}
