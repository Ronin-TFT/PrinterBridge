package server

import (
	"fmt"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestRevokedTokenStaysRevoked(t *testing.T) {
	a := newTestApp(t)
	tok, full, err := a.CreateToken("x", ScopeRead, 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	_ = a.st.Update(func(tx *bolt.Tx) error { return del(tx, bTokens, tok.ID) })
	if _, err := a.CheckToken(full); err == nil {
		t.Fatal("已吊销的令牌应无效")
	}
	var n int
	_ = a.st.View(func(tx *bolt.Tx) error { n = tx.Bucket(bTokens).Stats().KeyN; return nil })
	if n != 0 {
		t.Fatal("校验令牌不应把已吊销的令牌写回")
	}
}

func TestLoginRacingPasswordChange(t *testing.T) {
	a := newTestApp(t)
	tok, _ := a.SetupInfo()
	u, err := a.Setup(tok, "admin", "old-password-1")
	if err != nil {
		t.Fatal(err)
	}
	// 登录校验完旧密码后、创建会话前，密码被修改
	afterPasswordCheck = func() {
		afterPasswordCheck = nil
		if err := a.ChangePassword(u.ID, "old-password-1", "new-password-2", ""); err != nil {
			t.Error(err)
		}
	}
	defer func() { afterPasswordCheck = nil }()
	if _, _, _, err := a.Login("admin", "old-password-1"); err == nil {
		t.Fatal("密码已修改，用旧密码的登录不应创建会话")
	}
	if _, _, _, err := a.Login("admin", "new-password-2"); err != nil {
		t.Fatalf("新密码应能登录：%v", err)
	}
}

func TestLoginLimiter(t *testing.T) {
	l := newLoginLimiter()
	now := time.Now()
	for range limitFails {
		if !l.Allowed(now, "ip:1") {
			t.Fatal("未达到次数前应允许")
		}
		l.Fail(now, "ip:1")
	}
	if l.Allowed(now, "ip:1") {
		t.Fatal("失败 5 次后应锁定")
	}
	if !l.Allowed(now.Add(limitLock+time.Second), "ip:1") {
		t.Fatal("锁定到期后应允许")
	}
}

// 修改密码会注销本人的其他全部会话（相邻的会话不会被漏掉），保留当前会话和其他用户的会话。
func TestChangePasswordDropsAllOtherSessions(t *testing.T) {
	a := newTestApp(t)
	tok, _ := a.SetupInfo()
	u, err := a.Setup(tok, "admin", "old-password-1")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := a.st.Update(func(tx *bolt.Tx) error {
		for i := range 10 {
			if err := putJSON(tx, bSessions, sha(fmt.Sprintf("tok_%d", i)), Session{UserID: u.ID, CreatedAt: now, LastSeen: now}); err != nil {
				return err
			}
		}
		return putJSON(tx, bSessions, sha("other"), Session{UserID: "someone_else", CreatedAt: now, LastSeen: now})
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.ChangePassword(u.ID, "old-password-1", "new-password-2", "tok_3"); err != nil {
		t.Fatal(err)
	}
	_ = a.st.View(func(tx *bolt.Tx) error {
		var keys []string
		_ = tx.Bucket(bSessions).ForEach(func(k, _ []byte) error { keys = append(keys, string(k)); return nil })
		want := map[string]bool{sha("tok_3"): true, sha("other"): true}
		if len(keys) != len(want) {
			t.Fatalf("应只剩当前会话和其他用户的会话，剩 %d 个", len(keys))
		}
		for _, k := range keys {
			if !want[k] {
				t.Errorf("会话 %s 不应保留", k)
			}
		}
		return nil
	})
}

// 审计记录超出上限时删除的是最早的几条（一次超出多条时也不会跳着删）。
func TestAuditKeepsLatest(t *testing.T) {
	a := newTestApp(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := a.st.Update(func(tx *bolt.Tx) error {
		// 去掉测试应用启动时已有的记录
		if err := tx.DeleteBucket(bAudit); err != nil {
			return err
		}
		b, err := tx.CreateBucket(bAudit)
		if err != nil {
			return err
		}
		for i := range MaxAudit + 5 {
			if err := b.Put(timeKey(base.Add(time.Duration(i)*time.Second), fmt.Sprintf("au_%05d", i)), []byte("{}")); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// 上限按已提交的记录数计算，所以另起一个事务写入新记录
	if err := a.st.Update(func(tx *bolt.Tx) error {
		return addAudit(tx, base.Add(time.Hour*24), "t", "test", "", "")
	}); err != nil {
		t.Fatal(err)
	}
	_ = a.st.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bAudit)
		if n := b.Stats().KeyN; n != MaxAudit {
			t.Fatalf("应保留 %d 条，剩 %d", MaxAudit, n)
		}
		k, _ := b.Cursor().First()
		if string(k[8:]) != "au_00006" {
			t.Fatalf("最早保留的应是 au_00006，得到 %s", k[8:])
		}
		return nil
	})
}

// 并发的一批登录请求在第一次失败记录之前也不能全部通过。
func TestLoginLimiterReservesInflight(t *testing.T) {
	l := newLoginLimiter()
	now := time.Now()
	for i := 0; i < limitFails; i++ {
		if !l.Begin(now, "ip:1", "user:a") {
			t.Fatalf("attempt %d rejected", i)
		}
	}
	if l.Begin(now, "ip:1", "user:a") {
		t.Fatal("burst beyond limit admitted")
	}
	for i := 0; i < limitFails; i++ {
		l.Fail(now, "ip:1", "user:a")
		l.End("ip:1", "user:a")
	}
	if l.Begin(now, "ip:1", "user:a") {
		t.Fatal("locked key admitted")
	}
}
