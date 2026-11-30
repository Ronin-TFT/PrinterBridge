package server

import (
	"errors"
	"time"

	bolt "go.etcd.io/bbolt"
)

// 失败锁定域（设备, 账号）：连续认证失败后冷却，避免把打印机上的账号锁死。只操作数据，不获取锁（见 authgate.go）。

// 失败锁定参数
const (
	LockoutAfter = 2
	LockoutBase  = 15 * time.Minute
	LockoutMax   = 6 * time.Hour
)

// Lockout 是一个失败锁定域（设备, 账号）的状态。只持久化失败次数、冷却和时间。
type Lockout struct {
	DeviceID      string    `json:"device_id"`
	AccountKey    string    `json:"account_key"`
	Failures      int       `json:"failures"`
	CooldownUntil time.Time `json:"cooldown_until,omitzero"`
	LastFailureAt time.Time `json:"last_failure_at,omitzero"`
}

func lockoutKey(device, account string) string { return device + "\x00" + account }

// cooldownFor 返回连续失败 n 次后的冷却时间：第 2 次起 15 分钟，每次翻倍，最多 6 小时。
func cooldownFor(n int) time.Duration {
	if n < LockoutAfter {
		return 0
	}
	d := LockoutBase
	for i := LockoutAfter; i < n && d < LockoutMax; i++ {
		d *= 2
	}
	return min(d, LockoutMax)
}

// lockoutBlock 返回该域仍在冷却中时的阻止原因；不在冷却中返回 nil。
func lockoutBlock(tx *bolt.Tx, dev, account string, now time.Time) *gateBlock {
	var lo Lockout
	if err := getJSON(tx, bLockouts, lockoutKey(dev, account), &lo); err == nil && now.Before(lo.CooldownUntil) {
		return &gateBlock{Code: "cooldown", Msg: "该账号连续认证失败，冷却中（至 " + lo.CooldownUntil.Local().Format("15:04") + "）"}
	}
	return nil
}

// noteLockout 记下一次可锁定提交的结果：成功清除该域的失败计数；认证失败加一次，并按次数设置冷却。
// countFailure 为 false（管理员在提交期间重置了该域）时这次失败不计数。其他结果不影响锁定。
func noteLockout(tx *bolt.Tx, dev, account, outcome string, countFailure bool, now time.Time) error {
	key := lockoutKey(dev, account)
	switch {
	case outcome == UseOK:
		return del(tx, bLockouts, key)
	case outcome != UseAuthFailed || !countFailure:
		return nil
	}
	var lo Lockout
	if err := getJSON(tx, bLockouts, key, &lo); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	lo.DeviceID, lo.AccountKey = dev, account
	lo.Failures++
	lo.LastFailureAt = now
	if d := cooldownFor(lo.Failures); d > 0 {
		lo.CooldownUntil = now.Add(d)
	}
	return putJSON(tx, bLockouts, key, lo)
}

// mergeLockouts 把 lose 的锁定状态并入 keep：失败次数取较大值，冷却取较晚者。
func mergeLockouts(tx *bolt.Tx, keep, lose string) error {
	all, err := listJSON[Lockout](tx, bLockouts)
	if err != nil {
		return err
	}
	for _, lo := range all {
		if lo.DeviceID != lose {
			continue
		}
		var k Lockout
		kk := lockoutKey(keep, lo.AccountKey)
		if err := getJSON(tx, bLockouts, kk, &k); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		k.DeviceID, k.AccountKey = keep, lo.AccountKey
		k.Failures = max(k.Failures, lo.Failures)
		if lo.CooldownUntil.After(k.CooldownUntil) {
			k.CooldownUntil = lo.CooldownUntil
		}
		if lo.LastFailureAt.After(k.LastFailureAt) {
			k.LastFailureAt = lo.LastFailureAt
		}
		if err := putJSON(tx, bLockouts, kk, k); err != nil {
			return err
		}
		if err := del(tx, bLockouts, lockoutKey(lose, lo.AccountKey)); err != nil {
			return err
		}
	}
	return nil
}
