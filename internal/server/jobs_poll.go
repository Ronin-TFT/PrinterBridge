package server

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// runPoll 轮询清单中的打印机（或指定的几台）。
func (a *App) runPoll(ctx context.Context, rj *runningJob) (string, string) {
	var recs []PrinterRecord
	err := a.st.View(func(tx *bolt.Tx) error {
		if len(rj.job.PrinterIDs) > 0 {
			// 指定了打印机：按 ID 直接读取，不遍历整个清单（停用的也照常轮询，已归档或已删除的跳过）
			seen := map[string]bool{}
			for _, id := range rj.job.PrinterIDs {
				if seen[id] {
					continue
				}
				seen[id] = true
				var p PrinterRecord
				if err := getJSON(tx, bPrinters, id, &p); err != nil {
					if errors.Is(err, ErrNotFound) {
						continue
					}
					return err
				}
				if !p.Archived {
					recs = append(recs, p)
				}
			}
			return nil
		}
		all, err := listJSON[PrinterRecord](tx, bPrinters)
		if err != nil {
			return err
		}
		for _, p := range all {
			if !p.Archived && p.Enabled {
				recs = append(recs, p)
			}
		}
		return nil
	})
	if err != nil {
		return JobFailed, err.Error()
	}
	s, err := a.settings()
	if err != nil {
		return JobFailed, err.Error()
	}
	ippFaults, err := a.printersWithIPPFaults()
	if err != nil {
		return JobFailed, err.Error()
	}
	co, err := a.collectOptions(s)
	if err != nil {
		return JobFailed, "读取 SNMP 设置失败：" + err.Error()
	}
	rj.update(func(j *Job) { j.Total, j.Phase = len(recs), "collect" })

	jobs := make(chan PrinterRecord)
	var wg sync.WaitGroup
	var mu sync.Mutex
	failed, saveFailed := 0, 0 // 读取失败 / 结果没能保存（如磁盘已满）
	for w := 0; w < a.cfg.Limits.PollWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for rec := range jobs {
				var (
					p   *model.Printer
					err error
				)
				ep := endpointOf(&rec)
				if ep.Kind != EndpointNetwork && ep.Kind != EndpointIPPQueue {
					// 客户端上报的队列不由服务器主动读取
					rj.update(func(j *Job) { j.Done++ })
					continue
				}
				// 另一条通道正在读取这台打印机时等它读完（全部轮询和指定轮询可以同时运行）
				release, ok := a.lockDevice(ctx, rec.ID)
				if !ok {
					return
				}
				fps := &fpRecorder{}
				started := time.Now()
				switch ep.Kind {
				case EndpointNetwork:
					pco := co
					pco.SNMPAuth = a.snmpHook(rec.ID, co, fps)
					pco.RefreshIPP = ippFaults[rec.ID]
					p, err = a.dev.Collect(ctx, ep.IP, pco)
				case EndpointIPPQueue:
					qco := co
					qco.IPPAuth = a.ippHook(rec.ID, "", co, fps)
					p, err = a.dev.CollectQueue(ctx, ep.Queue(), qco)
				}
				if ctx.Err() != nil {
					release()
					return // 取消不算设备故障，不记录
				}
				a.met.collected(ep.Kind, err == nil, time.Since(started))
				obs := Observation{PrinterID: rec.ID, Address: rec.Address, At: a.now(), Policy: fps.list()}
				if err != nil {
					obs.Err = err.Error()
					var se *collector.StageError
					if errors.As(err, &se) {
						obs.Stages = se.Stages
					}
				} else {
					obs.Snapshot = p
				}
				_, ierr := a.Ingest(obs)
				release()
				if ierr != nil {
					a.log.Error("保存轮询结果失败", "ip", rec.Address, "err", ierr)
				}
				mu.Lock()
				if err != nil {
					failed++
				}
				if ierr != nil {
					saveFailed++
				}
				mu.Unlock()
				rj.update(func(j *Job) {
					j.Done++
					if err == nil && ierr == nil {
						j.Found++
					} else {
						j.Failed++
					}
				})
			}
		}()
	}
feed:
	for _, r := range recs {
		select {
		case jobs <- r:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	switch {
	case ctx.Err() != nil:
		return JobCancelled, "已取消"
	case saveFailed > 0:
		msg := fmt.Sprintf("%d 台的结果没能保存（磁盘已满或数据库出错？请查看服务器日志）", saveFailed)
		if failed > 0 {
			msg += fmt.Sprintf("；另有 %d 台读取失败", failed)
		}
		if saveFailed == len(recs) {
			return JobFailed, msg
		}
		return JobPartial, msg
	case failed > 0:
		return JobPartial, fmt.Sprintf("%d 台中有 %d 台读取失败", len(recs), failed)
	}
	return JobSucceeded, fmt.Sprintf("已读取 %d 台", len(recs))
}
