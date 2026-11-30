package server

import (
	"context"
	"errors"
	"fmt"
	"strings"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/discovery"
)

// runScan 扫描一个网段配置，发现的打印机加入（或更新）清单。
func (a *App) runScan(ctx context.Context, rj *runningJob) (string, string) {
	// 用任务开始时读取的网段配置（与判断能否和其他任务同时运行时用的是同一份；之后修改网段从下一次扫描生效）
	if rj.reach.target == nil {
		return JobFailed, "找不到扫描网段配置"
	}
	t := *rj.reach.target
	prefixes, err := discovery.ParsePrefixes(t.CIDRs)
	if err != nil {
		return JobFailed, err.Error()
	}
	s, err := a.settings()
	if err != nil {
		return JobFailed, err.Error()
	}
	co, err := a.collectOptions(s)
	if err != nil {
		return JobFailed, "读取 SNMP 设置失败：" + err.Error()
	}
	fps := &fpRecorder{}
	co.SNMPAuth = a.snmpHook("", co, fps) // 扫描：按网段 / 默认绑定使用凭据
	o := discovery.DefaultOptions()
	o.Prefixes = prefixes
	o.Collect = co
	o.Workers = a.cfg.Limits.ScanWorkers
	o.MaxInFlight = a.cfg.Limits.ScanMaxInFlight
	o.CollectWorkers = a.cfg.Limits.ScanCollectWorkers
	o.StrictScope = true
	o.Progress = func(done, total int) {
		rj.update(func(j *Job) { j.Done, j.Total, j.Phase = done, total, "probe" })
	}
	o.OnCollect = func(n int) {
		rj.update(func(j *Job) { j.Phase, j.Found = "collect", n })
	}
	sctx, cancel := context.WithTimeout(ctx, a.cfg.Limits.ScanTimeout.D())
	defer cancel()
	printers, scanErr := a.dev.Scan(sctx, o)
	now := a.now()
	stored := 0
	for _, p := range printers {
		p.CollectedAt = now
		if _, err := a.Ingest(Observation{Address: p.IP, Snapshot: p, FromScan: true, At: now, Policy: fps.forIP(p.IP)}); err != nil {
			a.log.Error("保存扫描结果失败", "ip", p.IP, "err", err)
			continue
		}
		stored++
	}
	rj.update(func(j *Job) { j.Found = stored })
	_ = a.st.Update(func(tx *bolt.Tx) error {
		var cur ScanTarget
		if err := getJSON(tx, bTargets, t.ID, &cur); err != nil {
			return nil
		}
		cur.LastJobID = rj.job.ID
		return putJSON(tx, bTargets, cur.ID, cur)
	})
	switch {
	case ctx.Err() != nil:
		return JobCancelled, fmt.Sprintf("已取消，已保存 %d 台", stored)
	case errors.Is(scanErr, context.DeadlineExceeded) || sctx.Err() != nil:
		return JobPartial, fmt.Sprintf("超过扫描时限 %s，已保存 %d 台", a.cfg.Limits.ScanTimeout.D(), stored)
	case scanErr != nil:
		return JobFailed, scanErr.Error()
	}
	return JobSucceeded, fmt.Sprintf("发现 %d 台打印机", stored)
}

// ValidateCIDRs 校验网段并返回主机数。
func ValidateCIDRs(cidrs []string) ([]string, int, error) {
	var clean []string
	for _, c := range cidrs {
		if c = strings.TrimSpace(c); c != "" {
			clean = append(clean, c)
		}
	}
	if len(clean) == 0 {
		return nil, 0, fmt.Errorf("请至少填写一个网段")
	}
	ps, err := discovery.ParsePrefixes(clean)
	if err != nil {
		return nil, 0, err
	}
	hosts, err := discovery.Hosts(ps)
	if err != nil {
		return nil, 0, err
	}
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.String()
		if p.Bits() == p.Addr().BitLen() {
			out[i] = p.Addr().String()
		}
	}
	return out, len(hosts), nil
}
