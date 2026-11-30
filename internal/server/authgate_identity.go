package server

import (
	"bytes"
	"errors"
	"sort"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// 设备身份：发送凭据前确认对方是那台打印机，以及同一设备不同记录的合并别名。只操作数据，不获取锁（见 authgate.go）。

const (
	maxAliasHops   = 16
	identityPrefix = "id:"
	devAliasPrefix = "dev:"
)

// AuthIdentity 是一台打印机与“发送凭据前确认身份”有关的设置。
type AuthIdentity struct {
	PrinterID string `json:"printer_id"`
	// AckUnverified：管理员明确接受“无法匿名确认身份”，允许发送 v1/v2c community 等凭据
	AckUnverified bool      `json:"ack_unverified,omitempty"`
	AckBy         string    `json:"ack_by,omitempty"`
	AckAt         time.Time `json:"ack_at,omitzero"`
	// SNMPv3 引擎 ID：批准后固定，变化时停止发送并等待重新批准
	// NeedsAck：曾因无法匿名确认身份而未发送凭据，等待管理员确认（只用于提示，不影响判断）
	NeedsAck      bool      `json:"needs_ack,omitempty"`
	NeedsAckAt    time.Time `json:"needs_ack_at,omitzero"`
	EnginePin     string    `json:"engine_pin,omitempty"`
	PendingEngine string    `json:"pending_engine,omitempty"`
	PendingAt     time.Time `json:"pending_at,omitzero"`
	Revision      uint64    `json:"revision"`
}

// bumpIdentityRev 递增打印机的身份版本（使依据旧身份的提交和采集结果失效）。
func bumpIdentityRev(tx *bolt.Tx, printerID string) error {
	ai, err := getAuthIdentity(tx, printerID)
	if err != nil {
		return err
	}
	ai.Revision++
	return putJSON(tx, bAuthID, printerID, ai)
}

func getAuthIdentity(tx *bolt.Tx, printerID string) (AuthIdentity, error) {
	ai := AuthIdentity{PrinterID: printerID}
	if err := getJSON(tx, bAuthID, printerID, &ai); err != nil && !errors.Is(err, ErrNotFound) {
		return ai, err
	}
	return ai, nil
}

// ---- 身份确认 ----

// idProbe 是发送凭据前的匿名探测结果。
type idProbe struct {
	Serial   string // 匿名 IPP 读到的序列号（可能为空）
	EngineID string // SNMPv3 引擎 ID（十六进制；只在使用 v3 凭据时探测）
}

// evalIdentity 判断能否向这台打印机发送凭据，返回要固定使用的 SNMPv3 引擎 ID。
// cryptoID 表示发送凭据的连接本身能证明对方身份（已批准或已校验的 TLS 证书），此时不需要匿名序列号或管理员确认。
func evalIdentity(rec *PrinterRecord, ai AuthIdentity, cred *Credential, pr idProbe, cryptoID bool) (string, *gateBlock) {
	if rec.IdentityReview {
		return "", &gateBlock{Code: "identity_review", Msg: "设备身份待确认，确认前不发送凭据"}
	}
	confirmed, anon := norm(confirmedSerial(rec)), norm(pr.Serial)
	if anon != "" && confirmed != "" && anon != confirmed {
		return "", &gateBlock{Code: "identity_mismatch", Msg: "匿名读取的序列号与记录不符，已暂停发送凭据并等待确认",
			Action: "review", Value: strings.TrimSpace(pr.Serial)}
	}
	if cred.Kind == CredSNMPv3 {
		switch {
		case pr.EngineID == "":
			return "", &gateBlock{Code: "engine_unknown", Msg: "无法读取 SNMPv3 引擎 ID，未发送凭据"}
		case ai.EnginePin == "":
			return "", &gateBlock{Code: "engine_pending", Msg: "SNMPv3 引擎 ID 尚未批准，请在打印机详情页核对后批准",
				Action: "engine", Value: pr.EngineID}
		case ai.EnginePin != pr.EngineID:
			return "", &gateBlock{Code: "engine_changed", Msg: "SNMPv3 引擎 ID 已变化，已停止发送凭据，请核对后重新批准",
				Action: "engine", Value: pr.EngineID}
		}
		return ai.EnginePin, nil
	}
	if (anon != "" && anon == confirmed) || ai.AckUnverified || cryptoID {
		return "", nil
	}
	return "", &gateBlock{Code: "identity_unverified", Msg: "无法匿名确认设备身份，请在打印机详情页确认后再发送凭据", Action: "ack"}
}

// canonDevice 沿合并别名找到设备的规范 ID。
func canonDevice(tx *bolt.Tx, dev string) string {
	for range maxAliasHops {
		v := tx.Bucket(bAliases).Get([]byte(devAliasPrefix + dev))
		if v == nil {
			return dev
		}
		dev = string(v)
	}
	return dev
}

// identityDevice 返回身份（序列号、引擎 ID、证书）当前所属设备的规范 ID；还没有记录时返回 ""。
func identityDevice(tx *bolt.Tx, identity string) string {
	if v := tx.Bucket(bAliases).Get([]byte(identityPrefix + identity)); v != nil {
		return canonDevice(tx, string(v))
	}
	return ""
}

func setIdentityDevice(tx *bolt.Tx, identity, dev string) error {
	return tx.Bucket(bAliases).Put([]byte(identityPrefix+identity), []byte(dev))
}

// mergeDevices 把同一身份对应的两个设备合并：较早创建的保留，失败锁定并入保留的设备，
// 记录设备别名并压平别名链（链长始终不超过 1），身份指向保留的设备。返回 (保留, 并入)。
func mergeDevices(tx *bolt.Tx, x, y, identity string) (keep, lose string, err error) {
	keep, lose = olderDevice(tx, x, y)
	if err = mergeLockouts(tx, keep, lose); err != nil {
		return
	}
	if err = tx.Bucket(bAliases).Put([]byte(devAliasPrefix+lose), []byte(keep)); err != nil {
		return
	}
	if err = repointAliases(tx, lose, keep); err != nil {
		return
	}
	err = setIdentityDevice(tx, identity, keep)
	return
}

// repointAliases 把指向 from 的设备别名改为指向 to。
func repointAliases(tx *bolt.Tx, from, to string) error {
	b := tx.Bucket(bAliases)
	var keys [][]byte
	c := b.Cursor()
	prefix := []byte(devAliasPrefix)
	for k, v := c.Seek(prefix); k != nil && bytes.HasPrefix(k, prefix); k, v = c.Next() {
		if string(v) == from {
			keys = append(keys, append([]byte(nil), k...))
		}
	}
	for _, k := range keys {
		if err := b.Put(k, []byte(to)); err != nil {
			return err
		}
	}
	return nil
}

// olderDevice 返回 (保留, 并入)：较早创建的打印机保留；无法比较时按 ID 排序。
func olderDevice(tx *bolt.Tx, x, y string) (string, string) {
	created := func(id string) time.Time {
		var p PrinterRecord
		if getJSON(tx, bPrinters, id, &p) == nil {
			return p.CreatedAt
		}
		return time.Time{}
	}
	cx, cy := created(x), created(y)
	switch {
	case !cx.IsZero() && !cy.IsZero() && !cx.Equal(cy):
		if cx.Before(cy) {
			return x, y
		}
		return y, x
	}
	ids := []string{x, y}
	sort.Strings(ids)
	return ids[0], ids[1]
}
