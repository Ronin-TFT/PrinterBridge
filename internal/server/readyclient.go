package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// WaitReady 在本机反复请求 /readyz，直到服务就绪（返回服务报告的版本）或超时。
// HTTPS 时只接受配置中的证书（逐字节比对），不依赖证书里的地址，也不信任其他证书。
func WaitReady(ctx context.Context, cfg Config, timeout time.Duration) (string, error) {
	client := &http.Client{Timeout: 5 * time.Second}
	if cfg.TLS() {
		want, err := certDER(cfg.Server.TLSCert)
		if err != nil {
			return "", fmt.Errorf("读取证书 %s 失败：%w", cfg.Server.TLSCert, err)
		}
		client.Transport = &http.Transport{TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: true, // 由下面的逐字节比对代替
			VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
				if len(raw) == 0 || !bytes.Equal(raw[0], want) {
					return errors.New("服务器证书与配置中的证书不一致")
				}
				return nil
			},
		}}
	}
	url := localURL(cfg) + "/readyz"
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	last := errors.New("没有响应")
	for {
		req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
		resp, err := client.Do(req)
		if err == nil {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			resp.Body.Close()
			line := strings.TrimSpace(string(b))
			if resp.StatusCode == http.StatusOK {
				if v, ok := strings.CutPrefix(line, "ready "); ok {
					return v, nil
				}
				return "", fmt.Errorf("%s 的响应不是 PrinterBridge 就绪检查：%q", url, line)
			}
			last = fmt.Errorf("%s：%s", resp.Status, line)
		} else {
			last = err
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("%s 在 %s 内没有就绪：%w", url, timeout, last)
		case <-time.After(time.Second):
		}
	}
}

func certDER(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	blk, _ := pem.Decode(b)
	if blk == nil || blk.Type != "CERTIFICATE" {
		return nil, errors.New("不是 PEM 证书")
	}
	return blk.Bytes, nil
}
