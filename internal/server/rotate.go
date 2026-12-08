package server

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// 更换主密钥（printerbridge rotate-key）。
//
// 数据库中保存一个“密钥校验值”（用主密钥加密的固定文本）。启动时用它确认密钥文件与数据库匹配。
// 更换步骤（服务必须先停止，数据库文件锁保证这一点）：
//  1. 生成新密钥，写入 <密钥文件>.new（0600，已落盘）；
//  2. 在一个写事务中用旧密钥解密、新密钥重新加密全部密文字段和校验值；
//  3. 旧密钥文件改名为 <密钥文件>.old-<时间>，<密钥文件>.new 改名为 <密钥文件>。
//
// 第 2 步提交后、第 3 步完成前中断时，数据库已经使用新密钥：启动会提示并拒绝运行，
// 再运行一次 rotate-key 会用校验值判断 .new 是否就是数据库正在使用的密钥，并完成改名。

var keyKeyCheck = []byte("key_check")

const (
	keyCheckAAD   = "meta/key_check"
	keyCheckPlain = "printerbridge-key-check"
)

// checkKey 确认 sec 与数据库匹配；数据库还没有校验值时返回 (false, nil)。
func checkKey(tx *bolt.Tx, sec *Secrets) (bool, error) {
	v := tx.Bucket(bMeta).Get(keyKeyCheck)
	if v == nil {
		return false, nil
	}
	plain, err := sec.Open(string(v), keyCheckAAD)
	if err != nil || plain != keyCheckPlain {
		return true, errors.New("主密钥与数据库不匹配")
	}
	return true, nil
}

// ensureKeyCheck 在启动时核对或写入校验值（在 init 的写事务中调用）。
func ensureKeyCheck(tx *bolt.Tx, sec *Secrets, keyFile string) error {
	has, err := checkKey(tx, sec)
	if err != nil {
		return fmt.Errorf("主密钥文件 %s 与数据库不匹配，无法解密已保存的凭据。请从备份恢复正确的密钥文件", keyFile)
	}
	if has {
		return nil
	}
	enc, err := sec.Seal(keyCheckPlain, keyCheckAAD)
	if err != nil {
		return err
	}
	return tx.Bucket(bMeta).Put(keyKeyCheck, []byte(enc))
}

func pendingKeyPath(keyFile string) string { return keyFile + ".new" }

// errPendingRotation 在启动时发现未完成的更换。
func errPendingRotation(keyFile string) error {
	return fmt.Errorf("发现 %s：上次更换主密钥没有完成。请先停止服务，再运行一次 printerbridge rotate-key 完成更换", pendingKeyPath(keyFile))
}

func readKeyFile(path string) (*Secrets, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("密钥文件 %s 格式不正确", path)
	}
	return newSecrets(key)
}

// writeKeyFile 新建密钥文件（已存在则失败），写入后落盘。
func writeKeyFile(path string, key []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(hex.EncodeToString(key) + "\n"); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// syncDir 让目录中的新建、改名落盘（断电后仍然存在）。Windows 不支持对目录调用 Sync，跳过。
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// RotateResult 说明更换的结果。
type RotateResult struct {
	Resealed  int    // 重新加密的字段数
	OldKey    string // 旧密钥的备份位置
	Completed bool   // true：本次只是完成了上次中断的更换
}

// RotateKey 更换主密钥并重新加密全部密文字段。服务必须先停止。
func RotateKey(cfg Config) (RotateResult, error) {
	var res RotateResult
	if err := cfg.Validate(); err != nil {
		return res, err
	}
	keyFile, pending := cfg.Storage.KeyFile, pendingKeyPath(cfg.Storage.KeyFile)
	dbPath := filepath.Join(cfg.Storage.DataDir, "printerbridge.db")
	if _, err := os.Stat(dbPath); err != nil {
		return res, fmt.Errorf("找不到数据库 %s", dbPath)
	}
	st, err := OpenStore(dbPath)
	if err != nil {
		return res, fmt.Errorf("无法打开数据库（服务是否仍在运行？请先停止服务）：%w", err)
	}
	defer st.Close()

	finish := func() error {
		// 备份名不能覆盖已有的旧密钥（旧的数据库备份仍需要它）
		backup := fmt.Sprintf("%s.old-%s", keyFile, time.Now().Format("20060102-150405"))
		for i := 2; ; i++ {
			if _, err := os.Lstat(backup); errors.Is(err, os.ErrNotExist) {
				break
			}
			backup = fmt.Sprintf("%s.old-%s-%d", keyFile, time.Now().Format("20060102-150405"), i)
		}
		if _, err := os.Stat(keyFile); err == nil {
			chownLike(pending, keyFile) // 包括上次中断后补完的情况
			if err := os.Rename(keyFile, backup); err != nil {
				return err
			}
			res.OldKey = backup
		}
		if err := os.Rename(pending, keyFile); err != nil {
			return err
		}
		return syncDir(filepath.Dir(keyFile))
	}

	// 上次中断：.new 已是数据库使用的密钥时只完成改名；否则丢弃它重新开始
	if newSec, err := readKeyFile(pending); err == nil {
		var match bool
		_ = st.View(func(tx *bolt.Tx) error {
			has, err := checkKey(tx, newSec)
			match = has && err == nil
			return nil
		})
		if match {
			res.Completed = true
			return res, finish()
		}
		if err := os.Remove(pending); err != nil {
			return res, err
		}
		if err := syncDir(filepath.Dir(pending)); err != nil {
			return res, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return res, err
	}

	old, err := readKeyFile(keyFile)
	if err != nil {
		return res, fmt.Errorf("读取主密钥失败：%w", err)
	}
	if err := st.View(func(tx *bolt.Tx) error { _, err := checkKey(tx, old); return err }); err != nil {
		return res, fmt.Errorf("主密钥文件 %s 与数据库不匹配，已停止", keyFile)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return res, err
	}
	next, err := newSecrets(key)
	if err != nil {
		return res, err
	}
	if err := writeKeyFile(pending, key); err != nil {
		return res, fmt.Errorf("写入新密钥失败：%w", err)
	}
	// 用 root 运行时，新密钥的属主与旧密钥相同，服务账号重启后仍能读取
	chownLike(pending, cfg.Storage.KeyFile)
	var fnErr error
	err = st.Update(func(tx *bolt.Tx) error {
		n, err := resealAll(tx, old, next)
		res.Resealed, fnErr = n, err
		return err
	})
	switch {
	case fnErr != nil:
		// 事务内出错：bbolt 已回滚，数据库仍使用旧密钥
		os.Remove(pending)
		_ = syncDir(filepath.Dir(pending))
		return res, fmt.Errorf("重新加密失败，未做任何修改：%w", fnErr)
	case err != nil:
		// 提交阶段出错：新的元数据页可能已经写入，无法确定数据库使用哪个密钥。保留两个密钥，
		// 再次运行时用校验值判断。
		return res, fmt.Errorf("写入数据库时出错，无法确定更换是否已生效。新密钥保留在 %s，旧密钥未改动；"+
			"请检查磁盘后再运行一次 rotate-key（会自动判断数据库使用哪个密钥）：%w", pending, err)
	}
	if err := finish(); err != nil {
		return res, fmt.Errorf("数据库已改用新密钥，但密钥文件改名失败（新密钥在 %s）。请再运行一次 rotate-key 完成：%w", pending, err)
	}
	return res, nil
}

// resealAll 用 next 重新加密全部密文字段（凭据、通知渠道、旧版设置）和校验值。
func resealAll(tx *bolt.Tx, old, next *Secrets) (int, error) {
	n := 0
	re := func(enc *string, aad string) error {
		if *enc == "" {
			return nil
		}
		plain, err := old.Open(*enc, aad)
		if err != nil {
			return fmt.Errorf("%s：%w", aad, err)
		}
		if *enc, err = next.Seal(plain, aad); err != nil {
			return err
		}
		n++
		return nil
	}
	creds, err := listJSON[Credential](tx, bCreds)
	if err != nil {
		return 0, err
	}
	for _, c := range creds {
		for f, enc := range c.Sealed {
			if err := re(&enc, credAAD(c.ID, f)); err != nil {
				return 0, err
			}
			c.Sealed[f] = enc
		}
		if err := putJSON(tx, bCreds, c.ID, c); err != nil {
			return 0, err
		}
	}
	chans, err := listJSON[Channel](tx, bChannels)
	if err != nil {
		return 0, err
	}
	for _, ch := range chans {
		if err := re(&ch.URLEnc, "channel/"+ch.ID+"/url"); err != nil {
			return 0, err
		}
		if err := re(&ch.SecretEn, "channel/"+ch.ID+"/secret"); err != nil {
			return 0, err
		}
		if err := putJSON(tx, bChannels, ch.ID, ch); err != nil {
			return 0, err
		}
	}
	var s Settings
	switch err := getJSON(tx, bSettings, "main", &s); {
	case err == nil:
		for _, f := range []struct {
			p   *string
			aad string
		}{{&s.CommunityEnc, "settings/community"}, {&s.V3AuthPassEnc, "settings/v3_auth_pass"}, {&s.V3PrivPassEnc, "settings/v3_priv_pass"}} {
			if err := re(f.p, f.aad); err != nil {
				return 0, err
			}
		}
		if err := putJSON(tx, bSettings, "main", s); err != nil {
			return 0, err
		}
	case !errors.Is(err, ErrNotFound):
		return 0, err
	}
	check, err := next.Seal(keyCheckPlain, keyCheckAAD)
	if err != nil {
		return 0, err
	}
	return n, tx.Bucket(bMeta).Put(keyKeyCheck, []byte(check))
}
