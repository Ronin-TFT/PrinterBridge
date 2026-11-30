package server

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Secrets 用主密钥加密保存 SNMP community、Webhook 地址等敏感配置（AES-256-GCM）。
// 主密钥单独存放在 key 文件中（权限 0600），只拿到数据库文件无法解密。
type Secrets struct {
	aead cipher.AEAD
}

// LoadOrCreateKey 读取主密钥；密钥文件不存在且数据库是新建的（fresh）时才生成新密钥。
// 已有数据却找不到密钥时报错，绝不覆盖生成，以免已保存的密钥全部无法解密。
func LoadOrCreateKey(path string, fresh bool) (*Secrets, error) {
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		key, derr := hex.DecodeString(strings.TrimSpace(string(b)))
		if derr != nil || len(key) != 32 {
			return nil, fmt.Errorf("主密钥文件 %s 格式不正确", path)
		}
		return newSecrets(key)
	case errors.Is(err, os.ErrNotExist) && fresh:
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		if err := writeKeyFile(path, key); err != nil {
			return nil, err
		}
		return newSecrets(key)
	case errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("找不到主密钥文件 %s。数据库中已有加密数据，没有原密钥无法解密；"+
			"请从备份恢复该文件，不要删除数据库", path)
	default:
		return nil, err
	}
}

func newSecrets(key []byte) (*Secrets, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Secrets{aead: aead}, nil
}

// Seal 加密 plain；aad 绑定记录和字段（如 "channel/ch_xx/url"），防止密文被挪用到别处。
// plain 为空时返回空串。
func (s *Secrets) Seal(plain, aad string) (string, error) {
	if plain == "" {
		return "", nil
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := s.aead.Seal(nonce, nonce, []byte(plain), []byte(aad))
	return "v1:" + base64.StdEncoding.EncodeToString(ct), nil
}

// Open 解密 Seal 的结果。
func (s *Secrets) Open(enc, aad string) (string, error) {
	if enc == "" {
		return "", nil
	}
	raw, ok := strings.CutPrefix(enc, "v1:")
	if !ok {
		return "", fmt.Errorf("不支持的密文格式")
	}
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil || len(b) < s.aead.NonceSize() {
		return "", fmt.Errorf("密文损坏")
	}
	n := s.aead.NonceSize()
	plain, err := s.aead.Open(nil, b[:n], b[n:], []byte(aad))
	if err != nil {
		return "", fmt.Errorf("解密失败（主密钥不匹配？）")
	}
	return string(plain), nil
}
