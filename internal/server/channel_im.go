package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
)

// 企业微信、钉钉、飞书群机器人。三家都要求特定的 JSON 格式，通用 Webhook 无法直接发到群里。
//
// 每家都有发送频率限制（企业微信、钉钉约每分钟 20 条），因此同一个群机器人两次发送至少间隔 imMinGap；
// 被限流时（企业微信 45009、钉钉 130101、飞书 HTTP 429 或 11232）一分钟后重试。
// 签名每次发送（含重试）都重新计算。

// imMinGap 是同一个群机器人两次发送的最小间隔（发件箱每 5 秒检查一次，实际约每分钟 12 条以内）。
const imMinGap = 3 * time.Second

// imMaxText 是群消息正文的最大字节数（企业微信文本消息上限 2048 字节，留出余量）。
const imMaxText = 1800

// isIM 判断是否为群机器人渠道。
func isIM(kind string) bool {
	return kind == ChannelWeCom || kind == ChannelDingTalk || kind == ChannelFeishu
}

// channelKindName 用于界面和错误信息。
func channelKindName(kind string) string {
	switch kind {
	case ChannelWeCom:
		return "企业微信群机器人"
	case ChannelDingTalk:
		return "钉钉群机器人"
	case ChannelFeishu:
		return "飞书群机器人"
	}
	return "通用 Webhook"
}

// ValidateChannelURL 按渠道类型检查地址。群机器人只接受官方域名和路径（HTTPS）。
func ValidateChannelURL(kind, raw string) (*url.URL, error) {
	u, err := ValidateWebhookURL(raw)
	if err != nil || kind == ChannelWebhook {
		return u, err
	}
	bad := func(example string) (*url.URL, error) {
		return nil, fmt.Errorf("这不是%s的地址，应形如 %s（在群设置 → 机器人中复制）", channelKindName(kind), example)
	}
	if u.Scheme != "https" || u.Port() != "" || u.Fragment != "" {
		return bad("https://…")
	}
	q := u.Query()
	switch kind {
	case ChannelWeCom:
		if u.Host != "qyapi.weixin.qq.com" || u.Path != "/cgi-bin/webhook/send" || q.Get("key") == "" {
			return bad("https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=…")
		}
	case ChannelDingTalk:
		if u.Host != "oapi.dingtalk.com" || u.Path != "/robot/send" || q.Get("access_token") == "" {
			return bad("https://oapi.dingtalk.com/robot/send?access_token=…")
		}
		// 加签参数由程序每次计算，地址里不应带固定的值
		q.Del("timestamp")
		q.Del("sign")
		u.RawQuery = q.Encode()
	case ChannelFeishu:
		if (u.Host != "open.feishu.cn" && u.Host != "open.larksuite.com") ||
			!strings.HasPrefix(u.Path, "/open-apis/bot/v2/hook/") || len(u.Path) <= len("/open-apis/bot/v2/hook/") {
			return bad("https://open.feishu.cn/open-apis/bot/v2/hook/…")
		}
	default:
		return nil, fmt.Errorf("不支持的渠道类型")
	}
	return u, nil
}

// imText 生成群消息正文。标题都含“打印机”，方便在钉钉里用“自定义关键词”安全设置。
func imText(p WebhookPayload) string {
	var title string
	switch p.State {
	case EventFiring:
		title = "【打印机告警】"
	case EventReminder:
		title = "【打印机告警·提醒】"
	case EventRecovered:
		title = "【打印机恢复】"
	default:
		title = "【打印机监控·测试】"
	}
	return truncate(title+p.Message, imMaxText)
}

// dingSign 计算钉钉加签：Base64(HmacSHA256(key=secret, msg=timestamp+"\n"+secret))，timestamp 为毫秒。
func dingSign(secret string, tsMillis int64) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(strconv.FormatInt(tsMillis, 10) + "\n" + secret))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// feishuSign 计算飞书签名：Base64(HmacSHA256(key=timestamp+"\n"+secret, msg=空))，timestamp 为秒。
func feishuSign(secret string, tsSec int64) string {
	m := hmac.New(sha256.New, []byte(strconv.FormatInt(tsSec, 10)+"\n"+secret))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// buildIMRequest 生成群机器人请求（地址、请求体）。
func buildIMRequest(kind, rawURL, secret string, p WebhookPayload, now time.Time) (string, []byte, error) {
	text := imText(p)
	var body any
	switch kind {
	case ChannelWeCom:
		body = map[string]any{"msgtype": "text", "text": map[string]string{"content": text}}
	case ChannelDingTalk:
		body = map[string]any{"msgtype": "text", "text": map[string]string{"content": text}}
		if secret != "" {
			u, err := url.Parse(rawURL)
			if err != nil {
				return "", nil, err
			}
			ts := now.UnixMilli()
			q := u.Query()
			q.Set("timestamp", strconv.FormatInt(ts, 10))
			q.Set("sign", dingSign(secret, ts))
			u.RawQuery = q.Encode()
			rawURL = u.String()
		}
	case ChannelFeishu:
		m := map[string]any{"msg_type": "text", "content": map[string]string{"text": text}}
		if secret != "" {
			ts := now.Unix()
			m["timestamp"] = strconv.FormatInt(ts, 10)
			m["sign"] = feishuSign(secret, ts)
		}
		body = m
	default:
		return "", nil, fmt.Errorf("不支持的渠道类型")
	}
	b, err := json.Marshal(body)
	return rawURL, b, err
}

// imResult 解析群机器人的返回结果。必须明确返回成功，格式不对也算失败。
func imResult(kind string, raw []byte) error {
	var r struct {
		ErrCode    *int   `json:"errcode"`
		ErrMsg     string `json:"errmsg"`
		Code       *int   `json:"code"`
		Msg        string `json:"msg"`
		StatusCode *int   `json:"StatusCode"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return &sendError{msg: "对方返回的内容无法识别（请确认地址是群机器人的 Webhook 地址）"}
	}
	code, msg := (*int)(nil), r.ErrMsg
	switch kind {
	case ChannelWeCom, ChannelDingTalk:
		code = r.ErrCode
	case ChannelFeishu:
		code, msg = r.Code, r.Msg
		if code == nil {
			code = r.StatusCode
		}
	}
	if code == nil {
		return &sendError{msg: "对方返回的内容无法识别（请确认地址是群机器人的 Webhook 地址）"}
	}
	if *code == 0 {
		return nil
	}
	msg = collector.SanitizeError(truncate(msg, 200))
	limited := (kind == ChannelWeCom && (*code == 45009 || *code == -1)) ||
		(kind == ChannelDingTalk && *code == 130101) ||
		(kind == ChannelFeishu && *code == 11232)
	if limited {
		return &sendError{msg: fmt.Sprintf("发送太频繁，稍后重试（错误码 %d）", *code), Retry: true, After: time.Minute}
	}
	hint := ""
	switch {
	case kind == ChannelDingTalk && *code == 310000:
		hint = "。请检查加签密钥，或在钉钉机器人安全设置里添加关键词“打印机”"
	case kind == ChannelFeishu && *code == 19021:
		hint = "。请检查签名密钥，并确认服务器时间准确"
	case kind == ChannelFeishu && *code == 19024:
		hint = "。请在飞书机器人安全设置里添加关键词“打印机”"
	}
	return &sendError{msg: fmt.Sprintf("对方返回错误 %d：%s%s", *code, msg, hint)}
}

// sendIM 发送一条群机器人消息。
func (a *App) sendIM(ctx context.Context, ch Channel, rawURL, secret string, p WebhookPayload) error {
	target, body, err := buildIMRequest(ch.Kind, rawURL, secret, p, a.now())
	if err != nil {
		return &sendError{msg: "通知地址无效"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return &sendError{msg: "通知地址无效"}
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", "PrinterBridge")
	resp, err := a.webhook.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // 不把完整地址（含密钥）写进错误信息
		}
		return &sendError{msg: "发送失败：" + err.Error(), Retry: true}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return imResult(ch.Kind, raw)
	case resp.StatusCode == 429:
		return &sendError{msg: "发送太频繁，稍后重试（HTTP 429）", Retry: true, After: time.Minute}
	case resp.StatusCode == 408 || resp.StatusCode >= 500:
		return &sendError{msg: fmt.Sprintf("对方返回 HTTP %d", resp.StatusCode), Retry: true}
	default:
		return &sendError{msg: fmt.Sprintf("对方返回 HTTP %d（请检查地址）", resp.StatusCode)}
	}
}
