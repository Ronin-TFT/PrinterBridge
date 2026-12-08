package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	bolt "go.etcd.io/bbolt"
)

// 数据库中的 bucket
var (
	bMeta     = []byte("meta")
	bPrinters = []byte("printers")
	bAddr     = []byte("printer_addresses") // 地址 → 打印机 ID
	bHistory  = []byte("history")           // 打印机 ID / 耗材位置 ID / 时间 → HistoryPoint
	bJobs     = []byte("jobs")
	bTargets  = []byte("scan_targets")
	bSettings = []byte("settings")
	bRules    = []byte("rules")
	bAlerts   = []byte("alert_states")
	bEvents   = []byte("alert_events") // 时间+ID → AlertEvent
	bChannels = []byte("channels")
	bOutbox   = []byte("outbox")
	bUsers    = []byte("users")
	bSessions = []byte("sessions")
	bTokens   = []byte("tokens")
	bTrust    = []byte("tls_trust") // 打印机 ID + "\x00" + origin → TrustRecord
	// 第 1 阶段：凭据与绑定
	bCreds    = []byte("credentials")   // 凭据 ID → Credential
	bBindings = []byte("bindings")      // 绑定 ID → Binding
	bLockouts = []byte("lockouts")      // 设备 ID + "\x00" + 账号键 → Lockout
	bAliases  = []byte("aliases")       // "id:<身份>" → 设备 ID；"dev:<设备 ID>" → 合并后的设备 ID
	bAuthID   = []byte("auth_identity") // 打印机 ID → AuthIdentity
	bUses     = []byte("use_results")   // 打印机 ID → []UseResult（最近若干次）
	bAudit    = []byte("audit")         // 时间+ID → AuditEntry
)

var allBuckets = [][]byte{bMeta, bPrinters, bAddr, bHistory, bJobs, bTargets, bSettings, bRules,
	bAlerts, bEvents, bChannels, bOutbox, bUsers, bSessions, bTokens, bTrust,
	bCreds, bBindings, bLockouts, bAliases, bAuthID, bUses, bAudit,
	bAgents, bEnroll, bAgentSeq, bNonces, bAgentHist, bMaint,
	bOutboxDue, bOutboxTime, bOutboxChan, bEventIdx, bJobsTime}

// 数据库版本：
//
//	1 — 第一版
//	2 — 打印机记录增加 endpoint（接入方式）
//	3 — 发件箱、告警事件、任务增加索引（见 indexes.go）
const schemaVersion = 3

// ErrNotFound 表示记录不存在。
var ErrNotFound = errors.New("记录不存在")

// ErrConflict 表示记录已被他人修改（revision 不一致）。
var ErrConflict = errors.New("记录已被修改，请刷新后重试")

// Store 封装 bbolt 数据库。
type Store struct {
	db       *bolt.DB
	lock     *dataLock
	onUpdate func(time.Duration) // 记录写事务耗时（指标）；打开后、开始使用前设置
}

// OpenStore 打开（或创建）数据库。另一个进程正在使用同一个数据库时会在 2 秒后报错。
func OpenStore(path string) (*Store, error) {
	busy := fmt.Errorf("数据库 %s 正被另一个 printerbridge 进程使用（或正在备份、恢复）", path)
	lock, err := lockData(path)
	if err != nil {
		if errors.Is(err, errLocked) {
			return nil, busy
		}
		return nil, fmt.Errorf("无法锁定数据目录：%w", err)
	}
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 2 * time.Second})
	if err != nil {
		lock.release()
		if errors.Is(err, bolt.ErrTimeout) {
			return nil, busy
		}
		return nil, err
	}
	s := &Store{db: db, lock: lock}
	if err := s.migrate(); err != nil {
		db.Close()
		lock.release()
		return nil, err
	}
	return s, nil
}

func (s *Store) migrate() error {
	return s.db.Update(func(tx *bolt.Tx) error {
		for _, b := range allBuckets {
			if _, err := tx.CreateBucketIfNotExists(b); err != nil {
				return err
			}
		}
		m := tx.Bucket(bMeta)
		v := m.Get([]byte("schema"))
		switch {
		case v == nil:
			return m.Put([]byte("schema"), []byte{schemaVersion})
		case v[0] > schemaVersion:
			return fmt.Errorf("数据库版本 %d 比本程序支持的 %d 新，请升级 printerbridge", v[0], schemaVersion)
		}
		if v[0] < 2 {
			if err := migrateEndpoints(tx); err != nil {
				return fmt.Errorf("升级数据库（接入方式）失败：%w", err)
			}
		}
		if v[0] < 3 {
			if err := buildIndexes(tx); err != nil {
				return fmt.Errorf("升级数据库（建立索引）失败：%w", err)
			}
		}
		return m.Put([]byte("schema"), []byte{schemaVersion})
	})
}

// migrateEndpoints 为旧记录补上接入方式：旧版本只支持网络打印机，地址就是 IP。
func migrateEndpoints(tx *bolt.Tx) error {
	recs, err := listJSON[PrinterRecord](tx, bPrinters)
	if err != nil {
		return err
	}
	for _, r := range recs {
		if r.Endpoint.Kind != "" {
			continue
		}
		r.Endpoint = Endpoint{Kind: EndpointNetwork, IP: r.Address}
		// 旧版本没有记录余量的读取时间：用最近一次成功采集的时间补上，
		// 让长期连不上的打印机的旧余量能按时过期，而不是一直显示、一直告警
		at := r.LastSuccessAt
		if r.Latest != nil && !r.Latest.CollectedAt.IsZero() {
			at = r.Latest.CollectedAt
		}
		if at.IsZero() {
			at = r.CreatedAt
		}
		for i := range r.Slots {
			if r.Slots[i].ValueAt.IsZero() {
				r.Slots[i].ValueAt = at
			}
		}
		if err := putJSON(tx, bPrinters, r.ID, r); err != nil {
			return err
		}
	}
	return nil
}

// Close 关闭数据库。
func (s *Store) Close() error {
	err := s.db.Close()
	s.lock.release()
	return err
}

// View / Update 是只读 / 读写事务。
func (s *Store) View(fn func(*bolt.Tx) error) error { return s.db.View(fn) }
func (s *Store) Update(fn func(*bolt.Tx) error) error {
	if s.onUpdate == nil {
		return s.db.Update(fn)
	}
	start := time.Now()
	err := s.db.Update(fn)
	s.onUpdate(time.Since(start))
	return err
}

func getJSON(tx *bolt.Tx, bucket []byte, key string, v any) error {
	b := tx.Bucket(bucket).Get([]byte(key))
	if b == nil {
		return ErrNotFound
	}
	return json.Unmarshal(b, v)
}

func putJSON(tx *bolt.Tx, bucket []byte, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return tx.Bucket(bucket).Put([]byte(key), b)
}

func del(tx *bolt.Tx, bucket []byte, key string) error {
	return tx.Bucket(bucket).Delete([]byte(key))
}

// listJSON 返回 bucket 中的全部记录（按键排序）。
func listJSON[T any](tx *bolt.Tx, bucket []byte) ([]T, error) {
	var out []T
	err := tx.Bucket(bucket).ForEach(func(k, v []byte) error {
		if v == nil { // 子 bucket
			return nil
		}
		var x T
		if err := json.Unmarshal(v, &x); err != nil {
			return fmt.Errorf("记录 %s/%s 损坏：%w", bucket, k, err)
		}
		out = append(out, x)
		return nil
	})
	return out, err
}

// newID 生成带前缀的随机 ID，如 p_3f9a...。
func newID(prefix string) string {
	var b [10]byte
	_, _ = rand.Read(b[:])
	return prefix + "_" + hex.EncodeToString(b[:])
}

// timeKey 生成按时间排序的键（大端纳秒时间戳 + 可选后缀）。
func timeKey(t time.Time, suffix string) []byte {
	k := make([]byte, 8, 8+len(suffix))
	binary.BigEndian.PutUint64(k, uint64(t.UnixNano()))
	return append(k, suffix...)
}

func keyTime(k []byte) time.Time {
	if len(k) < 8 {
		return time.Time{}
	}
	return time.Unix(0, int64(binary.BigEndian.Uint64(k[:8])))
}

// historyBucket 返回 history/<printer>/<slot> 子 bucket；create 为 false 且不存在时返回 nil。
func historyBucket(tx *bolt.Tx, printerID, slotID string, create bool) (*bolt.Bucket, error) {
	root := tx.Bucket(bHistory)
	if !create {
		p := root.Bucket([]byte(printerID))
		if p == nil {
			return nil, nil
		}
		return p.Bucket([]byte(slotID)), nil
	}
	p, err := root.CreateBucketIfNotExists([]byte(printerID))
	if err != nil {
		return nil, err
	}
	return p.CreateBucketIfNotExists([]byte(slotID))
}

// deleteSlotHistory 删除一个耗材位置的历史（位置被 PruneSlots 删除时）。
func deleteSlotHistory(tx *bolt.Tx, printerID, slotID string) error {
	p := tx.Bucket(bHistory).Bucket([]byte(printerID))
	if p == nil || p.Bucket([]byte(slotID)) == nil {
		return nil
	}
	return p.DeleteBucket([]byte(slotID))
}

func addHistory(tx *bolt.Tx, printerID, slotID string, pt HistoryPoint) error {
	b, err := historyBucket(tx, printerID, slotID, true)
	if err != nil {
		return err
	}
	v, err := json.Marshal(pt)
	if err != nil {
		return err
	}
	return b.Put(timeKey(pt.T, ""), v)
}

// History 读取某个耗材位置在 [from, to] 内的读数。maxPoints > 0 且读数更多时，边读边按时间分段抽样
// （见 historySampler），内存只与 maxPoints 有关，与时间范围内的读数总数无关。
func (s *Store) History(printerID, slotID string, from, to time.Time, maxPoints int) ([]HistoryPoint, error) {
	smp := newHistorySampler(from, to, maxPoints)
	err := s.View(func(tx *bolt.Tx) error {
		b, _ := historyBucket(tx, printerID, slotID, false)
		if b == nil {
			return nil
		}
		c := b.Cursor()
		end := to.UnixNano()
		for k, v := c.Seek(timeKey(from, "")); k != nil; k, v = c.Next() {
			if keyTime(k).UnixNano() > end {
				break
			}
			var p HistoryPoint
			if json.Unmarshal(v, &p) == nil {
				smp.add(p)
			}
		}
		return nil
	})
	return smp.result(), err
}

// EachHistory 按时间顺序分批读取某个耗材位置在 [from, to] 内的读数，每批最多 batch 个，
// 每批用单独的只读事务，内存只与 batch 有关。fn 返回错误或 ctx 取消时停止。
func (s *Store) EachHistory(ctx context.Context, printerID, slotID string, from, to time.Time, batch int, fn func([]HistoryPoint) error) error {
	end := to.UnixNano()
	seek := timeKey(from, "")
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var pts []HistoryPoint
		var next []byte
		err := s.View(func(tx *bolt.Tx) error {
			b, _ := historyBucket(tx, printerID, slotID, false)
			if b == nil {
				return nil
			}
			c := b.Cursor()
			for k, v := c.Seek(seek); k != nil; k, v = c.Next() {
				if keyTime(k).UnixNano() > end {
					return nil
				}
				if len(pts) == batch {
					next = append([]byte(nil), k...)
					return nil
				}
				var p HistoryPoint
				if json.Unmarshal(v, &p) == nil {
					pts = append(pts, p)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if len(pts) > 0 {
			if err := fn(pts); err != nil {
				return err
			}
		}
		if next == nil {
			return nil
		}
		seek = next
	}
}

// historySampler 按时间顺序接收读数，把 [from, to] 等分成 max 段，每段保留余量最低的点
// （短暂的低值不会被平均掉；余量未知的点只在整段都未知时保留）。
// 一段内更换了耗材（Generation 变化）时，旧一代和新一代在这一段的最低点都保留，
// 所以结果最多为 max + 更换次数 + 1 个点（最后一个读数总是保留，图表末端显示当前余量）。
// 读数不超过 max 时原样返回。
type historySampler struct {
	from  int64
	width float64 // 每段的纳秒数
	max   int

	raw    []HistoryPoint // 读数不超过 max 时原样保存
	binned bool

	out     []HistoryPoint // 已完成的段
	cur     HistoryPoint   // 当前段的最低点
	curBin  int
	curHave bool
	last    HistoryPoint // 最后一个读数
}

func newHistorySampler(from, to time.Time, max int) *historySampler {
	s := &historySampler{from: from.UnixNano(), max: max}
	if span := to.UnixNano() - s.from; max > 0 && span > 0 {
		s.width = float64(span) / float64(max)
	} else {
		s.width = 1
	}
	return s
}

func (s *historySampler) add(p HistoryPoint) {
	if s.max <= 0 {
		s.raw = append(s.raw, p)
		return
	}
	if !s.binned {
		if len(s.raw) < s.max {
			s.raw = append(s.raw, p)
			return
		}
		// 超过 max：改为分段，先把已读的点放进各段
		s.binned = true
		raw := s.raw
		s.raw = nil
		for _, q := range raw {
			s.bin(q)
		}
	}
	s.bin(p)
}

func lowerPercent(a, b HistoryPoint) bool { // a 的余量是否比 b 低（未知的算最高）
	return a.Percent >= 0 && (b.Percent < 0 || a.Percent < b.Percent)
}

func (s *historySampler) bin(p HistoryPoint) {
	i := int(float64(p.T.UnixNano()-s.from) / s.width)
	i = min(max(i, 0), s.max-1)
	switch {
	case !s.curHave:
		s.cur, s.curBin, s.curHave = p, i, true
	case i != s.curBin || p.Generation != s.cur.Generation:
		// 新的一段，或本段内更换了耗材：输出当前点，从这个点重新开始
		s.out = append(s.out, s.cur)
		s.cur, s.curBin = p, i
	case lowerPercent(p, s.cur):
		s.cur = p
	}
	s.last = p
}

func (s *historySampler) result() []HistoryPoint {
	if !s.binned {
		return s.raw
	}
	out := s.out
	if s.curHave {
		out = append(out, s.cur)
	}
	if n := len(out); n > 0 && !out[n-1].T.Equal(s.last.T) {
		out = append(out, s.last)
	}
	return out
}

// HistoryPos 是分批清理耗材历史时的位置（打印机、耗材槽位）；零值表示从头开始。
type HistoryPos struct{ Printer, Slot []byte }

// PruneHistory 从 from 开始删除早于 cutoff 的读数。每批的工作量（删除的读数 + 检查过的槽位）不超过 limit，
// 返回删除数、下一批开始的位置，以及是否已经检查完全部槽位。
func (s *Store) PruneHistory(cutoff time.Time, limit int, from HistoryPos) (n int, next HistoryPos, done bool, err error) {
	limit = max(limit, 2) // 至少能检查一个槽位并删除一条，保证每批都有进展
	err = s.Update(func(tx *bolt.Tx) error {
		n, next, done = 0, HistoryPos{}, false
		work := 0
		pc := tx.Bucket(bHistory).Cursor()
		pk, pv := pc.First()
		if from.Printer != nil {
			pk, pv = pc.Seek(from.Printer)
		}
		for ; pk != nil; pk, pv = pc.Next() {
			if pv != nil {
				continue
			}
			pb := tx.Bucket(bHistory).Bucket(pk)
			sc := pb.Cursor()
			sk, sv := sc.First()
			if from.Printer != nil && bytes.Equal(pk, from.Printer) && from.Slot != nil {
				sk, sv = sc.Seek(from.Slot)
			}
			for ; sk != nil; sk, sv = sc.Next() {
				if sv != nil {
					continue
				}
				if work >= limit {
					next = HistoryPos{append([]byte(nil), pk...), append([]byte(nil), sk...)}
					return nil
				}
				work++
				c := pb.Bucket(sk).Cursor()
				for k, _ := c.First(); k != nil; k, _ = c.First() {
					if !keyTime(k).Before(cutoff) {
						break
					}
					if work >= limit {
						// 这个槽位还没清完：下一批从这里继续
						next = HistoryPos{append([]byte(nil), pk...), append([]byte(nil), sk...)}
						return nil
					}
					if err := c.Delete(); err != nil {
						return err
					}
					n++
					work++
				}
			}
		}
		done = true
		return nil
	})
	return n, next, done, err
}

// DeleteHistory 删除一台打印机的全部历史（确认更换为新设备时使用）。
func deleteHistory(tx *bolt.Tx, printerID string) error {
	root := tx.Bucket(bHistory)
	if root.Bucket([]byte(printerID)) == nil {
		return nil
	}
	return root.DeleteBucket([]byte(printerID))
}

var jsonUnmarshal = json.Unmarshal
