package server

import (
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func putMarker(t *testing.T, a *App, v string) {
	t.Helper()
	if err := a.st.Update(func(tx *bolt.Tx) error { return tx.Bucket(bMeta).Put([]byte("test_marker"), []byte(v)) }); err != nil {
		t.Fatal(err)
	}
}

func readMarker(t *testing.T, cfg Config) string {
	t.Helper()
	db, err := openReadOnly(dbPathOf(cfg))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v string
	_ = db.View(func(tx *bolt.Tx) error { v = string(tx.Bucket(bMeta).Get([]byte("test_marker"))); return nil })
	return v
}

// 备份 → 检查 → 修改 → 恢复：服务运行时拒绝；备份被改动、主密钥不对时检查不通过；恢复后数据回到备份时的状态。
func TestBackupVerifyRestore(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(filepath.Join(dir, "data"))
	a, err := New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	putMarker(t, a, "before")
	out := filepath.Join(dir, "backups", "b1")
	if _, err := Backup(cfg, out, time.Now()); err != errServiceRunning {
		t.Fatalf("服务运行时应拒绝备份：%v", err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatal("失败的备份不应留下目录")
	}
	a.Close()

	m, err := Backup(cfg, out, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if m.Schema != schemaVersion || len(m.Files) != 1 || m.Files[0].SHA256 == "" {
		t.Fatalf("manifest 不对：%+v", m)
	}
	if _, err := Backup(cfg, out, time.Now()); err == nil || !strings.Contains(err.Error(), "已存在") {
		t.Fatalf("不应覆盖已有的备份目录：%v", err)
	}
	sec, err := readKeyFile(cfg.Storage.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	r, err := VerifyBackup(out, sec)
	if err != nil || !r.KeyChecked {
		t.Fatalf("备份检查应通过并确认主密钥：%+v %v", r, err)
	}
	wrong, _ := newSecrets(make([]byte, 32))
	if _, err := VerifyBackup(out, wrong); err == nil || !strings.Contains(err.Error(), "主密钥") {
		t.Fatalf("主密钥不对时应失败：%v", err)
	}

	// 改动备份中的一个字节
	bad := filepath.Join(dir, "bad")
	if err := os.CopyFS(bad, os.DirFS(out)); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(filepath.Join(bad, backupDBName), os.O_RDWR, 0)
	_, _ = f.WriteAt([]byte{0xFF}, 5000)
	f.Close()
	if _, err := VerifyBackup(bad, nil); err == nil || !strings.Contains(err.Error(), "不一致") {
		t.Fatalf("被改动的备份应检查不通过：%v", err)
	}

	// 修改当前数据，然后恢复
	a, err = New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	putMarker(t, a, "after")
	if _, err := RestoreBackup(cfg, out, time.Now()); err != errServiceRunning {
		t.Fatalf("服务运行时应拒绝恢复：%v", err)
	}
	a.Close()
	res, err := RestoreBackup(cfg, out, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got := readMarker(t, cfg); got != "before" {
		t.Fatalf("恢复后应是备份时的数据，得到 %q", got)
	}
	if _, err := os.Stat(res.Previous); err != nil {
		t.Fatalf("恢复前的数据库应保留：%v", err)
	}
	// 恢复的数据库能正常打开
	a, err = New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()})
	if err != nil {
		t.Fatalf("恢复后应能启动：%v", err)
	}
	a.Close()
}

// 来自更新版本的备份：检查时拒绝。
func TestVerifyBackupNewerSchema(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(filepath.Join(dir, "data"))
	a, err := New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	out := filepath.Join(dir, "b")
	m, err := Backup(cfg, out, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	m.Schema = schemaVersion + 1
	_ = os.Remove(filepath.Join(out, backupManifest))
	if err := writeManifest(out, m); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyBackup(out, nil); err == nil || !strings.Contains(err.Error(), "更新的版本") {
		t.Fatalf("应拒绝更新版本的备份：%v", err)
	}
}

// WaitReady：HTTP 下等到就绪；HTTPS 下只接受配置中的证书。
func TestWaitReady(t *testing.T) {
	a := newTestApp(t)
	a.met.beat("scheduler")
	a.met.beat("dispatcher")
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	cfg := a.cfg
	cfg.Server.Listen = srv.Listener.Addr().String()
	if v, err := WaitReady(t.Context(), cfg, 3*time.Second); err != nil || v != Version {
		t.Fatalf("应就绪：%q %v", v, err)
	}

	tsrv := httptest.NewTLSServer(a.Handler())
	defer tsrv.Close()
	dir := t.TempDir()
	certFile := filepath.Join(dir, "cert.pem")
	_ = os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tsrv.Certificate().Raw}), 0o600)
	cfg.Server.Listen = tsrv.Listener.Addr().String()
	cfg.Server.TLSCert, cfg.Server.TLSKey = certFile, filepath.Join(dir, "key.pem")
	if v, err := WaitReady(t.Context(), cfg, 3*time.Second); err != nil || v != Version {
		t.Fatalf("证书一致时应就绪：%q %v", v, err)
	}
	// 配置里换成另一张证书（httptest 的服务器都用同一张内置证书，所以另外生成）
	_ = os.Remove(certFile)
	if _, err := GenerateSelfSigned(certFile, filepath.Join(dir, "other-key.pem"), []string{"127.0.0.1"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := WaitReady(t.Context(), cfg, time.Second); err == nil {
		t.Fatal("证书不一致时不应通过")
	}
}

// 当前数据库已损坏时也能恢复；恢复持有数据目录锁期间服务无法启动。
func TestRestoreOverDamagedDatabase(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(filepath.Join(dir, "data"))
	a, err := New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	putMarker(t, a, "good")
	a.Close()
	out := filepath.Join(dir, "b")
	if _, err := Backup(cfg, out, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dbPathOf(cfg), []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()}); err == nil {
		t.Fatal("损坏的数据库不应能打开")
	}
	// 持有锁时服务无法启动
	l, err := lockForMaintenance(dbPathOf(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()}); err == nil || !strings.Contains(err.Error(), "正被") {
		t.Fatalf("备份或恢复期间服务不应启动：%v", err)
	}
	if _, err := RestoreBackup(cfg, out, time.Now()); err != errServiceRunning {
		t.Fatalf("锁被占用时应拒绝恢复：%v", err)
	}
	l.release()
	res, err := RestoreBackup(cfg, out, time.Now())
	if err != nil {
		t.Fatalf("应能恢复到损坏的数据库上：%v", err)
	}
	if b, _ := os.ReadFile(res.Previous); string(b) != "not a database" {
		t.Fatal("恢复前的（损坏的）数据库应原样保留")
	}
	if got := readMarker(t, cfg); got != "good" {
		t.Fatalf("恢复后的数据不对：%q", got)
	}
	if left, _ := filepath.Glob(filepath.Join(cfg.Storage.DataDir, "*.restore-*")); len(left) != 0 {
		t.Fatalf("不应留下临时文件：%v", left)
	}
}

// 恢复时校验的是复制到数据目录的那份文件：备份在检查之后被改动也会被发现，当前数据库不变。
func TestRestoreRejectsTamperedBackup(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(filepath.Join(dir, "data"))
	a, err := New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	putMarker(t, a, "live")
	a.Close()
	out := filepath.Join(dir, "b")
	if _, err := Backup(cfg, out, time.Now()); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(filepath.Join(out, backupDBName), os.O_RDWR, 0)
	_, _ = f.WriteAt([]byte{0xFF}, 5000)
	f.Close()
	if _, err := RestoreBackup(cfg, out, time.Now()); err == nil || !strings.Contains(err.Error(), "不一致") {
		t.Fatalf("被改动的备份不应恢复：%v", err)
	}
	if got := readMarker(t, cfg); got != "live" {
		t.Fatalf("当前数据库不应改变：%q", got)
	}
	if left, _ := filepath.Glob(filepath.Join(cfg.Storage.DataDir, "*.restore-*")); len(left) != 0 {
		t.Fatalf("不应留下临时文件：%v", left)
	}
}

// 升级前备份：没有数据库时跳过；只保留最近几份。
func TestPreUpgradeBackup(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(filepath.Join(dir, "data"))
	if d, err := PreUpgradeBackup(cfg, time.Now(), 2, ""); err != nil || d != "" {
		t.Fatalf("没有数据库时应跳过：%q %v", d, err)
	}
	a, err := New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	t0 := time.Date(2026, 11, 27, 10, 0, 0, 0, time.Local)
	var last string
	for i := range 4 {
		d, err := PreUpgradeBackup(cfg, t0.Add(time.Duration(i)*time.Minute), 2, "v0.9.0")
		if err != nil {
			t.Fatal(err)
		}
		last = d
	}
	ents, _ := os.ReadDir(filepath.Join(cfg.Storage.DataDir, "backups"))
	if len(ents) != 2 || ents[1].Name() != filepath.Base(last) {
		t.Fatalf("应只保留最近 2 份：%v", ents)
	}
	if m, _, err := readManifest(last); err != nil || m.AppVersion != "v0.9.0" {
		t.Fatalf("备份应记录升级前的版本：%+v %v", m, err)
	}
}

// 同一秒内恢复两次：第二次不会覆盖或删除第一次保留的副本。
func TestRestoreKeepsEachPreviousCopy(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(filepath.Join(dir, "data"))
	a, err := New(cfg, Options{Device: &fakeDevice{}, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	out := filepath.Join(dir, "b")
	if _, err := Backup(cfg, out, time.Now()); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r1, err := RestoreBackup(cfg, out, now)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := RestoreBackup(cfg, out, now)
	if err != nil {
		t.Fatal(err)
	}
	if r1.Previous == r2.Previous {
		t.Fatalf("两次恢复的副本不应同名：%s", r1.Previous)
	}
	for _, p := range []string{r1.Previous, r2.Previous} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("副本 %s 应保留：%v", p, err)
		}
	}
}
