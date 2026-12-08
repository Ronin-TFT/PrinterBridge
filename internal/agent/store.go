package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// 状态目录中的文件
const (
	configFile = "agent.json" // 服务器地址、客户端 ID、服务器证书指纹（不含密钥）
	keyFile    = "agent.key"  // 客户端密钥：只允许服务账号读取
	stateFile  = "state.json" // 序号状态
)

// Config 是注册后保存的客户端配置。
type Config struct {
	Server            string `json:"server"` // https://主机:端口
	AgentID           string `json:"agent_id"`
	ServerFingerprint string `json:"server_fingerprint,omitempty"` // sha256:十六进制；为空时按系统根证书校验
	IntervalS         int    `json:"interval_s,omitempty"`
}

// DefaultStateDir 返回默认的状态目录。
func DefaultStateDir() string {
	switch runtime.GOOS {
	case "windows":
		if pd := os.Getenv("ProgramData"); pd != "" {
			return filepath.Join(pd, "PrinterBridge", "agent")
		}
		return `C:\ProgramData\PrinterBridge\agent`
	case "linux":
		return "/var/lib/printerbridge-agent"
	}
	if d, err := os.UserConfigDir(); err == nil {
		return filepath.Join(d, "PrinterBridge-agent")
	}
	return "printerbridge-agent"
}

// Store 读写状态目录。
type Store struct {
	Dir string
}

// ErrNotEnrolled 表示还没有注册。
var ErrNotEnrolled = errors.New("还没有注册，请先运行 printerbridge agent enroll")

// writeAtomic 原子写入文件：先写临时文件并 fsync，再改名，最后 fsync 目录（Windows 除外）。
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // 改名成功后删除不存在的文件，忽略错误
	if err := f.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		if d, err := os.Open(dir); err == nil {
			err = d.Sync()
			d.Close()
			if err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) path(name string) string { return filepath.Join(s.Dir, name) }

// Init 创建状态目录（仅本人可访问）。
func (s *Store) Init() error {
	// 已经存在的目录必须属于当前账号：不改动别人的目录（如误把 -state-dir 写成 /etc 时用 root 运行）
	if fi, err := os.Stat(s.Dir); err == nil {
		if !fi.IsDir() {
			return fmt.Errorf("状态目录 %s 不是文件夹", s.Dir)
		}
		if err := checkDirOwner(s.Dir, fi); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return fmt.Errorf("无法创建状态目录 %s：%w", s.Dir, err)
	}
	if err := protectDir(s.Dir); err != nil {
		return fmt.Errorf("设置状态目录 %s 的权限失败：%w", s.Dir, err)
	}
	return nil
}

// SaveEnrollment 保存注册结果：密钥单独写入只允许服务账号读取的文件；同时重置序号状态
// （重新注册得到新的客户端 ID 和新的序号空间）。
func (s *Store) SaveEnrollment(c Config, key string) error {
	if err := s.Init(); err != nil {
		return err
	}
	kp := s.path(keyFile)
	if err := writeAtomic(kp, []byte(key+"\n")); err != nil {
		return fmt.Errorf("保存密钥失败：%w", err)
	}
	if err := protectKey(kp); err != nil {
		os.Remove(kp)
		return fmt.Errorf("设置密钥文件权限失败：%w", err)
	}
	if err := s.SaveState(&State{AgentID: c.AgentID, NextSeq: 1}); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return writeAtomic(s.path(configFile), b)
}

// LoadConfig 读取客户端配置。
func (s *Store) LoadConfig() (Config, error) {
	var c Config
	b, err := os.ReadFile(s.path(configFile))
	if errors.Is(err, os.ErrNotExist) {
		return c, ErrNotEnrolled
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s 损坏：%w", configFile, err)
	}
	if c.AgentID == "" || c.Server == "" {
		return c, ErrNotEnrolled
	}
	return c, nil
}

// LoadKey 读取客户端密钥，并先检查文件权限（只允许服务账号读取）。
func (s *Store) LoadKey() (string, error) {
	kp := s.path(keyFile)
	if err := checkKey(kp); err != nil {
		return "", err
	}
	b, err := os.ReadFile(kp)
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrNotEnrolled
	}
	if err != nil {
		return "", err
	}
	k := strings.TrimSpace(string(b))
	if k == "" {
		return "", ErrNotEnrolled
	}
	return k, nil
}

// LoadState 读取序号状态。
func (s *Store) LoadState(agentID string) (*State, error) {
	b, err := os.ReadFile(s.path(stateFile))
	if errors.Is(err, os.ErrNotExist) {
		// 状态丢失：从 1 开始；启动时按服务器的 last_seq 对账，用空缺补上
		return &State{AgentID: agentID, NextSeq: 1}, nil
	}
	if err != nil {
		return nil, err
	}
	var st State
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("%s 损坏：%w（可删除该文件，客户端会按服务器的记录重新对齐序号）", stateFile, err)
	}
	if st.AgentID != agentID {
		// 属于以前的注册：序号空间不同，丢弃
		return &State{AgentID: agentID, NextSeq: 1}, nil
	}
	if st.NextSeq == 0 {
		st.NextSeq = 1
	}
	return &st, nil
}

// SaveState 写入序号状态（原子写入并 fsync）。
func (s *Store) SaveState(st *State) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return writeAtomic(s.path(stateFile), b)
}
