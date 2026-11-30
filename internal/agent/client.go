package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
	"github.com/Ronin-TFT/PrinterBridge/internal/netpolicy"
)

// ParseServer 校验服务器地址：必须是 https://主机[:端口]，不能带账号、路径、查询参数或片段。
func ParseServer(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Opaque != "" {
		return "", errors.New("服务器地址应形如 https://主机:8787（客户端只通过 HTTPS 上报）")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("服务器地址只能包含 https://主机:端口")
	}
	return "https://" + u.Host, nil
}

// ParseFingerprint 校验并规范化证书指纹（sha256:64 位十六进制，允许冒号分隔）。
func ParseFingerprint(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return "", nil
	}
	h := strings.ReplaceAll(strings.TrimPrefix(s, "sha256:"), ":", "")
	if b, err := hex.DecodeString(h); err != nil || len(b) != sha256.Size {
		return "", errors.New("证书指纹应形如 sha256:<64 位十六进制>（服务器启动日志和网页“客户端”页中显示）")
	}
	return "sha256:" + h, nil
}

// Client 是访问服务器客户端接口的 HTTP 客户端。
type Client struct {
	Server  string // https://主机:端口
	AgentID string
	Key     string
	HTTP    *http.Client
}

// NewHTTPClient 返回连接服务器用的 HTTP 客户端：只用 TLS 1.2 以上；给出指纹时按服务器证书公钥固定
// （不看证书链，适合自签名证书），否则按系统根证书和主机名校验。不使用代理，不跟随跳转。
func NewHTTPClient(fingerprint string, timeout time.Duration) (*http.Client, error) {
	fp, err := ParseFingerprint(fingerprint)
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if fp != "" {
		want, _ := hex.DecodeString(strings.TrimPrefix(fp, "sha256:"))
		cfg.InsecureSkipVerify = true //nolint:gosec // 由 VerifyConnection 按公钥指纹校验
		cfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("服务器没有提供证书")
			}
			got := sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)
			if subtle.ConstantTimeCompare(got[:], want) != 1 {
				return fmt.Errorf("服务器证书指纹不一致（收到 sha256:%s）。证书更换后需要用新指纹重新注册", hex.EncodeToString(got[:]))
			}
			return nil
		}
	}
	tr := &http.Transport{
		Proxy: nil, TLSClientConfig: cfg, ForceAttemptHTTP2: false,
		MaxIdleConns: 2, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 10 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	return &http.Client{
		Transport: tr, Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

// APIError 是服务器返回的错误。
type APIError struct {
	Status   int
	Code     string
	Message  string
	Expected uint64
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("服务器返回 %d：%s", e.Status, e.Message)
	}
	return fmt.Sprintf("服务器返回 HTTP %d", e.Status)
}

// IsAuth 判断是否为密钥无效（需要重新注册）。
func IsAuth(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusUnauthorized
}

func (c *Client) do(ctx context.Context, method, path string, in, out any, auth bool) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		if len(b) > agentproto.MaxReportBytes {
			return &APIError{Status: 413, Code: agentproto.CodeInvalid, Message: "上报内容超过 256 KB"}
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Server+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set(agentproto.HeaderProtocol, agentproto.ProtocolVersion)
	if auth {
		req.Header.Set("Authorization", agentproto.AuthScheme+" "+c.AgentID+":"+c.Key)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := netpolicy.ReadLimited(resp.Body, 64<<10)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		ae := &APIError{Status: resp.StatusCode}
		var er agentproto.ErrorResponse
		if json.Unmarshal(raw, &er) == nil {
			ae.Code, ae.Message, ae.Expected = er.Error.Code, er.Error.Message, er.Expected
		}
		return ae
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("无法解析服务器响应：%w", err)
		}
	}
	return nil
}

// Enroll 用注册码注册，返回客户端 ID 和密钥。
func (c *Client) Enroll(ctx context.Context, req agentproto.EnrollRequest) (agentproto.EnrollResponse, error) {
	var out agentproto.EnrollResponse
	err := c.do(ctx, http.MethodPost, "/agent/v1/enroll", req, &out, false)
	if err == nil && (out.AgentID == "" || out.AgentKey == "") {
		err = errors.New("服务器没有返回客户端 ID 或密钥")
	}
	return out, err
}

// State 读取服务器记录的最后一个序号。
func (c *Client) State(ctx context.Context) (agentproto.StateResponse, error) {
	var out agentproto.StateResponse
	err := c.do(ctx, http.MethodGet, "/agent/v1/state", nil, &out, true)
	return out, err
}

// Nonce 取得一次性 nonce。
func (c *Client) Nonce(ctx context.Context) (string, error) {
	var out agentproto.NonceResponse
	err := c.do(ctx, http.MethodPost, "/agent/v1/nonce", struct{}{}, &out, true)
	return out.Nonce, err
}

// Report 发送一次上报。
func (c *Client) Report(ctx context.Context, r *agentproto.Report) (agentproto.AckResponse, error) {
	var out agentproto.AckResponse
	err := c.do(ctx, http.MethodPost, "/agent/v1/report", r, &out, true)
	return out, err
}

// Gap 发送一段空缺。
func (c *Client) Gap(ctx context.Context, g agentproto.Gap) (agentproto.AckResponse, error) {
	var out agentproto.AckResponse
	err := c.do(ctx, http.MethodPost, "/agent/v1/gap", g, &out, true)
	return out, err
}

// History 补传一次历史数据。
func (c *Client) History(ctx context.Context, h *agentproto.History) (agentproto.AckResponse, error) {
	var out agentproto.AckResponse
	err := c.do(ctx, http.MethodPost, "/agent/v1/history", h, &out, true)
	return out, err
}
