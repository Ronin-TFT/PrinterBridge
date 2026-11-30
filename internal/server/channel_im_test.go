package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestValidateChannelURL(t *testing.T) {
	ok := map[string]string{
		ChannelWeCom:    "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc",
		ChannelDingTalk: "https://oapi.dingtalk.com/robot/send?access_token=abc&timestamp=1&sign=x",
		ChannelFeishu:   "https://open.feishu.cn/open-apis/bot/v2/hook/abc",
	}
	for k, u := range ok {
		got, err := ValidateChannelURL(k, u)
		if err != nil {
			t.Errorf("%s：%v", k, err)
			continue
		}
		if k == ChannelDingTalk && (got.Query().Get("sign") != "" || got.Query().Get("timestamp") != "") {
			t.Errorf("钉钉地址里固定的加签参数应去掉：%s", got)
		}
	}
	bad := map[string]string{
		ChannelWeCom:    "http://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc", // 不是 HTTPS
		ChannelDingTalk: "https://oapi.dingtalk.com/robot/send",                    // 缺少 access_token
		ChannelFeishu:   "https://evil.example/open-apis/bot/v2/hook/abc",          // 不是官方域名
	}
	for k, u := range bad {
		if _, err := ValidateChannelURL(k, u); err == nil {
			t.Errorf("%s 应拒绝 %s", k, u)
		}
	}
	if _, err := ValidateChannelURL(ChannelWeCom, "https://qyapi.weixin.qq.com:8443/cgi-bin/webhook/send?key=a"); err == nil {
		t.Error("应拒绝带端口的地址")
	}
	if _, err := ValidateChannelURL(ChannelWebhook, "http://10.0.0.5/hook"); err != nil {
		t.Errorf("通用 Webhook 应允许内网 HTTP 地址：%v", err)
	}
}

func TestIMSigning(t *testing.T) {
	now := time.UnixMilli(1700000000123)
	p := WebhookPayload{State: EventFiring, Message: "打印机 A 青色余量 5%"}

	// 钉钉：timestamp（毫秒）和 sign 放在地址里
	target, body, err := buildIMRequest(ChannelDingTalk, "https://oapi.dingtalk.com/robot/send?access_token=t", "SECabc", p, now)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(target)
	m := hmac.New(sha256.New, []byte("SECabc"))
	m.Write([]byte("1700000000123\nSECabc"))
	if u.Query().Get("timestamp") != "1700000000123" || u.Query().Get("sign") != base64.StdEncoding.EncodeToString(m.Sum(nil)) {
		t.Errorf("钉钉加签不对：%s", target)
	}
	var dt struct {
		MsgType string `json:"msgtype"`
		Text    struct{ Content string }
	}
	_ = json.Unmarshal(body, &dt)
	if dt.MsgType != "text" || !strings.HasPrefix(dt.Text.Content, "【打印机告警】") {
		t.Errorf("钉钉消息格式不对：%s", body)
	}

	// 飞书：key = timestamp（秒）+"\n"+secret，消息为空
	_, body, err = buildIMRequest(ChannelFeishu, "https://open.feishu.cn/open-apis/bot/v2/hook/x", "s3", p, now)
	if err != nil {
		t.Fatal(err)
	}
	var fs struct {
		MsgType   string `json:"msg_type"`
		Timestamp string
		Sign      string
		Content   struct{ Text string }
	}
	_ = json.Unmarshal(body, &fs)
	m = hmac.New(sha256.New, []byte("1700000000\ns3"))
	if fs.MsgType != "text" || fs.Timestamp != "1700000000" || fs.Sign != base64.StdEncoding.EncodeToString(m.Sum(nil)) || fs.Content.Text == "" {
		t.Errorf("飞书签名或格式不对：%s", body)
	}

	// 没有密钥时不带签名
	_, body, _ = buildIMRequest(ChannelFeishu, "https://open.feishu.cn/open-apis/bot/v2/hook/x", "", p, now)
	if strings.Contains(string(body), "sign") {
		t.Errorf("没有密钥不应带签名：%s", body)
	}
	// 超长消息被截断
	long := WebhookPayload{State: EventFiring, Message: strings.Repeat("长", 2000)}
	_, body, _ = buildIMRequest(ChannelWeCom, "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=a", "", long, now)
	_ = json.Unmarshal(body, &dt)
	if len(dt.Text.Content) > imMaxText+8 {
		t.Errorf("消息应截断到 %d 字节以内，实际 %d", imMaxText, len(dt.Text.Content))
	}
}

func TestIMResult(t *testing.T) {
	cases := []struct {
		kind, body string
		ok, retry  bool
	}{
		{ChannelWeCom, `{"errcode":0,"errmsg":"ok"}`, true, false},
		{ChannelWeCom, `{"errcode":45009,"errmsg":"api freq out of limit"}`, false, true},
		{ChannelWeCom, `{"errcode":93000,"errmsg":"invalid webhook url"}`, false, false},
		{ChannelWeCom, `{"errmsg":"ok"}`, false, false}, // 缺少 errcode 不算成功
		{ChannelWeCom, `<html>`, false, false},
		{ChannelDingTalk, `{"errcode":0}`, true, false},
		{ChannelDingTalk, `{"errcode":130101,"errmsg":"send too fast"}`, false, true},
		{ChannelDingTalk, `{"errcode":310000,"errmsg":"sign not match"}`, false, false},
		{ChannelFeishu, `{"code":0,"msg":"success","data":{}}`, true, false},
		{ChannelFeishu, `{"StatusCode":0,"StatusMessage":"success"}`, true, false},
		{ChannelFeishu, `{"code":19021,"msg":"sign match fail"}`, false, false},
		{ChannelFeishu, `{"code":11232,"msg":"frequency limited"}`, false, true},
		{ChannelFeishu, `{}`, false, false},
	}
	for _, c := range cases {
		err := imResult(c.kind, []byte(c.body))
		if (err == nil) != c.ok {
			t.Errorf("%s %s：err=%v", c.kind, c.body, err)
			continue
		}
		var se *sendError
		if err != nil && errors.As(err, &se) && se.Retry != c.retry {
			t.Errorf("%s %s：retry=%v，应为 %v", c.kind, c.body, se.Retry, c.retry)
		}
	}
}

func TestSendIM(t *testing.T) {
	a := newTestApp(t)
	var got []byte
	reply := `{"errcode":0,"errmsg":"ok"}`
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	defer srv.Close()
	ch := Channel{ID: "c", Kind: ChannelWeCom}
	p := WebhookPayload{State: EventRecovered, Message: "已恢复"}
	if err := a.sendIM(context.Background(), ch, srv.URL+"/cgi-bin/webhook/send?key=k", "", p); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "【打印机恢复】已恢复") {
		t.Errorf("请求体不对：%s", got)
	}
	status = 429
	var se *sendError
	if err := a.sendIM(context.Background(), ch, srv.URL, "", p); !errors.As(err, &se) || !se.Retry || se.After != time.Minute {
		t.Errorf("HTTP 429 应一分钟后重试：%v", err)
	}
	status, reply = 200, `{"errcode":93000,"errmsg":"invalid webhook url, key=SECRET"}`
	if err := a.sendIM(context.Background(), ch, srv.URL, "", p); err == nil || errors.As(err, &se) && se.Retry {
		t.Errorf("地址错误不应重试：%v", err)
	}
}

func TestChannelKindAPI(t *testing.T) {
	a := newTestApp(t)
	c := adminClient(t, a)
	var ch channelView
	if code := c.do("POST", "/channels", map[string]any{"kind": "wecom", "name": "运维群", "enabled": true,
		"url": "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc"}, &ch); code != 201 || ch.Kind != ChannelWeCom {
		t.Fatalf("创建企业微信渠道失败：%d %+v", code, ch)
	}
	if code := c.do("POST", "/channels", map[string]any{"kind": "wecom", "name": "x", "enabled": true,
		"url": "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc", "secret": "s"}, nil); code != 400 {
		t.Fatalf("企业微信不应接受签名密钥：%d", code)
	}
	if code := c.do("POST", "/channels", map[string]any{"kind": "dingtalk", "name": "x", "enabled": true,
		"url": "https://example.com/robot/send?access_token=a"}, nil); code != 400 {
		t.Fatalf("钉钉渠道应拒绝非官方地址：%d", code)
	}
	if code := c.do("POST", "/channels", map[string]any{"kind": "sms", "name": "x", "enabled": true, "url": "https://a.example"}, nil); code != 400 {
		t.Fatalf("未知渠道类型应 400：%d", code)
	}
	if code := c.do("PUT", "/channels/"+ch.ID, map[string]any{"kind": "webhook", "name": "x", "enabled": true, "revision": ch.Revision}, nil); code != 400 {
		t.Fatalf("渠道类型不能修改：%d", code)
	}
	if code := c.do("PUT", "/channels/"+ch.ID, map[string]any{"name": "改名", "enabled": true, "revision": ch.Revision}, &ch); code != 200 || ch.Name != "改名" {
		t.Fatalf("不带类型的修改应成功：%d", code)
	}
}
