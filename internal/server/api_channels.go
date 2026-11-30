package server

import (
	"errors"
	"net/http"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

type channelView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Enabled   bool   `json:"enabled"`
	URLHint   string `json:"url_hint"`
	SecretSet bool   `json:"secret_set"`
	Revision  uint64 `json:"revision"`
	// PolicyError：地址不符合当前的发送策略（发送时会失败），只在列表中给出
	PolicyError string    `json:"policy_error,omitempty"`
	LastTestAt  time.Time `json:"last_test_at,omitzero"`
	LastTestOK  bool      `json:"last_test_ok"`
	LastTestErr string    `json:"last_test_error,omitempty"`
}

func viewChannel(c Channel) channelView {
	return channelView{ID: c.ID, Name: c.Name, Kind: c.Kind, Enabled: c.Enabled, URLHint: c.URLHint, SecretSet: c.SecretEn != "", Revision: c.Revision,
		LastTestAt: c.LastTestAt, LastTestOK: c.LastTestOK, LastTestErr: c.LastTestErr}
}

// channelPolicyError 返回渠道地址违反发送策略的原因（不违反时为空）。
func (a *App) channelPolicyError(pol compiledEgress, c Channel) string {
	raw, err := a.sec.Open(c.URLEnc, "channel/"+c.ID+"/url")
	if err != nil {
		return ""
	}
	return egressViolation(pol, c.Kind, raw)
}

func (a *App) hChannels(w http.ResponseWriter, r *http.Request) error {
	var cs []Channel
	err := a.st.View(func(tx *bolt.Tx) error {
		var err error
		cs, err = listJSON[Channel](tx, bChannels)
		return err
	})
	pol, perr := a.egress()
	out := []channelView{}
	for _, c := range cs {
		v := viewChannel(c)
		if perr == nil {
			v.PolicyError = a.channelPolicyError(pol, c)
		}
		out = append(out, v)
	}
	if err == nil {
		writeData(w, 200, out)
	}
	return err
}

type channelReq struct {
	Kind     string  `json:"kind"` // 只在创建时使用，之后不能修改
	Name     string  `json:"name"`
	URL      *string `json:"url"`    // nil：保持不变
	Secret   *string `json:"secret"` // nil：保持不变；""：清除
	Enabled  bool    `json:"enabled"`
	Revision uint64  `json:"revision"`
}

// applyChannel 按请求修改渠道；pol 是当前的发送策略（调用者在同一个事务中读取）。
// 地址或签名密钥变了时，清除之前的发送结果（那是旧配置的结果）；提交的值和原来一样时不算修改
// （加密结果每次不同，所以按解密后的值比较，一样时保留原来的密文）。
func (a *App) applyChannel(c *Channel, req channelReq, pol compiledEgress) error {
	oldURL, oldSecret := c.URLEnc, c.SecretEn
	same := func(enc, aad, plain string) bool {
		if enc == "" {
			return plain == ""
		}
		old, err := a.sec.Open(enc, aad)
		return err == nil && old == plain
	}
	defer func() {
		if c.URLEnc != oldURL || c.SecretEn != oldSecret {
			c.LastTestAt, c.LastTestOK, c.LastTestErr, c.LastTestRev = time.Time{}, false, "", 0
			c.LastOKAt, c.LastFailAt = time.Time{}, time.Time{}
		}
	}()
	if strings.TrimSpace(req.Name) == "" {
		return badRequest("name", "请填写名称")
	}
	if err := checkText("name", req.Name, 64); err != nil {
		return err
	}
	c.Name, c.Enabled = strings.TrimSpace(req.Name), req.Enabled
	if req.URL != nil {
		u, err := ValidateChannelURL(c.Kind, strings.TrimSpace(*req.URL))
		if err != nil {
			return badRequest("url", "%s", err.Error())
		}
		if msg := egressViolation(pol, c.Kind, u.String()); msg != "" {
			return badRequest("url", "%s", msg)
		}
		if !same(c.URLEnc, "channel/"+c.ID+"/url", u.String()) {
			if c.URLEnc, err = a.sec.Seal(u.String(), "channel/"+c.ID+"/url"); err != nil {
				return err
			}
		}
		c.URLHint = u.Scheme + "://" + u.Host
	}
	if c.URLEnc == "" {
		return badRequest("url", "请填写通知地址")
	}
	if req.Secret != nil {
		if len(*req.Secret) > 256 {
			return badRequest("secret", "签名密钥太长")
		}
		if c.Kind == ChannelWeCom && *req.Secret != "" {
			return badRequest("secret", "企业微信群机器人没有签名密钥，请留空")
		}
		if !same(c.SecretEn, "channel/"+c.ID+"/secret", *req.Secret) {
			var err error
			if c.SecretEn, err = a.sec.Seal(*req.Secret, "channel/"+c.ID+"/secret"); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a *App) hCreateChannel(w http.ResponseWriter, r *http.Request) error {
	var req channelReq
	if err := decode(r, &req); err != nil {
		return err
	}
	if req.Kind == "" {
		req.Kind = ChannelWebhook
	}
	if req.Kind != ChannelWebhook && !isIM(req.Kind) {
		return badRequest("kind", "不支持的渠道类型")
	}
	c := Channel{ID: newID("ch"), Kind: req.Kind, Revision: 1}
	if err := a.st.Update(func(tx *bolt.Tx) error {
		pol, err := egressTx(tx)
		if err != nil {
			return err
		}
		if err := a.applyChannel(&c, req, pol); err != nil {
			return err
		}
		return putJSON(tx, bChannels, c.ID, c)
	}); err != nil {
		return err
	}
	writeData(w, 201, viewChannel(c))
	return nil
}

func (a *App) hUpdateChannel(w http.ResponseWriter, r *http.Request) error {
	var req channelReq
	if err := decode(r, &req); err != nil {
		return err
	}
	var out Channel
	err := a.st.Update(func(tx *bolt.Tx) error {
		var c Channel
		if err := getJSON(tx, bChannels, r.PathValue("id"), &c); err != nil {
			return err
		}
		if c.Revision != req.Revision {
			return ErrConflict
		}
		if req.Kind != "" && req.Kind != c.Kind && !(c.Kind == "" && req.Kind == ChannelWebhook) {
			return badRequest("kind", "渠道类型不能修改，请新建一个渠道")
		}
		if c.Kind == "" {
			c.Kind = ChannelWebhook
		}
		pol, err := egressTx(tx)
		if err != nil {
			return err
		}
		if err := a.applyChannel(&c, req, pol); err != nil {
			return err
		}
		c.Revision++
		out = c
		return putJSON(tx, bChannels, c.ID, c)
	})
	if err != nil {
		return err
	}
	writeData(w, 200, viewChannel(out))
	return nil
}

func (a *App) hDeleteChannel(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	err := a.st.Update(func(tx *bolt.Tx) error {
		var c Channel
		if err := getJSON(tx, bChannels, id, &c); err != nil {
			return err
		}
		rules, err := listJSON[Rule](tx, bRules)
		if err != nil {
			return err
		}
		for _, ru := range rules {
			kept := ru.ChannelIDs[:0]
			for _, x := range ru.ChannelIDs {
				if x != id {
					kept = append(kept, x)
				}
			}
			if len(kept) != len(ru.ChannelIDs) {
				ru.ChannelIDs = kept
				ru.Revision++
				if err := putJSON(tx, bRules, ru.ID, ru); err != nil {
					return err
				}
			}
		}
		if err := updatePending(tx, func(d *Delivery) bool {
			if d.ChannelID != id {
				return false
			}
			d.State, d.LastError = DeliveryCancelled, "通知渠道已删除"
			return true
		}); err != nil {
			return err
		}
		return del(tx, bChannels, id)
	})
	if err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (a *App) hTestChannel(w http.ResponseWriter, r *http.Request) error {
	err := a.TestChannel(r.Context(), r.PathValue("id"))
	if errors.Is(err, ErrNotFound) {
		return err
	}
	res := map[string]any{"ok": err == nil}
	if err != nil {
		res["error"] = err.Error()
	}
	writeData(w, 200, res)
	return nil
}

func (a *App) hDeliveries(w http.ResponseWriter, r *http.Request) error {
	var ds []Delivery
	limit, before := pageLimit(r, 100, 500), r.URL.Query().Get("before")
	err := a.st.View(func(tx *bolt.Tx) error {
		start, err := pageCursor(before, r.URL.Query().Get("before_at"), func(id string) (time.Time, bool) {
			var b Delivery
			ok := getJSON(tx, bOutbox, id, &b) == nil
			return b.CreatedAt, ok
		})
		if err != nil {
			return err
		}
		pageNewest(tx, bOutboxTime, start, limit, func(id string) bool {
			var d Delivery
			if getJSON(tx, bOutbox, id, &d) != nil {
				return false
			}
			ds = append(ds, d)
			return true
		})
		return nil
	})
	if ds == nil {
		ds = []Delivery{}
	}
	if err == nil {
		writeData(w, 200, ds)
	}
	return err
}
