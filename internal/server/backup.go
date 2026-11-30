package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// 备份与恢复（printerbridge backup / backup verify / backup restore）。
//
// 备份目录包含数据库副本和 manifest.json（程序版本、数据库版本、文件大小和 SHA-256）。
// 主密钥不放进备份：密钥和数据库分开保存，拿到其中一份也解不开已保存的密码和通知地址。
// 备份和恢复都要求服务已停止，并在整个过程中持有数据目录锁（见 datalock.go），服务不会中途启动。

const (
	backupFormat   = 1
	backupDBName   = "printerbridge.db"
	backupManifest = "manifest.json"
	preUpgradeName = "pre-upgrade-"
)

// BackupFile 是备份中的一个文件。
type BackupFile struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// BackupManifest 描述一份备份。
type BackupManifest struct {
	Format     int          `json:"format"`
	AppVersion string       `json:"app_version"`
	Schema     int          `json:"schema"`
	CreatedAt  time.Time    `json:"created_at"`
	Files      []BackupFile `json:"files"`
}

// errServiceRunning：数据库正被服务使用。
var errServiceRunning = errors.New("数据库正被 printerbridge 服务使用（或正在备份、恢复）：请先停止服务（Linux：sudo systemctl stop printerbridge；Windows：printerbridge service stop -name PrinterBridge），完成后再启动")

func dbPathOf(cfg Config) string { return filepath.Join(cfg.Storage.DataDir, backupDBName) }

// lockForMaintenance 获取数据目录锁；服务正在运行时返回 errServiceRunning。
func lockForMaintenance(dbPath string) (*dataLock, error) {
	l, err := lockData(dbPath)
	if errors.Is(err, errLocked) {
		return nil, errServiceRunning
	}
	if err != nil {
		return nil, fmt.Errorf("无法锁定数据目录：%w", err)
	}
	return l, nil
}

// openReadOnly 以只读方式打开数据库文件，不做任何升级或修改。
func openReadOnly(path string) (*bolt.DB, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{ReadOnly: true, Timeout: time.Second})
	if errors.Is(err, bolt.ErrTimeout) {
		return nil, errServiceRunning
	}
	return db, err
}

func schemaOf(tx *bolt.Tx) (int, error) {
	m := tx.Bucket(bMeta)
	if m == nil {
		return 0, errors.New("不是 PrinterBridge 数据库（缺少 meta）")
	}
	v := m.Get([]byte("schema"))
	if len(v) != 1 {
		return 0, errors.New("不是 PrinterBridge 数据库（缺少数据库版本）")
	}
	return int(v[0]), nil
}

// Backup 把数据库复制到新建的目录 outDir（不能已存在），并写入 manifest.json。
func Backup(cfg Config, outDir string, now time.Time) (BackupManifest, error) {
	return backupAs(cfg, outDir, now, Version)
}

// backupAs 同 Backup，manifest 中记录的程序版本为 appVersion（使用这个数据库的程序版本）。
func backupAs(cfg Config, outDir string, now time.Time, appVersion string) (BackupManifest, error) {
	m := BackupManifest{Format: backupFormat, AppVersion: appVersion, CreatedAt: now.UTC()}
	src := dbPathOf(cfg)
	if _, err := os.Stat(src); err != nil {
		return m, fmt.Errorf("找不到数据库 %s：%w", src, err)
	}
	lock, err := lockForMaintenance(src)
	if err != nil {
		return m, err
	}
	defer lock.release()
	if err := os.MkdirAll(filepath.Dir(filepath.Clean(outDir)), 0o700); err != nil {
		return m, err
	}
	if err := os.Mkdir(outDir, 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return m, fmt.Errorf("备份目录 %s 已存在，请换一个新目录", outDir)
		}
		return m, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(outDir)
		}
	}()
	db, err := openReadOnly(src)
	if err != nil {
		return m, err
	}
	dst := filepath.Join(outDir, backupDBName)
	err = db.View(func(tx *bolt.Tx) error {
		var err error
		if m.Schema, err = schemaOf(tx); err != nil {
			return err
		}
		return tx.CopyFile(dst, 0o600)
	})
	db.Close()
	if err != nil {
		return m, fmt.Errorf("复制数据库失败：%w", err)
	}
	if err := syncFile(dst); err != nil {
		return m, err
	}
	f, err := hashFile(dst)
	if err != nil {
		return m, err
	}
	m.Files = []BackupFile{f}
	if err := writeManifest(outDir, m); err != nil {
		return m, err
	}
	ok = true
	return m, nil
}

// PreUpgradeBackup 在升级前备份并检查（包括主密钥），放在 <数据目录>/backups/pre-upgrade-<时间>，
// 只保留最近 keep 份。没有数据库（全新安装）时返回空字符串。
// fromVersion 是升级前正在使用的程序版本（记录在 manifest 中，回退时提示换回这个版本）；为空时记录当前程序的版本。
func PreUpgradeBackup(cfg Config, now time.Time, keep int, fromVersion string) (string, error) {
	if fromVersion == "" {
		fromVersion = Version
	}
	if _, err := os.Stat(dbPathOf(cfg)); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	sec, err := readKeyFile(cfg.Storage.KeyFile)
	if err != nil {
		return "", fmt.Errorf("读取主密钥 %s 失败：%w", cfg.Storage.KeyFile, err)
	}
	root := filepath.Join(cfg.Storage.DataDir, "backups")
	dir := filepath.Join(root, preUpgradeName+now.Format("20060102-150405"))
	if _, err := backupAs(cfg, dir, now, fromVersion); err != nil {
		return "", err
	}
	if _, err := VerifyBackup(dir, sec); err != nil {
		return "", fmt.Errorf("检查刚生成的备份 %s 失败：%w", dir, err)
	}
	// 只保留最近 keep 份（目录名带时间，按名字排序即按时间排序）
	ents, _ := os.ReadDir(root)
	var olds []string
	for _, e := range ents {
		if e.IsDir() && strings.HasPrefix(e.Name(), preUpgradeName) {
			olds = append(olds, e.Name())
		}
	}
	slices.Sort(olds)
	for len(olds) > keep {
		if olds[0] != filepath.Base(dir) {
			_ = os.RemoveAll(filepath.Join(root, olds[0]))
		}
		olds = olds[1:]
	}
	return dir, nil
}

func hashFile(path string) (BackupFile, error) {
	fh, err := os.Open(path)
	if err != nil {
		return BackupFile{}, err
	}
	defer fh.Close()
	h := sha256.New()
	n, err := io.Copy(h, fh)
	if err != nil {
		return BackupFile{}, err
	}
	return BackupFile{Name: filepath.Base(path), Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

func writeManifest(dir string, m BackupManifest) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, backupManifest+".tmp")
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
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
	if err := os.Rename(tmp, filepath.Join(dir, backupManifest)); err != nil {
		return err
	}
	return syncDir(dir)
}

// readManifest 读取并检查 manifest.json 本身（格式、文件名、数据库版本），返回其中数据库文件的记录。
func readManifest(dir string) (BackupManifest, BackupFile, error) {
	var m BackupManifest
	b, err := os.ReadFile(filepath.Join(dir, backupManifest))
	if err != nil {
		return m, BackupFile{}, fmt.Errorf("读取 %s 失败（不是 printerbridge backup 生成的目录？）：%w", backupManifest, err)
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, BackupFile{}, fmt.Errorf("%s 格式不正确：%w", backupManifest, err)
	}
	if m.Format != backupFormat {
		return m, BackupFile{}, fmt.Errorf("不支持的备份格式 %d", m.Format)
	}
	var dbf *BackupFile
	for i, f := range m.Files {
		if f.Name != filepath.Base(f.Name) || f.Name == "." || f.Name == ".." || strings.ContainsAny(f.Name, `/\`) {
			return m, BackupFile{}, fmt.Errorf("备份中的文件名不正确：%q", f.Name)
		}
		if f.Name == backupDBName {
			dbf = &m.Files[i]
		}
	}
	if dbf == nil {
		return m, BackupFile{}, fmt.Errorf("备份中没有 %s", backupDBName)
	}
	if m.Schema > schemaVersion {
		return m, BackupFile{}, fmt.Errorf("这份备份来自更新的版本（%s，数据库版本 %d），本程序只支持到 %d：请用 %s 或更新的版本恢复",
			m.AppVersion, m.Schema, schemaVersion, m.AppVersion)
	}
	return m, *dbf, nil
}

// VerifyReport 是检查备份的结果。
type VerifyReport struct {
	Manifest   BackupManifest
	KeyChecked bool // 已确认主密钥与备份匹配
	KeyNote    string
}

// VerifyBackup 检查备份目录：文件大小和校验和、数据库结构完整性、数据库版本是否被本程序支持；
// sec 不为 nil 时还确认主密钥与备份匹配。备份目录只读，不会被修改。
func VerifyBackup(dir string, sec *Secrets) (VerifyReport, error) {
	var r VerifyReport
	m, _, err := readManifest(dir)
	r.Manifest = m
	if err != nil {
		return r, err
	}
	for _, f := range m.Files {
		got, err := hashFile(filepath.Join(dir, f.Name))
		if err != nil {
			return r, fmt.Errorf("读取 %s 失败：%w", f.Name, err)
		}
		if got.Size != f.Size || got.SHA256 != f.SHA256 {
			return r, fmt.Errorf("%s 与备份时不一致（文件已损坏或被修改）", f.Name)
		}
	}
	err = checkDBFile(filepath.Join(dir, backupDBName), m, sec, &r)
	return r, err
}

// checkDBFile 检查一个数据库文件：结构完整、版本与 manifest 一致；sec 不为 nil 时确认主密钥匹配。
func checkDBFile(path string, m BackupManifest, sec *Secrets, r *VerifyReport) error {
	db, err := openReadOnly(path)
	if err != nil {
		return fmt.Errorf("打开备份数据库失败：%w", err)
	}
	defer db.Close()
	return db.View(func(tx *bolt.Tx) error {
		var bad error
		for err := range tx.Check() { // 读完全部结果（检查在后台协程中进行）
			if bad == nil {
				bad = err
			}
		}
		if bad != nil {
			return fmt.Errorf("数据库结构检查未通过：%w", bad)
		}
		s, err := schemaOf(tx)
		if err != nil {
			return err
		}
		if s != m.Schema {
			return fmt.Errorf("数据库版本 %d 与 manifest 记录的 %d 不一致", s, m.Schema)
		}
		if sec == nil {
			r.KeyNote = "没有检查主密钥"
			return nil
		}
		has, err := checkKey(tx, sec)
		switch {
		case err != nil:
			return errors.New("主密钥与这份备份不匹配：恢复后无法解密已保存的凭据，请找到备份时使用的主密钥文件")
		case !has:
			r.KeyNote = "备份中没有密钥校验值（数据库还没有被服务启动过），无法确认主密钥"
		default:
			r.KeyChecked = true
		}
		return nil
	})
}

// RestoreResult 说明恢复的结果。
type RestoreResult struct {
	Report   VerifyReport
	Previous string // 恢复前的数据库副本（原来没有数据库时为空）
}

// RestoreBackup 用备份替换当前数据库。步骤：
//  1. 获取数据目录锁（服务必须已停止；直到完成都不释放，服务不会中途启动）；
//  2. 把备份的数据库复制到数据目录中的临时文件，复制时计算校验和，再对这个临时文件做全部检查
//     （结构、版本、主密钥必须匹配）——安装的正是检查过的文件；
//  3. 当前数据库复制一份为 printerbridge.db.before-restore-<时间>（不改名，数据库路径始终存在）；
//  4. 临时文件改名覆盖当前数据库（原子替换：中途断电时，要么是原来的数据库，要么是恢复后的）。
func RestoreBackup(cfg Config, dir string, now time.Time) (RestoreResult, error) {
	var res RestoreResult
	if err := os.MkdirAll(cfg.Storage.DataDir, 0o700); err != nil {
		return res, err
	}
	live := dbPathOf(cfg)
	// 先拿锁，再读主密钥：rotate-key 也要拿同一把锁，读到的密钥在恢复完成前不会变
	lock, err := lockForMaintenance(live)
	if err != nil {
		return res, err
	}
	defer lock.release()
	if _, err := os.Stat(pendingKeyPath(cfg.Storage.KeyFile)); err == nil {
		return res, errPendingRotation(cfg.Storage.KeyFile)
	}
	sec, err := readKeyFile(cfg.Storage.KeyFile)
	if err != nil {
		return res, fmt.Errorf("读取主密钥 %s 失败（请先恢复备份时使用的主密钥文件）：%w", cfg.Storage.KeyFile, err)
	}
	m, dbf, err := readManifest(dir)
	res.Report.Manifest = m
	if err != nil {
		return res, err
	}

	staged, err := stageCopy(filepath.Join(dir, backupDBName), cfg.Storage.DataDir, dbf)
	if err != nil {
		return res, err
	}
	installed := false
	defer func() {
		if !installed {
			_ = os.Remove(staged)
		}
	}()
	if err := checkDBFile(staged, m, sec, &res.Report); err != nil {
		return res, err
	}

	_, statErr := os.Stat(live)
	switch {
	case statErr == nil:
		prev, err := copyToNew(live, fmt.Sprintf("%s.before-restore-%s", live, now.Format("20060102-150405")))
		if err != nil {
			return res, fmt.Errorf("保留当前数据库失败：%w", err)
		}
		res.Previous = prev
		chownLike(res.Previous, live)
		chownLike(staged, live) // 用 root 恢复时保持原来的属主，服务账号才能打开
	case errors.Is(statErr, os.ErrNotExist):
		chownLike(staged, cfg.Storage.DataDir)
	default:
		return res, statErr
	}
	if err := os.Rename(staged, live); err != nil {
		return res, fmt.Errorf("替换数据库失败（当前数据库没有改动）：%w", err)
	}
	installed = true
	return res, syncDir(cfg.Storage.DataDir)
}

// stageCopy 把 src 复制到 dir 中新建的临时文件（0600），复制时计算校验和并与 want 比对。
func stageCopy(src, dir string, want BackupFile) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", fmt.Errorf("读取备份失败：%w", err)
	}
	defer in.Close()
	out, err := os.CreateTemp(dir, backupDBName+".restore-*")
	if err != nil {
		return "", err
	}
	name := out.Name()
	fail := func(err error) (string, error) {
		out.Close()
		_ = os.Remove(name)
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if err != nil {
		return fail(fmt.Errorf("复制备份失败：%w", err))
	}
	if n != want.Size || hex.EncodeToString(h.Sum(nil)) != want.SHA256 {
		return fail(fmt.Errorf("%s 与备份时不一致（文件已损坏或被修改）", backupDBName))
	}
	if err := out.Sync(); err != nil {
		return fail(err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// copyToNew 把 src 复制到一个新文件（0600）：base 已存在时依次尝试 base-2、base-3……，不会覆盖或删除已有文件。
// 复制失败时只删除本次新建的文件。返回实际的文件名。
func copyToNew(src, base string) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", err
	}
	defer in.Close()
	var out *os.File
	name := base
	for i := 2; ; i++ {
		out, err = os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrExist) || i > 100 {
			return "", err
		}
		name = fmt.Sprintf("%s-%d", base, i)
	}
	fail := func(err error) (string, error) {
		out.Close()
		_ = os.Remove(name)
		return "", err
	}
	if _, err := io.Copy(out, in); err != nil {
		return fail(err)
	}
	if err := out.Sync(); err != nil {
		return fail(err)
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

// ReadKeyFile 读取主密钥文件（备份检查用）。
func ReadKeyFile(path string) (*Secrets, error) { return readKeyFile(path) }
