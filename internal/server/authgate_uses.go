package server

import (
	"errors"
	"time"

	bolt "go.etcd.io/bbolt"
)

// 每台打印机最近的凭据使用结果，显示在打印机详情页。只操作数据，不获取锁（见 authgate.go）。

// MaxUseResults 是每台打印机保留的使用结果条数。
const MaxUseResults = 20

// 提交结果
const (
	UseOK         = "ok"
	UseAuthFailed = "auth_failed"
	UseError      = "error"
)

// UseResult 是一次凭据使用的结果（每台打印机保留最近若干条）。
type UseResult struct {
	CredentialID string    `json:"credential_id"`
	Protocol     string    `json:"protocol"`
	At           time.Time `json:"at"`
	Outcome      string    `json:"outcome"` // ok、auth_failed、error
}

// loadUses 返回打印机最近的凭据使用结果（从旧到新）。
func loadUses(tx *bolt.Tx, printerID string) ([]UseResult, error) {
	var uses []UseResult
	if err := getJSON(tx, bUses, printerID, &uses); err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	return uses, nil
}

// recordUse 追加一次凭据使用结果，每台打印机只保留最近 MaxUseResults 条。
func recordUse(tx *bolt.Tx, printerID string, u UseResult) error {
	uses, err := loadUses(tx, printerID)
	if err != nil {
		return err
	}
	uses = append(uses, u)
	if len(uses) > MaxUseResults {
		uses = uses[len(uses)-MaxUseResults:]
	}
	return putJSON(tx, bUses, printerID, uses)
}
