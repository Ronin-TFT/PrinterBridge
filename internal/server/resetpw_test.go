package server

import (
	"testing"

	bolt "go.etcd.io/bbolt"
	"golang.org/x/crypto/bcrypt"
)

func TestResetPassword(t *testing.T) {
	cfg := testConfig(t.TempDir())
	a, err := New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ResetPassword(cfg, "new-password-1"); err == nil {
		t.Fatal("服务运行时（数据库被占用）应拒绝")
	}
	tok, _ := a.SetupInfo()
	if _, err := a.Setup(tok, "admin", "0123456789ab"); err != nil {
		t.Fatal(err)
	}
	_ = a.st.Update(func(tx *bolt.Tx) error { return putJSON(tx, bSessions, "s1", Session{UserID: "x"}) })
	a.Close()

	if _, err := ResetPassword(cfg, "short"); err == nil {
		t.Fatal("太短的密码应拒绝")
	}
	name, err := ResetPassword(cfg, "new-password-1")
	if err != nil || name != "admin" {
		t.Fatalf("重设失败：%v %q", err, name)
	}
	st, err := OpenStore(cfg.Storage.DataDir + "/printerbridge.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.View(func(tx *bolt.Tx) error {
		us, _ := listJSON[User](tx, bUsers)
		if bcrypt.CompareHashAndPassword(us[0].Hash, []byte("new-password-1")) != nil {
			t.Error("新密码不生效")
		}
		if tx.Bucket(bSessions).Stats().KeyN != 0 {
			t.Error("会话应全部清除")
		}
		return nil
	})
}
