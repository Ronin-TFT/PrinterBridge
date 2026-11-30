package server

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	bolt "go.etcd.io/bbolt"
	"golang.org/x/crypto/bcrypt"
)

// ResetPassword 在服务停止时重设管理员密码（忘记密码时使用），并让所有已登录的会话失效。
// 需要能读写数据目录（即服务器上的管理员权限），返回被重设的用户名。
func ResetPassword(cfg Config, password string) (string, error) {
	if err := cfg.Validate(); err != nil {
		return "", err
	}
	if err := checkPassword(password); err != nil {
		return "", err
	}
	dbPath := filepath.Join(cfg.Storage.DataDir, "printerbridge.db")
	if _, err := os.Stat(dbPath); err != nil {
		return "", fmt.Errorf("找不到数据库 %s", dbPath)
	}
	st, err := OpenStore(dbPath)
	if err != nil {
		return "", fmt.Errorf("无法打开数据库（服务是否仍在运行？请先停止服务）：%w", err)
	}
	defer st.Close()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return "", err
	}
	var name string
	err = st.Update(func(tx *bolt.Tx) error {
		users, err := listJSON[User](tx, bUsers)
		if err != nil {
			return err
		}
		if len(users) == 0 {
			return errors.New("还没有创建管理员，请用浏览器打开网页完成首次设置")
		}
		u := users[0] // 目前只有一个管理员
		u.Hash, name = hash, u.Username
		if err := putJSON(tx, bUsers, u.ID, u); err != nil {
			return err
		}
		if err := tx.DeleteBucket(bSessions); err != nil {
			return err
		}
		if _, err := tx.CreateBucket(bSessions); err != nil {
			return err
		}
		return addAudit(tx, time.Now(), "本机命令行", "user.reset_password", u.ID, "重设管理员 "+u.Username+" 的密码")
	})
	return name, err
}
