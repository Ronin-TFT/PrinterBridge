package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/discovery"
	"github.com/Ronin-TFT/PrinterBridge/internal/netpolicy"
	"github.com/Ronin-TFT/PrinterBridge/internal/profile"
)

// App 是 serve 进程的全部状态。
type App struct {
	cfg Config
	st  *Store
	sec *Secrets
	dev DeviceIO
	reg *profile.Registry
	log *slog.Logger
	now func() time.Time

	// 网络任务分两条通道（见 jobs.go）：main 依次执行扫描和全部轮询，express 执行指定打印机的轮询。
	mu      sync.Mutex
	main    jobLane
	express jobLane
	notify  chan struct{} // 有新通知待发送
	devMu   sync.Mutex
	devBusy map[string]chan struct{} // 正在读取的打印机 ID（两条通道不会同时读取同一台）

	setupMu    sync.Mutex
	setupToken string
	setupPath  string

	// policyOverride 仅供测试替换目标地址策略
	policyOverride *netpolicy.Policy
	authTr         authTransports // 发送凭据用的传输层（信任设置变化时停用）
	gate           authGate       // 凭据使用的闸门：失败锁定、策略修改时取消进行中的请求
	lastExpiry     time.Time      // 上次检查过期读数的时间（只在计划任务协程中使用）

	logins    *loginLimiter
	hashSem   chan struct{} // 限制同时计算的密码哈希数，防止登录请求耗尽 CPU
	exports   chan struct{} // 限制令牌同时进行的历史导出数，防止反复导出耗尽内存和 CPU
	exportsBy sync.Map      // 正在导出的用户或令牌（每个同时只能一个）
	webhook   *http.Client
	imMu      sync.Mutex
	maint     maintState           // 最近一次清理的结果
	imLast    map[string]time.Time // 每个群机器人上次发送的时间（发件箱和“发送测试”共用，受 imMu 保护）

	agentLim *rateLimiter // 客户端接口限流
	serverFP string       // HTTPS 证书公钥指纹（sha256:…），客户端注册时可用来固定服务器
	certEnd  time.Time    // HTTPS 证书到期时间
	met      *metrics     // 运行指标和后台循环心跳
}

type runningJob struct {
	mu     sync.Mutex
	job    Job
	cancel context.CancelFunc
	class  string   // jobClass(job)，创建后不变（不用加锁即可读取）
	reach  jobReach // 会读取哪些地址（判断两条通道能否同时运行），创建后不变
}

// jobLane 是一条任务通道：排队的任务依次执行。
type jobLane struct {
	name    string
	queue   []string // 排队中的任务 ID
	running *runningJob
	wake    chan struct{} // 有新任务，或另一条通道的任务结束
}

// Options 用于测试时替换依赖。
type Options struct {
	Device   DeviceIO
	Logger   *slog.Logger
	Now      func() time.Time
	Profiles *profile.Registry
}

// New 打开数据库、加载密钥并初始化默认数据。
func New(cfg Config, o Options) (*App, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.Storage.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("无法创建数据目录：%w", err)
	}
	a := &App{
		cfg: cfg, dev: o.Device, log: o.Logger, now: o.Now, reg: o.Profiles,
		main:    jobLane{name: "main", wake: make(chan struct{}, 1)},
		express: jobLane{name: "express", wake: make(chan struct{}, 1)},
		notify:  make(chan struct{}, 1), devBusy: map[string]chan struct{}{},
		logins: newLoginLimiter(), hashSem: make(chan struct{}, 2), exports: make(chan struct{}, 4),
		webhook: newWebhookClient(nil), agentLim: newRateLimiter(), met: newMetrics(),
	}
	if a.dev == nil {
		a.dev = LiveDeviceIO{}
	}
	if cfg.TLS() {
		if fp, err := certFingerprint(cfg.Server.TLSCert, cfg.Server.TLSKey); err == nil {
			a.serverFP = fp
		}
	}
	if a.log == nil {
		a.log = slog.Default()
	}
	if cfg.TLS() {
		if ci, err := ReadCertInfo(cfg.Server.TLSCert); err == nil {
			a.certEnd = ci.NotAfter
			if left := time.Until(ci.NotAfter); left < 30*24*time.Hour {
				a.log.Warn("HTTPS 证书即将到期或已过期，请运行 printerbridge cert renew 续期（续期不影响已注册的客户端）",
					"expires", ci.NotAfter.Format(time.DateOnly))
			}
		}
	}
	if a.now == nil {
		a.now = time.Now
	}
	if a.reg == nil {
		r, err := profile.Load(cfg.ProfilesDir)
		if err != nil {
			return nil, fmt.Errorf("加载品牌规则失败：%w", err)
		}
		a.reg = r
	}
	st, err := OpenStore(filepath.Join(cfg.Storage.DataDir, "printerbridge.db"))
	if err != nil {
		return nil, err
	}
	a.st = st
	st.onUpdate = a.met.observeUpdate
	if err := a.init(); err != nil {
		st.Close()
		return nil, err
	}
	return a, nil
}

// init 加载主密钥、写入默认设置和规则、把上次未完成的任务标记为中断、准备首次设置令牌。
func (a *App) init() error {
	var keyRecorded bool
	_ = a.st.View(func(tx *bolt.Tx) error {
		keyRecorded = tx.Bucket(bMeta).Get([]byte("key_created")) != nil
		return nil
	})
	if _, err := os.Stat(pendingKeyPath(a.cfg.Storage.KeyFile)); err == nil {
		return errPendingRotation(a.cfg.Storage.KeyFile)
	}
	sec, err := LoadOrCreateKey(a.cfg.Storage.KeyFile, !keyRecorded)
	if err != nil {
		return err
	}
	a.sec = sec
	warnDataDirACL(a.log, a.cfg.Storage.DataDir, a.cfg.Storage.KeyFile)
	for _, f := range []string{a.cfg.Storage.KeyFile, a.cfg.Server.TLSKey} {
		if p := keyFileProblem(f); p != "" {
			a.log.Warn("密钥文件权限过宽：" + p)
		}
	}
	now := a.now()
	var hasUsers bool
	err = a.st.Update(func(tx *bolt.Tx) error {
		if err := tx.Bucket(bMeta).Put([]byte("key_created"), []byte("1")); err != nil {
			return err
		}
		if err := ensureKeyCheck(tx, a.sec, a.cfg.Storage.KeyFile); err != nil {
			return err
		}
		var s Settings
		if err := getJSON(tx, bSettings, "main", &s); errors.Is(err, ErrNotFound) {
			s = Settings{SNMPVersion: "2c", PollEvery: Duration(15 * time.Minute), RetentionDays: 30,
				NextPollAt: now.Add(30 * time.Second)}
			if s.CommunityEnc, err = a.sec.Seal("public", "settings/community"); err != nil {
				return err
			}
			if err := putJSON(tx, bSettings, "main", s); err != nil {
				return err
			}
			for _, r := range DefaultRules() {
				if err := putJSON(tx, bRules, r.ID, r); err != nil {
					return err
				}
			}
		} else if err != nil {
			return err
		}
		if err := migrateFaultRule(tx, now); err != nil {
			return fmt.Errorf("添加设备故障规则失败：%w", err)
		}
		if err := a.migrateCredentials(tx, now); err != nil {
			return fmt.Errorf("迁移 SNMP 设置到凭据失败：%w", err)
		}
		jobs, err := listJSON[Job](tx, bJobs)
		if err != nil {
			return err
		}
		for _, j := range jobs {
			if j.State == JobQueued || j.State == JobRunning {
				j.State, j.FinishedAt, j.Message = JobInterrupted, now, "服务重启，任务中断"
				if err := saveJob(tx, j); err != nil {
					return err
				}
			}
		}
		k, _ := tx.Bucket(bUsers).Cursor().First()
		hasUsers = k != nil
		return nil
	})
	if err != nil {
		return err
	}
	if !hasUsers {
		return a.prepareSetup()
	}
	_ = os.Remove(filepath.Join(a.cfg.Storage.DataDir, "setup-token.txt"))
	return nil
}

// prepareSetup 生成首次设置令牌，写入仅本人可读的文件。没有令牌无法创建管理员，
// 避免服务一启动就被局域网里的其他人抢先设置。
func (a *App) prepareSetup() error {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	tok := hex.EncodeToString(b)
	p := filepath.Join(a.cfg.Storage.DataDir, "setup-token.txt")
	if err := os.WriteFile(p, []byte(tok+"\n"), 0o600); err != nil {
		return err
	}
	a.setupMu.Lock()
	a.setupToken, a.setupPath = tok, p
	a.setupMu.Unlock()
	return nil
}

// SetupInfo 返回首次设置令牌及其文件路径（已设置过管理员时为空）。
func (a *App) SetupInfo() (token, path string) {
	a.setupMu.Lock()
	defer a.setupMu.Unlock()
	return a.setupToken, a.setupPath
}

// Close 关闭数据库。
func (a *App) Close() error { return a.st.Close() }

// Run 启动后台任务和 HTTP 服务，直到 ctx 取消。
func (a *App) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	ln, err := net.Listen("tcp", a.cfg.Server.Listen)
	if err != nil {
		return fmt.Errorf("无法监听 %s：%w", a.cfg.Server.Listen, err)
	}
	srv := &http.Server{
		Handler:           a.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}

	var wg sync.WaitGroup
	for _, fn := range []func(context.Context){a.runScheduler, a.runJobs, a.runDispatcher, a.runMaintenance} {
		wg.Add(1)
		go func(fn func(context.Context)) {
			defer wg.Done()
			fn(ctx)
		}(fn)
	}

	errc := make(chan error, 1)
	go func() {
		if a.cfg.TLS() {
			errc <- srv.ServeTLS(ln, a.cfg.Server.TLSCert, a.cfg.Server.TLSKey)
		} else {
			errc <- srv.Serve(ln)
		}
	}()
	a.log.Info("PrinterBridge 已启动", "address", a.URL())
	if a.serverFP != "" {
		a.log.Info("HTTPS 证书指纹（注册客户端时可用 -server-fingerprint 固定）", "fingerprint", a.serverFP)
	}

	select {
	case <-ctx.Done():
	case err = <-errc:
		cancel()
	}
	shutCtx, done := context.WithTimeout(context.Background(), 10*time.Second)
	defer done()
	_ = srv.Shutdown(shutCtx)
	a.cancelRunning()
	wg.Wait()
	ipp.CloseIdleConnections()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

// URL 返回界面地址。
func (a *App) URL() string { return localURL(a.cfg) }

// localURL 返回本机访问服务的地址（监听所有地址时用 127.0.0.1）。
func localURL(cfg Config) string {
	scheme := "http"
	if cfg.TLS() {
		scheme = "https"
	}
	host, port, _ := net.SplitHostPort(cfg.Server.Listen)
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

// settings 读取当前设置。
func (a *App) settings() (Settings, error) {
	var s Settings
	err := a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bSettings, "main", &s) })
	return s, err
}

// netPolicy 返回 IPP 等 HTTP 请求的目标地址策略：默认私有网段，加上配置的网段和所有扫描网段。
func (a *App) netPolicy() *netpolicy.Policy {
	if a.policyOverride != nil {
		return a.policyOverride
	}
	p := &netpolicy.Policy{}
	for _, n := range a.cfg.Network.AllowedNetworks {
		if pr, err := netip.ParsePrefix(strings.TrimSpace(n)); err == nil {
			p.Allowed = append(p.Allowed, pr.Masked())
		}
	}
	_ = a.st.View(func(tx *bolt.Tx) error {
		ts, _ := listJSON[ScanTarget](tx, bTargets)
		for _, t := range ts {
			if ps, err := discovery.ParsePrefixes(t.CIDRs); err == nil {
				p.Allowed = append(p.Allowed, ps...)
			}
		}
		return nil
	})
	return p
}

// collectOptions 构造采集参数。SNMP 凭据不在这里：每次使用时经过凭据绑定与认证闸门（snmpHook）。
func (a *App) collectOptions(s Settings) (collector.Options, error) {
	o := collector.DefaultOptions()
	o.Profiles = a.reg
	o.DeviceTimeout = a.cfg.Limits.DeviceTimeout.D()
	o.SNMP.Community = ""
	o.SNMP.Port, o.IPPPort = a.cfg.SNMPPort, a.cfg.IPPPort
	o.Policy = a.netPolicy()
	return o, nil
}
