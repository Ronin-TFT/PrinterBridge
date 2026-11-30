package server

import (
	"context"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

// 认证闸门（见 docs/phase2-design.md 第 1 阶段 “Auth gate”）：协调每一次凭据发送（一次“提交”）
// 与管理员的策略修改。本文件只做加锁、登记和取消；策略判断和持久化的数据分别在：
//   - authgate_policy.go   解析凭据、核对策略版本（policyFP）、IPP 连接检查
//   - authgate_lockout.go  失败锁定域（设备, 账号）的计数和冷却
//   - authgate_identity.go 设备身份、合并别名
//   - authgate_uses.go     每台打印机最近的凭据使用结果
// 这些文件里的函数只接受 *bolt.Tx，不获取任何锁，可以单独测试。
//
// 一次提交：
//  1. 在策略读锁 P.RLock 下解析凭据，得到失败锁定域 (设备, 账号)；
//  2. 在 P 之外获取该域的信号量（每个域同时只有一个提交）；
//  3. 再次在 P.RLock 下重新解析、核对策略版本、检查冷却和设备身份，通过后登记（提交开始的边界），
//     并给本次提交一个最长 SubmissionTimeout 的上下文；
//  4. 结束时先记失败计数（总会提交），再清理登记并释放信号量。
//
// 管理员修改凭据、绑定、身份或信任设置（policyWrite）时持有 P 写锁：提交修改后，
// 取消所有依据旧策略登记的提交，等待它们结束（最多 drainTimeout）。
//
// ==================== 锁顺序（修改本文件前务必核对） ====================
//
//	g.P（策略读写锁） → bbolt 事务（a.st.View / Update） → g.mu（内存登记表）
//
//   - 只能按这个顺序获取，可以跳过中间某层，不能反过来（例如持有 g.mu 时开事务）；
//   - g.mu 只保护 sems、merges、reg 和 submission.invalid，持有期间只做内存操作，不阻塞；
//   - 域信号量和合并屏障（mergeOp.done）只在不持有 P 时等待；持有 P 时从不阻塞在它们上面；
//   - 被取消的提交在 P 之外等待结束（drain），否则策略写入会与正在记账的提交互相等待。
// ========================================================================

// drainTimeout 是策略修改、合并等待被取消的提交结束的最长时间（测试中可缩短）。
var drainTimeout = 10 * time.Second

// SubmissionTimeout 是一次凭据使用的最长时间。
const SubmissionTimeout = 10 * time.Second

type authGate struct {
	P      sync.RWMutex
	mu     sync.Mutex
	sems   map[string]chan struct{}
	merges map[string]*mergeOp // 合并中的设备 ID（规范化后）
	reg    map[*submission]struct{}
}

type submission struct {
	device    string // 登记时的设备 ID（合并前）
	account   string
	fp        policyFP
	cancel    context.CancelFunc
	invalid   bool // 管理员重置了该域：本次的失败不再计数（受 authGate.mu 保护）
	done      chan struct{}
	release   func()
	lockable  bool
	printerID string
}

type mergeOp struct{ done chan struct{} }

// grant 是一次被允许的提交。
type grant struct {
	sub  *submission
	Ctx  context.Context
	Cred *Credential
	Pin  string // SNMPv3 固定的引擎 ID
	FP   policyFP
}

func (g *authGate) sem(device, account string) chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sems == nil {
		g.sems = map[string]chan struct{}{}
	}
	k := lockoutKey(device, account)
	s := g.sems[k]
	if s == nil {
		s = make(chan struct{}, 1)
		g.sems[k] = s
	}
	return s
}

func (g *authGate) mergeOf(device string) *mergeOp {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.merges[device]
}

// beginSubmission 按上面的 1-3 步登记一次提交。返回的 grant 必须交给 finishSubmission。
func (a *App) beginSubmission(ctx context.Context, req subReq) (*grant, error) {
	g := &a.gate
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// 1. 解析规范设备和账号
		g.P.RLock()
		var (
			dev, account string
			cerr         error
		)
		_ = a.st.View(func(tx *bolt.Tx) error {
			var cred *Credential
			cred, _, dev, cerr = a.checkSubmission(tx, req, a.now())
			if cred != nil {
				account = cred.AccountKey()
			}
			return nil
		})
		op := g.mergeOf(dev)
		g.P.RUnlock()
		if cerr != nil {
			return nil, cerr
		}
		if op != nil {
			if err := waitDone(ctx, op.done); err != nil {
				return nil, err
			}
			continue
		}
		// 2. 在 P 之外获取信号量
		sem := g.sem(dev, account)
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		release := func() { <-sem }
		// 3. 重新检查并登记
		g.P.RLock()
		var (
			cred  *Credential
			fp    policyFP
			dev2  string
			cerr2 error
		)
		_ = a.st.View(func(tx *bolt.Tx) error {
			cred, fp, dev2, cerr2 = a.checkSubmission(tx, req, a.now())
			return nil
		})
		if cerr2 == nil && (dev2 != dev || cred.AccountKey() != account || g.mergeOf(dev2) != nil) {
			g.P.RUnlock()
			release()
			continue
		}
		if cerr2 != nil {
			g.P.RUnlock()
			release()
			return nil, cerr2
		}
		sctx, cancel := context.WithTimeout(ctx, SubmissionTimeout)
		s := &submission{device: dev2, account: account, fp: fp, cancel: cancel, done: make(chan struct{}),
			release: release, lockable: cred.Lockable(), printerID: req.PrinterID}
		g.mu.Lock()
		if g.reg == nil {
			g.reg = map[*submission]struct{}{}
		}
		g.reg[s] = struct{}{}
		g.mu.Unlock()
		g.P.RUnlock()
		return &grant{sub: s, Ctx: sctx, Cred: cred, Pin: fp.EnginePin, FP: fp}, nil
	}
}

// finishSubmission 记账（总会提交）后清理登记、释放信号量。
func (a *App) finishSubmission(gr *grant, outcome string) {
	s, g := gr.sub, &a.gate
	defer func() {
		g.mu.Lock()
		delete(g.reg, s)
		g.mu.Unlock()
		s.cancel()
		close(s.done)
		s.release()
	}()
	g.P.RLock()
	defer g.P.RUnlock()
	now := a.now()
	err := a.st.Update(func(tx *bolt.Tx) error {
		if s.lockable {
			g.mu.Lock()
			invalid := s.invalid
			g.mu.Unlock()
			if err := noteLockout(tx, canonDevice(tx, s.device), s.account, outcome, !invalid, now); err != nil {
				return err
			}
		}
		if s.printerID != "" {
			return recordUse(tx, s.printerID, UseResult{CredentialID: s.fp.CredID, Protocol: s.fp.Protocol, At: now, Outcome: outcome})
		}
		return nil
	})
	if err != nil {
		a.log.Error("记录凭据使用结果失败", "err", err)
	}
}

func waitDone(ctx context.Context, ch <-chan struct{}) error {
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// drain 等待被取消的提交结束，最多 drainTimeout。
func drain(chs []chan struct{}) bool {
	t := time.NewTimer(drainTimeout)
	defer t.Stop()
	for _, ch := range chs {
		select {
		case <-ch:
		case <-t.C:
			return false
		}
	}
	return true
}

// PolicyResult 是一次策略修改对进行中请求的影响。
type PolicyResult struct {
	InFlightCancelled int  `json:"in_flight_cancelled"`
	Drained           bool `json:"drained"`
}

// policyWrite 修改凭据、绑定、身份或信任设置：在 P 写锁下提交，取消依据旧策略的提交，
// 释放锁后等待它们结束（最多 10 秒）。
func (a *App) policyWrite(fn func(tx *bolt.Tx) error) (PolicyResult, error) {
	g := &a.gate
	g.P.Lock()
	if err := a.st.Update(fn); err != nil {
		g.P.Unlock()
		return PolicyResult{}, err
	}
	waits := a.cancelStaleLocked()
	g.P.Unlock()
	return PolicyResult{InFlightCancelled: len(waits), Drained: drain(waits)}, nil
}

// cancelStaleLocked 取消策略版本已失效的提交（调用方持有 P 写锁），返回它们的结束通知。
func (a *App) cancelStaleLocked() []chan struct{} {
	g := &a.gate
	var waits []chan struct{}
	_ = a.st.View(func(tx *bolt.Tx) error {
		g.mu.Lock()
		defer g.mu.Unlock()
		for s := range g.reg {
			if !fpValid(tx, s.fp) {
				s.cancel()
				waits = append(waits, s.done)
			}
		}
		return nil
	})
	return waits
}

// cancelStale 在策略写入之外发生身份变化（如采集发现序列号变化）后，取消依据旧身份的提交。
// 不等待它们结束：调用方是采集流程，不应被阻塞。
func (a *App) cancelStale() {
	a.gate.P.Lock()
	a.cancelStaleLocked()
	a.gate.P.Unlock()
}

// resetLockout 清除一个失败锁定域（管理员操作），并取消该域正在进行的提交，它们的失败不再计数。
func (a *App) resetLockout(ctx context.Context, device, account, actor string) error {
	g := &a.gate
	for {
		g.P.Lock()
		var canon string
		_ = a.st.View(func(tx *bolt.Tx) error { canon = canonDevice(tx, device); return nil })
		if op := g.mergeOf(canon); op != nil {
			g.P.Unlock()
			if err := waitDone(ctx, op.done); err != nil {
				return err
			}
			continue
		}
		err := a.st.Update(func(tx *bolt.Tx) error {
			g.mu.Lock()
			for s := range g.reg {
				if s.account == account && canonDevice(tx, s.device) == canon {
					s.invalid = true
					s.cancel()
				}
			}
			g.mu.Unlock()
			if err := del(tx, bLockouts, lockoutKey(canon, account)); err != nil {
				return err
			}
			return addAudit(tx, a.now(), actor, "lockout.reset", canon, account)
		})
		g.P.Unlock()
		return err
	}
}

// linkIdentity 在管理员批准某个身份（序列号、引擎 ID、证书）属于某台设备后调用：
// 记录别名；若该身份已属于另一台设备，则合并两者的失败锁定域（较早创建的设备 ID 保留）。
// 别名只增不减。
func (a *App) linkIdentity(ctx context.Context, identity, deviceID, actor string) error {
	g := &a.gate
	for {
		g.P.Lock()
		var x, y string
		_ = a.st.View(func(tx *bolt.Tx) error {
			x, y = canonDevice(tx, deviceID), identityDevice(tx, identity)
			return nil
		})
		if y == "" || x == y {
			err := a.st.Update(func(tx *bolt.Tx) error {
				return setIdentityDevice(tx, identity, x)
			})
			g.P.Unlock()
			return err
		}
		if op := g.mergeOf(x); op != nil {
			g.P.Unlock()
			if err := waitDone(ctx, op.done); err != nil {
				return err
			}
			continue
		}
		if op := g.mergeOf(y); op != nil {
			g.P.Unlock()
			if err := waitDone(ctx, op.done); err != nil {
				return err
			}
			continue
		}
		op := &mergeOp{done: make(chan struct{})}
		g.mu.Lock()
		if g.merges == nil {
			g.merges = map[string]*mergeOp{}
		}
		g.merges[x], g.merges[y] = op, op
		g.mu.Unlock()
		var waits []chan struct{}
		err := a.st.Update(func(tx *bolt.Tx) error {
			keep, lose, err := mergeDevices(tx, x, y, identity)
			if err != nil {
				return err
			}
			g.mu.Lock()
			for s := range g.reg {
				if d := canonDevice(tx, s.device); d == keep || d == lose {
					s.cancel()
					waits = append(waits, s.done)
				}
			}
			g.mu.Unlock()
			return addAudit(tx, a.now(), actor, "identity.merge", keep, "合并 "+lose+"（"+identity+"）")
		})
		g.P.Unlock()
		// 合并屏障一直保持到被取消的提交全部记账结束（它们的失败要计入合并后的域）。
		// 管理员请求最多等 drainTimeout，剩下的在后台等完再解除屏障。
		release := func() {
			for _, ch := range waits {
				<-ch
			}
			g.P.Lock()
			g.mu.Lock()
			delete(g.merges, x)
			delete(g.merges, y)
			g.mu.Unlock()
			close(op.done)
			g.P.Unlock()
		}
		if drain(waits) {
			release()
		} else {
			go release()
		}
		return err
	}
}
