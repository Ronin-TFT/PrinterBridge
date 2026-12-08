package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	bolt "go.etcd.io/bbolt"
	"golang.org/x/crypto/bcrypt"
)

const (
	bcryptCost     = 10
	minPasswordLen = 10
	sessionIdle    = 8 * time.Hour
	sessionMax     = 7 * 24 * time.Hour
	sessionCookie  = "pb_session"
)

var errBadLogin = errors.New("用户名或密码错误")

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// checkPassword 检查新密码强度。bcrypt 只使用前 72 字节，超过的部分会被忽略，所以直接拒绝。
func checkPassword(pw string) error {
	if utf8.RuneCountInString(pw) < minPasswordLen {
		return fmt.Errorf("密码至少 %d 个字符", minPasswordLen)
	}
	if len(pw) > 72 {
		return fmt.Errorf("密码太长（最多 72 字节）")
	}
	return nil
}

func normUsername(u string) string { return strings.ToLower(strings.TrimSpace(u)) }

// Setup 用首次设置令牌创建唯一的管理员账号，只能成功一次。
func (a *App) Setup(token, username, password string) (User, error) {
	a.setupMu.Lock()
	defer a.setupMu.Unlock()
	if a.setupToken == "" {
		return User{}, errors.New("已经设置过管理员")
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(token)), []byte(a.setupToken)) != 1 {
		return User{}, errors.New("设置令牌不正确")
	}
	username = normUsername(username)
	if username == "" || len(username) > 64 {
		return User{}, errors.New("请填写用户名（最多 64 个字符）")
	}
	if err := checkPassword(password); err != nil {
		return User{}, err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return User{}, err
	}
	u := User{ID: newID("u"), Username: username, Hash: hash, Role: "admin", CreatedAt: a.now()}
	err = a.st.Update(func(tx *bolt.Tx) error {
		if k, _ := tx.Bucket(bUsers).Cursor().First(); k != nil {
			return errors.New("已经设置过管理员")
		}
		return putJSON(tx, bUsers, u.ID, u)
	})
	if err != nil {
		return User{}, err
	}
	_ = os.Remove(a.setupPath)
	a.setupToken, a.setupPath = "", ""
	return u, nil
}

// Login 校验用户名密码，成功时返回会话令牌和 CSRF 令牌。
func (a *App) Login(username, password string) (User, string, string, error) {
	return a.LoginCtx(context.Background(), username, password)
}

// errBusy 表示同时进行的密码校验太多。
var errBusy = errors.New("服务器正忙，请稍后再试")

// hashWait 是等待密码哈希名额的最长时间；等不到就拒绝，避免请求无限排队。
const hashWait = 5 * time.Second

// acquireHash 占用一个密码哈希名额；请求取消或等待超时时返回错误。
func (a *App) acquireHash(ctx context.Context) (func(), error) {
	t := time.NewTimer(hashWait)
	defer t.Stop()
	select {
	case a.hashSem <- struct{}{}:
		return func() { <-a.hashSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.C:
		return nil, errBusy
	}
}

// LoginCtx 同 Login；请求取消后不再排队等待校验密码。
func (a *App) LoginCtx(ctx context.Context, username, password string) (User, string, string, error) {
	username = normUsername(username)
	release, err := a.acquireHash(ctx)
	if err != nil {
		return User{}, "", "", err
	}
	defer release()
	var found *User
	_ = a.st.View(func(tx *bolt.Tx) error {
		users, _ := listJSON[User](tx, bUsers)
		for i := range users {
			if users[i].Username == username {
				found = &users[i]
			}
		}
		return nil
	})
	if found == nil {
		// 用户不存在时也做一次哈希比较，避免通过响应时间判断用户名是否存在
		_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
		return User{}, "", "", errBadLogin
	}
	if bcrypt.CompareHashAndPassword(found.Hash, []byte(password)) != nil {
		return User{}, "", "", errBadLogin
	}
	if afterPasswordCheck != nil {
		afterPasswordCheck()
	}
	tok, csrf, err := a.newSession(found.ID, found.Hash)
	if errors.Is(err, errCredentialChanged) {
		return User{}, "", "", errBadLogin
	}
	return *found, tok, csrf, err
}

// afterPasswordCheck 仅供测试：在校验完密码、创建会话之前调用。
var afterPasswordCheck func()

var errCredentialChanged = errors.New("密码已被修改")

var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("printerbridge-dummy"), bcryptCost)

// newSession 创建会话。hash 是校验时使用的密码哈希：若期间密码已被修改，拒绝创建，
// 避免用旧密码登录的会话躲过“修改密码时注销其他会话”。
func (a *App) newSession(userID string, hash []byte) (string, string, error) {
	tok := randomHex(32)
	now := a.now()
	s := Session{UserID: userID, CSRF: randomHex(24), CreatedAt: now, LastSeen: now}
	err := a.st.Update(func(tx *bolt.Tx) error {
		var u User
		if err := getJSON(tx, bUsers, userID, &u); err != nil {
			return err
		}
		if subtle.ConstantTimeCompare(u.Hash, hash) != 1 {
			return errCredentialChanged
		}
		return putJSON(tx, bSessions, sha(tok), s)
	})
	return tok, s.CSRF, err
}

// Session 校验会话令牌，返回用户和会话；空闲超时或超过最长期限时失效。
func (a *App) Session(tok string) (User, Session, error) {
	var (
		u User
		s Session
	)
	now := a.now()
	key := sha(tok)
	// 大多数请求只需读取：先用只读事务，只有需要删除过期会话或更新最后访问时间时才写入
	// （bbolt 的写事务即使没有修改也要同步到磁盘，并且与采集、上报的写入串行）
	needWrite := false
	err := a.st.View(func(tx *bolt.Tx) error {
		if err := getJSON(tx, bSessions, key, &s); err != nil {
			return err
		}
		if now.Sub(s.LastSeen) > sessionIdle || now.Sub(s.CreatedAt) > sessionMax || now.Sub(s.LastSeen) > time.Minute {
			needWrite = true
			return nil
		}
		if err := getJSON(tx, bUsers, s.UserID, &u); err != nil {
			needWrite = true
		}
		return nil
	})
	if err != nil || !needWrite {
		return u, s, err
	}
	s, u = Session{}, User{}
	err = a.st.Update(func(tx *bolt.Tx) error {
		if err := getJSON(tx, bSessions, key, &s); err != nil {
			return err
		}
		if now.Sub(s.LastSeen) > sessionIdle || now.Sub(s.CreatedAt) > sessionMax {
			_ = del(tx, bSessions, key)
			return ErrNotFound
		}
		if err := getJSON(tx, bUsers, s.UserID, &u); err != nil {
			_ = del(tx, bSessions, key)
			return err
		}
		// 减少写入：一分钟以上才更新最后访问时间
		if now.Sub(s.LastSeen) > time.Minute {
			s.LastSeen = now
			return putJSON(tx, bSessions, key, s)
		}
		return nil
	})
	return u, s, err
}

// Logout 删除会话。
func (a *App) Logout(tok string) {
	_ = a.st.Update(func(tx *bolt.Tx) error { return del(tx, bSessions, sha(tok)) })
}

// ChangePassword 修改密码，并注销该用户的所有其他会话。
func (a *App) ChangePassword(userID, current, next, keepTok string) error {
	if err := checkPassword(next); err != nil {
		return err
	}
	release, err := a.acquireHash(context.Background())
	if err != nil {
		return err
	}
	defer release()
	return a.st.Update(func(tx *bolt.Tx) error {
		var u User
		if err := getJSON(tx, bUsers, userID, &u); err != nil {
			return err
		}
		if bcrypt.CompareHashAndPassword(u.Hash, []byte(current)) != nil {
			return errors.New("当前密码不正确")
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(next), bcryptCost)
		if err != nil {
			return err
		}
		u.Hash = hash
		if err := putJSON(tx, bUsers, u.ID, u); err != nil {
			return err
		}
		// 先收集，再删除（边遍历边删除会让游标跳过相邻的会话）
		keep := sha(keepTok)
		b := tx.Bucket(bSessions)
		var drop [][]byte
		if err := b.ForEach(func(k, v []byte) error {
			var s Session
			if jsonUnmarshal(v, &s) == nil && s.UserID == userID && string(k) != keep {
				drop = append(drop, append([]byte(nil), k...))
			}
			return nil
		}); err != nil {
			return err
		}
		for _, k := range drop {
			if err := b.Delete(k); err != nil {
				return err
			}
		}
		return nil
	})
}

// pruneSessions 从 after 之后检查最多 limit 个会话，删除过期的。返回删除数、本批最后检查的键（下一批从这里继续）
// 和是否已检查到最后。
func pruneSessions(tx *bolt.Tx, now time.Time, after []byte, limit int) (n int, last []byte, done bool, err error) {
	b := tx.Bucket(bSessions)
	c := b.Cursor()
	var k, v []byte
	if after == nil {
		k, v = c.First()
	} else if k, v = c.Seek(after); k != nil && bytes.Equal(k, after) {
		k, v = c.Next()
	}
	var expired [][]byte
	seen := 0
	for ; k != nil && seen < limit; k, v = c.Next() {
		seen++
		last = append([]byte(nil), k...)
		var s Session
		if jsonUnmarshal(v, &s) != nil || now.Sub(s.LastSeen) > sessionIdle || now.Sub(s.CreatedAt) > sessionMax {
			expired = append(expired, last)
		}
	}
	done = k == nil
	// 先收集再删除：边遍历边删除会让游标跳过记录
	for _, ek := range expired {
		if err := b.Delete(ek); err != nil {
			return 0, last, false, err
		}
	}
	return len(expired), last, done, nil
}

// 令牌有效期和更换时的过渡期上限。
const (
	MaxTokenDays    = 730
	MaxTokenOverlap = 7 * 24 * time.Hour
	DefaultOverlap  = 24 * time.Hour
	tokenExpiringIn = 14 * 24 * time.Hour // 这么久内过期的令牌在列表中提示
)

func newTokenSecret(id string) (hash []byte, full string) {
	secret := randomHex(24)
	h := sha256.Sum256([]byte(secret))
	return h[:], "pb_" + id + "_" + secret
}

// CreateToken 创建 API 令牌，返回只显示一次的完整令牌：pb_<id>_<secret>。days > 0 时 days 天后过期，0 表示不过期。
// 审计记录（操作人 actor）与令牌在同一个事务中写入。
func (a *App) CreateToken(name, scope string, days int, actor string) (APIToken, string, error) {
	if scope != ScopeRead && scope != ScopeOperate {
		return APIToken{}, "", errors.New("权限只能是 read 或 operate")
	}
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 64 {
		return APIToken{}, "", errors.New("请填写令牌名称（最多 64 个字符）")
	}
	if days < 0 || days > MaxTokenDays {
		return APIToken{}, "", fmt.Errorf("有效期应在 1-%d 天之间（0 表示不过期）", MaxTokenDays)
	}
	id := randomHex(8)
	hash, full := newTokenSecret(id)
	now := a.now()
	t := APIToken{ID: id, Name: name, Scope: scope, SecretHash: hash, CreatedAt: now}
	if days > 0 {
		t.ExpiresAt = now.AddDate(0, 0, days)
	}
	err := a.st.Update(func(tx *bolt.Tx) error {
		if err := putJSON(tx, bTokens, id, t); err != nil {
			return err
		}
		exp := "不过期"
		if !t.ExpiresAt.IsZero() {
			exp = t.ExpiresAt.Local().Format(time.DateOnly) + " 过期"
		}
		return addAudit(tx, now, actor, "token.create", id, fmt.Sprintf("创建 API 令牌 %s（%s，%s）", name, scope, exp))
	})
	return t, full, err
}

// ErrTokenRotated 表示令牌已经更换过（或已过期），不能再更换。
var ErrTokenRotated = errors.New("这个令牌已经更换过或已过期，请更换新的令牌或新建一个")

// RotateToken 更换令牌：生成同名、同权限的新令牌（有效期长度与原来相同），旧令牌再保留 overlap
// 后失效（过渡期内新旧令牌都能用，便于逐个更新脚本；原来更早过期的不延长）。返回旧令牌、新令牌和只显示一次的完整新令牌。
func (a *App) RotateToken(id string, overlap time.Duration, actor string) (APIToken, APIToken, string, error) {
	if overlap < 0 || overlap > MaxTokenOverlap {
		return APIToken{}, APIToken{}, "", fmt.Errorf("过渡期应在 0-%d 小时之间", int(MaxTokenOverlap.Hours()))
	}
	now := a.now()
	var old, nt APIToken
	var full string
	err := a.st.Update(func(tx *bolt.Tx) error {
		if err := getJSON(tx, bTokens, id, &old); err != nil {
			return err
		}
		if old.ReplacedBy != "" || old.expired(now) {
			return ErrTokenRotated
		}
		nid := randomHex(8)
		var hash []byte
		hash, full = newTokenSecret(nid)
		nt = APIToken{ID: nid, Name: old.Name, Scope: old.Scope, SecretHash: hash, CreatedAt: now, Replaces: old.ID}
		if !old.ExpiresAt.IsZero() {
			nt.ExpiresAt = now.Add(old.ExpiresAt.Sub(old.CreatedAt))
		}
		if end := now.Add(overlap); old.ExpiresAt.IsZero() || end.Before(old.ExpiresAt) {
			old.ExpiresAt = end
		}
		old.ReplacedBy = nid
		if err := putJSON(tx, bTokens, old.ID, old); err != nil {
			return err
		}
		if err := putJSON(tx, bTokens, nid, nt); err != nil {
			return err
		}
		return addAudit(tx, now, actor, "token.rotate", old.ID,
			fmt.Sprintf("更换 API 令牌 %s：新令牌 %s，旧令牌 %s 失效", old.Name, nid, old.ExpiresAt.Local().Format("2006-01-02 15:04")))
	})
	return old, nt, full, err
}

func (t APIToken) expired(now time.Time) bool {
	return !t.ExpiresAt.IsZero() && !now.Before(t.ExpiresAt)
}

// CheckToken 校验 API 令牌。
func (a *App) CheckToken(full string) (APIToken, error) {
	rest, ok := strings.CutPrefix(full, "pb_")
	id, secret, ok2 := strings.Cut(rest, "_")
	if !ok || !ok2 || id == "" || secret == "" {
		return APIToken{}, ErrNotFound
	}
	var t APIToken
	if err := a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bTokens, id, &t) }); err != nil {
		return APIToken{}, ErrNotFound
	}
	h := sha256.Sum256([]byte(secret))
	if subtle.ConstantTimeCompare(h[:], t.SecretHash) != 1 {
		return APIToken{}, ErrNotFound
	}
	if t.expired(a.now()) {
		return APIToken{}, ErrNotFound
	}
	if a.now().Sub(t.LastUsedAt) > time.Hour {
		// 在写事务里重新读取：令牌若刚被吊销，不能把旧副本写回去
		err := a.st.Update(func(tx *bolt.Tx) error {
			var cur APIToken
			if err := getJSON(tx, bTokens, id, &cur); err != nil {
				return err
			}
			cur.LastUsedAt = a.now()
			return putJSON(tx, bTokens, id, cur)
		})
		if errors.Is(err, ErrNotFound) {
			return APIToken{}, ErrNotFound
		}
	}
	return t, nil
}

// loginLimiter 限制登录失败次数：同一来源或同一用户名 5 分钟内失败 5 次后锁定 5 分钟。
// 记录数有上限，防止被大量伪造的来源撑爆内存。
type loginLimiter struct {
	mu   sync.Mutex
	hits map[string]*limitEntry
}

type limitEntry struct {
	fails       int
	inflight    int // 正在校验、尚未计入成败的尝试
	first       time.Time
	lockedUntil time.Time
}

const (
	limitWindow  = 5 * time.Minute
	limitFails   = 5
	limitLock    = 5 * time.Minute
	limitEntries = 4096
)

func newLoginLimiter() *loginLimiter { return &loginLimiter{hits: map[string]*limitEntry{}} }

// Allowed 判断这些键（来源 IP、用户名）当前是否允许尝试登录。
func (l *loginLimiter) Allowed(now time.Time, keys ...string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range keys {
		if e := l.hits[k]; e != nil && now.Before(e.lockedUntil) {
			return false
		}
	}
	return true
}

// Begin 预占一次登录尝试：已锁定，或失败次数加上正在校验的次数已达上限时拒绝。
// 这样并发的一批请求不能在第一次失败记录之前全部通过检查。成功时必须调用 End。
func (l *loginLimiter) Begin(now time.Time, keys ...string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range keys {
		e := l.hits[k]
		if e == nil {
			continue
		}
		fails := e.fails
		if now.Sub(e.first) > limitWindow {
			fails = 0
		}
		if now.Before(e.lockedUntil) || fails+e.inflight >= limitFails {
			return false
		}
	}
	if len(l.hits) >= limitEntries {
		l.evict(now)
	}
	for _, k := range keys {
		e := l.hits[k]
		if e == nil {
			e = &limitEntry{first: now}
			l.hits[k] = e
		}
		e.inflight++
	}
	return true
}

// End 结束 Begin 预占的尝试（在 Fail 或 Success 之后调用）。
func (l *loginLimiter) End(keys ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range keys {
		if e := l.hits[k]; e != nil && e.inflight > 0 {
			e.inflight--
		}
	}
}

// evict 删除过期的记录；仍然太多时只保留有正在进行的尝试的记录。调用方持有锁。
func (l *loginLimiter) evict(now time.Time) {
	for k, e := range l.hits {
		if e.inflight == 0 && now.Sub(e.first) > limitWindow && now.After(e.lockedUntil) {
			delete(l.hits, k)
		}
	}
	if len(l.hits) >= limitEntries {
		// 仍然太多：删除没锁定的记录（宁可放宽计数，也不无限增长）；锁定中的保留，
		// 否则大量伪造来源就能清掉已有的锁定。锁定记录最多存在 limitLock，总数有界
		for k, e := range l.hits {
			if e.inflight == 0 && !now.Before(e.lockedUntil) {
				delete(l.hits, k)
			}
		}
	}
}

// Fail 记录一次失败。
func (l *loginLimiter) Fail(now time.Time, keys ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.hits) >= limitEntries {
		l.evict(now)
	}
	for _, k := range keys {
		e := l.hits[k]
		if e == nil {
			e = &limitEntry{first: now}
			l.hits[k] = e
		} else if now.Sub(e.first) > limitWindow {
			e.fails, e.first = 0, now
		}
		e.fails++
		if e.fails >= limitFails {
			e.lockedUntil = now.Add(limitLock)
			e.fails, e.first = 0, now
		}
	}
}

// Success 登录成功后清除用户名的失败记录（保留正在进行的尝试计数）。
func (l *loginLimiter) Success(keys ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, k := range keys {
		if e := l.hits[k]; e != nil {
			if e.inflight > 0 {
				e.fails, e.lockedUntil = 0, time.Time{}
			} else {
				delete(l.hits, k)
			}
		}
	}
}
