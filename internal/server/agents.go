package server

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/agentproto"
)

// 第 4 阶段：主机客户端
var (
	bAgents    = []byte("agents")        // 客户端 ID → Agent
	bEnroll    = []byte("agent_enroll")  // 注册码的 SHA-256 → EnrollCode
	bAgentSeq  = []byte("agent_seq")     // 客户端 ID + "\x00" + 起始序号（大端）→ seqRecord
	bNonces    = []byte("agent_nonces")  // nonce 的 SHA-256 → nonceRecord
	bAgentHist = []byte("agent_history") // 客户端 ID + "\x00" + 原序号（大端）→ 接收时间（补传去重）
)

// 注册码与客户端的限制
const (
	EnrollCodeTTL    = 15 * time.Minute
	maxEnrollCodes   = 20
	seqRetention     = 7 * 24 * time.Hour // 序号记录（去重用）保留时间
	histDedupWindow  = 2 * time.Hour      // 补传去重记录保留时间（超过 1 小时的补传本来就会丢弃）
	agentSeenEvery   = time.Minute        // 最近联系时间的更新间隔
	agentStaleFactor = 3                  // 超过 3 × 上报间隔没有新鲜数据：视为无法连接
)

// Agent 是一个已注册的主机客户端。密钥只保存 SHA-256。
type Agent struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Hostname     string    `json:"hostname,omitempty"`
	OS           string    `json:"os,omitempty"`
	Version      string    `json:"version,omitempty"`
	KeyHash      []byte    `json:"key_hash"`
	CreatedAt    time.Time `json:"created_at"`
	CreatedBy    string    `json:"created_by,omitempty"`
	LastSeenAt   time.Time `json:"last_seen_at,omitzero"`
	LastReportAt time.Time `json:"last_report_at,omitzero"`
	LastSeq      uint64    `json:"last_seq"`
	BootID       string    `json:"boot_id,omitempty"`
	Revoked      bool      `json:"revoked,omitempty"`
	RevokedAt    time.Time `json:"revoked_at,omitzero"`
	Revision     uint64    `json:"revision"`
}

// EnrollCode 是一次性注册码（只保存哈希）。
type EnrollCode struct {
	ID        string    `json:"id"`
	Name      string    `json:"name,omitempty"` // 管理员填写的备注，注册后作为客户端名称
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	CreatedBy string    `json:"created_by,omitempty"`
}

// seqRecord 记录一个已提交的序号（上报）或序号区间（空缺）。
type seqRecord struct {
	Kind string    `json:"kind"` // report / gap
	To   uint64    `json:"to"`
	Hash string    `json:"hash,omitempty"`
	At   time.Time `json:"at"`
}

type nonceRecord struct {
	AgentID  string    `json:"agent_id"`
	IssuedAt time.Time `json:"issued_at"`
}

var errAgentAuth = errors.New("客户端密钥无效或已吊销，需要重新注册")

// agentInterval 返回客户端的上报间隔。
func (a *App) agentInterval() time.Duration {
	if d := a.cfg.Agent.ReportInterval.D(); d > 0 {
		return d
	}
	return agentproto.DefaultInterval
}

// normCode 规范化注册码：去掉空白和连字符，转小写。
func normCode(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if r == '-' || r == ' ' || r == '\t' {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// CreateEnrollCode 生成一次性注册码（128 位，15 分钟有效），返回只显示一次的明文。
func (a *App) CreateEnrollCode(name, actor string) (EnrollCode, string, error) {
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) > 64 || !cleanName(name) {
		return EnrollCode{}, "", badRequest("name", "备注最多 64 个字符，不能含控制字符")
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return EnrollCode{}, "", err
	}
	h := hex.EncodeToString(raw)
	code := h[0:8] + "-" + h[8:16] + "-" + h[16:24] + "-" + h[24:32]
	now := a.now()
	ec := EnrollCode{ID: newID("ec"), Name: name, CreatedAt: now, ExpiresAt: now.Add(EnrollCodeTTL), CreatedBy: actor}
	err := a.st.Update(func(tx *bolt.Tx) error {
		if err := pruneEnrollCodes(tx, now); err != nil {
			return err
		}
		if tx.Bucket(bEnroll).Stats().KeyN >= maxEnrollCodes {
			return &apiError{Status: 429, Code: "too_many", Message: "未使用的注册码太多，请先撤销或等待过期"}
		}
		if err := putJSON(tx, bEnroll, sha(normCode(code)), ec); err != nil {
			return err
		}
		return addAudit(tx, now, actor, "agent.enroll_code", ec.ID, "生成客户端注册码 "+name)
	})
	return ec, code, err
}

func cleanName(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return utf8.ValidString(s)
}

func pruneEnrollCodes(tx *bolt.Tx, now time.Time) error {
	var expired [][]byte
	err := tx.Bucket(bEnroll).ForEach(func(k, v []byte) error {
		var ec EnrollCode
		if jsonUnmarshal(v, &ec) != nil || !now.Before(ec.ExpiresAt) {
			expired = append(expired, append([]byte(nil), k...))
		}
		return nil
	})
	for _, k := range expired {
		if err == nil {
			err = tx.Bucket(bEnroll).Delete(k)
		}
	}
	return err
}

// EnrollCodes 返回未过期的注册码。
func (a *App) EnrollCodes() ([]EnrollCode, error) {
	now := a.now()
	var out []EnrollCode
	err := a.st.View(func(tx *bolt.Tx) error {
		all, err := listJSON[EnrollCode](tx, bEnroll)
		for _, ec := range all {
			if now.Before(ec.ExpiresAt) {
				out = append(out, ec)
			}
		}
		return err
	})
	return out, err
}

// RevokeEnrollCode 撤销一个注册码。
func (a *App) RevokeEnrollCode(id, actor string) error {
	return a.st.Update(func(tx *bolt.Tx) error {
		var key []byte
		_ = tx.Bucket(bEnroll).ForEach(func(k, v []byte) error {
			var ec EnrollCode
			if jsonUnmarshal(v, &ec) == nil && ec.ID == id {
				key = append([]byte(nil), k...)
			}
			return nil
		})
		if key == nil {
			return ErrNotFound
		}
		if err := tx.Bucket(bEnroll).Delete(key); err != nil {
			return err
		}
		return addAudit(tx, a.now(), actor, "agent.enroll_code_revoke", id, "撤销客户端注册码")
	})
}

// Enroll 用一次性注册码注册客户端，返回客户端 ID 和只返回这一次的密钥。
// 注册码无效、过期或已使用时返回 errBadEnroll（调用方负责限制尝试次数）。
func (a *App) Enroll(req agentproto.EnrollRequest) (agentproto.EnrollResponse, error) {
	code := normCode(req.Code)
	if len(code) != 32 {
		return agentproto.EnrollResponse{}, errBadEnroll
	}
	for _, f := range []string{req.Hostname, req.OS, req.Version} {
		if len(f) > 128 || !cleanName(f) {
			return agentproto.EnrollResponse{}, badRequest("", "主机名、系统或版本过长或含有控制字符")
		}
	}
	now := a.now()
	secret := randomHex(32)
	kh := sha256.Sum256([]byte(secret))
	ag := Agent{ID: newID("ag"), Hostname: req.Hostname, OS: req.OS, Version: req.Version, KeyHash: kh[:],
		CreatedAt: now, LastSeenAt: now, Revision: 1}
	err := a.st.Update(func(tx *bolt.Tx) error {
		k := []byte(sha(code))
		v := tx.Bucket(bEnroll).Get(k)
		if v == nil {
			return errBadEnroll
		}
		var ec EnrollCode
		if err := jsonUnmarshal(v, &ec); err != nil {
			return err
		}
		// 一次性：无论是否过期都删除
		if err := tx.Bucket(bEnroll).Delete(k); err != nil {
			return err
		}
		if !now.Before(ec.ExpiresAt) {
			return errBadEnroll
		}
		ag.Name, ag.CreatedBy = ec.Name, ec.CreatedBy
		if ag.Name == "" {
			ag.Name = req.Hostname
		}
		if err := putJSON(tx, bAgents, ag.ID, ag); err != nil {
			return err
		}
		return addAudit(tx, now, "system", "agent.enroll", ag.ID, "客户端注册："+ag.Name)
	})
	if errors.Is(err, errBadEnroll) {
		// 删除过期注册码需要提交事务：上面的事务因返回错误被回滚，这里单独清理
		_ = a.st.Update(func(tx *bolt.Tx) error { return pruneEnrollCodes(tx, now) })
	}
	if err != nil {
		return agentproto.EnrollResponse{}, err
	}
	return agentproto.EnrollResponse{AgentID: ag.ID, AgentKey: secret, IntervalS: int(a.agentInterval() / time.Second)}, nil
}

var errBadEnroll = errors.New("注册码无效、已过期或已使用")

// authAgent 校验客户端密钥，返回客户端记录。
func (a *App) authAgent(header string) (Agent, error) {
	id, key, ok := agentproto.ParseAuth(header)
	if !ok {
		return Agent{}, errAgentAuth
	}
	var ag Agent
	if err := a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bAgents, id, &ag) }); err != nil {
		return Agent{}, errAgentAuth
	}
	h := sha256.Sum256([]byte(key))
	if ag.Revoked || subtle.ConstantTimeCompare(h[:], ag.KeyHash) != 1 {
		return Agent{}, errAgentAuth
	}
	if a.now().Sub(ag.LastSeenAt) >= agentSeenEvery {
		_ = a.st.Update(func(tx *bolt.Tx) error {
			var cur Agent
			if err := getJSON(tx, bAgents, id, &cur); err != nil || cur.Revoked {
				return err
			}
			cur.LastSeenAt = a.now()
			return putJSON(tx, bAgents, id, cur)
		})
	}
	return ag, nil
}

// RevokeAgent 吊销客户端：之后它的所有请求都返回 401，需要重新注册（得到新的客户端 ID）。
func (a *App) RevokeAgent(id, actor string) error {
	return a.st.Update(func(tx *bolt.Tx) error {
		var ag Agent
		if err := getJSON(tx, bAgents, id, &ag); err != nil {
			return err
		}
		if ag.Revoked {
			return nil
		}
		ag.Revoked, ag.RevokedAt, ag.KeyHash = true, a.now(), nil
		ag.Revision++
		if err := putJSON(tx, bAgents, id, ag); err != nil {
			return err
		}
		return addAudit(tx, a.now(), actor, "agent.revoke", id, "吊销客户端："+ag.Name)
	})
}

// IssueNonce 生成一次性 nonce（30 秒有效，只保存哈希）。
func (a *App) IssueNonce(agentID string) (string, error) {
	n := randomHex(16)
	err := a.st.Update(func(tx *bolt.Tx) error {
		return putJSON(tx, bNonces, sha(n), nonceRecord{AgentID: agentID, IssuedAt: a.now()})
	})
	return n, err
}

// consumeNonce 在事务中消耗 nonce，返回签发时间；不存在、属于其他客户端时返回 false。
func consumeNonce(tx *bolt.Tx, nonce, agentID string) (time.Time, bool) {
	if nonce == "" {
		return time.Time{}, false
	}
	k := []byte(sha(nonce))
	v := tx.Bucket(bNonces).Get(k)
	if v == nil {
		return time.Time{}, false
	}
	var nr nonceRecord
	if jsonUnmarshal(v, &nr) != nil || nr.AgentID != agentID {
		return time.Time{}, false
	}
	if tx.Bucket(bNonces).Delete(k) != nil {
		return time.Time{}, false
	}
	return nr.IssuedAt, true
}

func seqKey(agentID string, seq uint64) []byte {
	k := make([]byte, 0, len(agentID)+9)
	k = append(k, agentID...)
	k = append(k, 0)
	return binary.BigEndian.AppendUint64(k, seq)
}

// lookupSeq 找到覆盖 seq 的已提交记录，返回记录和它的起始序号。
func lookupSeq(tx *bolt.Tx, agentID string, seq uint64) (seqRecord, uint64, bool) {
	prefix := append([]byte(agentID), 0)
	want := seqKey(agentID, seq)
	c := tx.Bucket(bAgentSeq).Cursor()
	k, v := c.Seek(want)
	if k == nil || !bytes.Equal(k, want) {
		if k == nil {
			k, v = c.Last()
		} else {
			k, v = c.Prev()
		}
	}
	if k == nil || !bytes.HasPrefix(k, prefix) || len(k) != len(prefix)+8 {
		return seqRecord{}, 0, false
	}
	from := binary.BigEndian.Uint64(k[len(prefix):])
	var r seqRecord
	if jsonUnmarshal(v, &r) != nil || from > seq || r.To < seq {
		return seqRecord{}, 0, false
	}
	return r, from, true
}

// pruneAgentData 清理过期的 nonce、注册码、序号记录和补传去重记录。
func pruneAgentData(tx *bolt.Tx, now time.Time) error {
	if err := pruneEnrollCodes(tx, now); err != nil {
		return err
	}
	var dels [][]byte
	_ = tx.Bucket(bNonces).ForEach(func(k, v []byte) error {
		var nr nonceRecord
		if jsonUnmarshal(v, &nr) != nil || now.Sub(nr.IssuedAt) > agentproto.NonceTTL {
			dels = append(dels, append([]byte(nil), k...))
		}
		return nil
	})
	for _, k := range dels {
		if err := tx.Bucket(bNonces).Delete(k); err != nil {
			return err
		}
	}
	dels = dels[:0]
	_ = tx.Bucket(bAgentSeq).ForEach(func(k, v []byte) error {
		var r seqRecord
		if jsonUnmarshal(v, &r) != nil || now.Sub(r.At) > seqRetention {
			dels = append(dels, append([]byte(nil), k...))
		}
		return nil
	})
	for _, k := range dels {
		if err := tx.Bucket(bAgentSeq).Delete(k); err != nil {
			return err
		}
	}
	dels = dels[:0]
	_ = tx.Bucket(bAgentHist).ForEach(func(k, v []byte) error {
		var t time.Time
		if jsonUnmarshal(v, &t) != nil || now.Sub(t) > histDedupWindow {
			dels = append(dels, append([]byte(nil), k...))
		}
		return nil
	})
	for _, k := range dels {
		if err := tx.Bucket(bAgentHist).Delete(k); err != nil {
			return err
		}
	}
	return nil
}

// rateLimiter 是按键的令牌桶（客户端接口限流）。条目数有上限。
type rateLimiter struct {
	mu sync.Mutex
	m  map[string]*tokenBucket
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

func newRateLimiter() *rateLimiter { return &rateLimiter{m: map[string]*tokenBucket{}} }

// allow 判断是否允许一次请求：桶容量 burst，每 every 补充一个。
func (l *rateLimiter) allow(key string, now time.Time, burst int, every time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.m[key]
	if b == nil {
		if len(l.m) >= limitEntries {
			for k, e := range l.m {
				if now.Sub(e.last) > time.Hour {
					delete(l.m, k)
				}
			}
			if len(l.m) >= limitEntries {
				l.m = map[string]*tokenBucket{}
			}
		}
		b = &tokenBucket{tokens: float64(burst), last: now}
		l.m[key] = b
	}
	b.tokens = min(float64(burst), b.tokens+float64(now.Sub(b.last))/float64(every))
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// certFingerprint 返回证书文件中服务器证书公钥的 SHA-256（sha256:十六进制），供客户端注册时固定。
func certFingerprint(certFile, keyFile string) (string, error) {
	c, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return "", err
	}
	if len(c.Certificate) == 0 {
		return "", errors.New("证书文件为空")
	}
	leaf, err := x509.ParseCertificate(c.Certificate[0])
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	return "sha256:" + hex.EncodeToString(h[:]), nil
}

// agentView 是客户端在界面上的显示。
type agentView struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Hostname     string `json:"hostname"`
	OS           string `json:"os"`
	Version      string `json:"version"`
	CreatedAt    string `json:"created_at"`
	LastSeenAt   string `json:"last_seen_at"`
	LastReportAt string `json:"last_report_at"`
	LastSeq      uint64 `json:"last_seq"`
	Revoked      bool   `json:"revoked"`
	Queues       int    `json:"queues"`
}

func viewAgent(ag Agent, queues int) agentView {
	return agentView{ag.ID, ag.Name, ag.Hostname, ag.OS, ag.Version, since(ag.CreatedAt), since(ag.LastSeenAt),
		since(ag.LastReportAt), ag.LastSeq, ag.Revoked, queues}
}

func enrollCodeView(ec EnrollCode) map[string]any {
	return map[string]any{"id": ec.ID, "name": ec.Name, "created_at": since(ec.CreatedAt), "expires_at": since(ec.ExpiresAt)}
}

// agentQueueCounts 返回每个客户端的队列数（不含已移除的）。
func agentQueueCounts(tx *bolt.Tx) map[string]int {
	out := map[string]int{}
	recs, _ := listJSON[PrinterRecord](tx, bPrinters)
	for _, p := range recs {
		if ep := endpointOf(&p); ep.Kind == EndpointAgentQueue && !p.Archived {
			out[ep.AgentID]++
		}
	}
	return out
}

func fmtInterval(d time.Duration) string {
	if d%time.Minute == 0 {
		return fmt.Sprintf("%d 分钟", int(d/time.Minute))
	}
	return fmt.Sprintf("%d 秒", int(d/time.Second))
}
