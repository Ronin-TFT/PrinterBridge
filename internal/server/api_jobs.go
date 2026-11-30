package server

import (
	"net/http"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/discovery"
)

func (a *App) hPollOne(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	p, err := a.getPrinter(id)
	if err != nil {
		return err
	}
	if endpointOf(&p).Kind == EndpointAgentQueue {
		return &apiError{Status: 409, Code: "agent_queue", Message: "这台打印机由客户端定时上报，服务器不能主动读取"}
	}
	job, err := a.Enqueue(Job{Kind: JobPoll, Trigger: "manual", Key: "poll:" + id, PrinterIDs: []string{id}})
	if err != nil {
		return err
	}
	writeData(w, 202, job)
	return nil
}

// hPollAll 轮询全部打印机；请求体带 printer_ids 时只轮询这几台（客户端上报的队列跳过）。
func (a *App) hPollAll(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		PrinterIDs []string `json:"printer_ids"`
	}
	// 没有请求体时轮询全部；有请求体时按 JSON 解析（缺少 Content-Type 会报错，不会误轮询全部）
	if r.ContentLength != 0 {
		if err := decode(r, &req); err != nil {
			return err
		}
	}
	if req.PrinterIDs != nil {
		ids, skipped, err := a.selectedPollIDs(req.PrinterIDs)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return badRequest("printer_ids", "选中的打印机都不能由服务器轮询（客户端上报的队列或已移除）")
		}
		job, err := a.Enqueue(Job{Kind: JobPoll, Trigger: "manual", Key: pollKey(ids), PrinterIDs: ids})
		if err != nil {
			return err
		}
		writeData(w, 202, map[string]any{"job": job, "skipped": skipped})
		return nil
	}
	job, err := a.Enqueue(Job{Kind: JobPoll, Trigger: "manual", Key: "poll:all"})
	if err != nil {
		return err
	}
	writeData(w, 202, job)
	return nil
}

func (a *App) hScan(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		TargetID string `json:"target_id"`
	}
	if err := decode(r, &req); err != nil {
		return err
	}
	var t ScanTarget
	if err := a.st.View(func(tx *bolt.Tx) error { return getJSON(tx, bTargets, req.TargetID, &t) }); err != nil {
		return err
	}
	job, err := a.Enqueue(Job{Kind: JobScan, Trigger: "manual", Key: "scan:" + t.ID, TargetID: t.ID})
	if err != nil {
		return err
	}
	writeData(w, 202, job)
	return nil
}

func (a *App) hInterfaces(w http.ResponseWriter, r *http.Request) error {
	subs, err := discovery.LocalSubnetDetails("")
	if err != nil {
		return err
	}
	out := []map[string]any{}
	for _, s := range subs {
		out = append(out, map[string]any{"interface": s.Iface, "prefix": s.Prefix.String(), "full": s.Full.String(), "narrowed": s.Narrowed()})
	}
	writeData(w, 200, out)
	return nil
}

func (a *App) hJobs(w http.ResponseWriter, r *http.Request) error {
	jobs, err := a.ListJobs(pageLimit(r, 50, 200), r.URL.Query().Get("before"), r.URL.Query().Get("before_at"))
	if err != nil {
		return err
	}
	if jobs == nil {
		jobs = []Job{}
	}
	writeData(w, 200, jobs)
	return nil
}

func (a *App) hJob(w http.ResponseWriter, r *http.Request) error {
	j, err := a.GetJob(r.PathValue("id"))
	if err != nil {
		return err
	}
	writeData(w, 200, j)
	return nil
}

func (a *App) hCancelJob(w http.ResponseWriter, r *http.Request) error {
	if err := a.CancelJob(r.PathValue("id")); err != nil {
		return err
	}
	writeData(w, 202, map[string]any{"cancelling": true})
	return nil
}
