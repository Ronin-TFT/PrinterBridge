package server

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"sync"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/netpolicy"
)

// queueOrigin 返回共享队列的 origin（scheme://主机:端口），与证书信任记录的键一致。
func queueOrigin(ep Endpoint) netpolicy.Origin {
	return netpolicy.Origin{Scheme: ep.Scheme, Host: ep.Host, Port: ep.Port}
}

// ippUseOutcome 把带账号的 IPP 请求结果分类为凭据使用结果：
// HTTP 401/403 或 IPP forbidden / not-authenticated / not-authorized 是明确的认证失败（计入锁定），
// 超时、连接失败等不计入。
func ippUseOutcome(err error) string {
	switch {
	case err == nil:
		return UseOK
	case ipp.IsAuthError(err):
		return UseAuthFailed
	}
	return UseError
}

// ippHook 返回共享队列的账号钩子：匿名读取被要求登录时调用。credID 不为空时直接使用该凭据（测试按钮）。
// 账号只经过已校验的 TLS 连接（或管理员允许的明文 HTTP）发送，并经过认证闸门（身份确认、失败锁定、
// 策略变化时取消）。
//
// ip 是本次采集已解析并通过策略检查的队列地址：网段绑定按它匹配，账号也只发往它（不重新解析主机名）。
func (a *App) ippHook(printerID, credID string, base collector.Options, rec *fpRecorder) func(context.Context, netip.Addr) (collector.IPPGrant, error) {
	return func(ctx context.Context, ip netip.Addr) (collector.IPPGrant, error) {
		if !ip.IsValid() {
			return collector.IPPGrant{}, errors.New("没有已解析的队列地址")
		}
		req := subReq{Proto: ProtoIPP, PrinterID: printerID, CredID: credID, IP: ip}
		gr, err := a.beginSubmission(ctx, req)
		if err != nil {
			a.applyBlock(req, err)
			return collector.IPPGrant{}, skipOf(err)
		}
		client, release, err := a.ippAuthClient(gr, base, ip)
		if err != nil {
			a.finishSubmission(gr, UseError)
			return collector.IPPGrant{}, err
		}
		pass, err := a.openSecret(gr.Cred, "password")
		if err != nil {
			release()
			a.finishSubmission(gr, UseError)
			return collector.IPPGrant{}, err
		}
		if rec != nil {
			rec.add("", gr.FP)
		}
		var once sync.Once
		return collector.IPPGrant{
			Ctx:    gr.Ctx,
			Client: client,
			Auth:   ipp.BasicAuth{User: gr.Cred.Username, Pass: pass},
			Done: func(err error) {
				once.Do(func() {
					release()
					a.finishSubmission(gr, ippUseOutcome(err))
				})
			},
		}, nil
	}
}

// ippAuthClient 按登记时核对过的策略版本创建发送账号用的 HTTP 客户端：
// HTTPS 用信任设置校验证书（可被停用的传输层），明文 HTTP 只在管理员允许时使用。两者都经过目标地址策略。
func (a *App) ippAuthClient(gr *grant, base collector.Options, ip netip.Addr) (*http.Client, func(), error) {
	var (
		rec PrinterRecord
		tr  TrustRecord
	)
	err := a.st.View(func(tx *bolt.Tx) error {
		if err := getJSON(tx, bPrinters, gr.FP.PrinterID, &rec); err != nil {
			return err
		}
		if gr.FP.TrustOrigin != "" {
			return getJSON(tx, bTrust, trustKey(rec.ID, gr.FP.TrustOrigin), &tr)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	pol := base.Policy
	if pol == nil {
		pol = &netpolicy.Policy{}
	}
	ep := endpointOf(&rec)
	switch {
	case gr.FP.TrustOrigin != "":
		// 登记之后信任设置又变化了：这次不发送（变化时登记的请求也会被取消）
		if tr.Revision != gr.FP.TrustRev {
			return nil, nil, ErrSuperseded
		}
		return a.authTr.client(tr, pol, ip, base.IPPTimeout)
	case gr.FP.InsecureAuth && ep.Kind == EndpointIPPQueue && ep.Scheme == "http":
		sess, err := pol.PinnedSession(queueOrigin(ep), ip, base.IPPTimeout, &http.Transport{})
		if err != nil {
			return nil, nil, err
		}
		return sess.Client, sess.Transport.CloseIdleConnections, nil
	}
	return nil, nil, errors.New("没有可用于发送账号的连接")
}
