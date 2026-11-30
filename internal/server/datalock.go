package server

import (
	"errors"
	"os"
	"path/filepath"
)

// 数据目录锁：服务（以及 reset-password、rotate-key）打开数据库前先锁住 <数据库>.lock，
// 备份和恢复也要先拿到这把锁。锁与数据库文件本身无关，数据库损坏时也能用它确认服务已停止；
// 恢复期间一直持有，服务不会在替换数据库的过程中启动。进程退出时操作系统自动释放。

var errLocked = errors.New("数据目录已被锁定")

type dataLock struct{ f *os.File }

func lockPath(dbPath string) string { return dbPath + ".lock" }

// lockData 以不等待的方式获取锁；已被其他进程持有时返回 errLocked。
func lockData(dbPath string) (*dataLock, error) {
	p := lockPath(dbPath)
	_, statErr := os.Stat(p)
	f, err := os.OpenFile(p, os.O_RDONLY|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	if errors.Is(statErr, os.ErrNotExist) {
		chownLike(p, filepath.Dir(p)) // root 创建时交给数据目录的属主，服务账号以后才能打开
	}
	if err := lockFile(f); err != nil {
		f.Close()
		return nil, err
	}
	return &dataLock{f: f}, nil
}

func (l *dataLock) release() {
	if l != nil && l.f != nil {
		_ = unlockFile(l.f)
		_ = l.f.Close()
		l.f = nil
	}
}
