package server

import (
	"encoding/csv"
	"net/http"
	"strconv"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// csvCell 防止 Excel 把以 = + - @ 开头的内容当作公式执行。
func csvCell(s string) string {
	t := strings.TrimLeft(s, "  ")
	if t != "" && strings.ContainsRune("=+-@\t\r\n", rune(t[0])) {
		return "'" + s
	}
	return s
}

var reachNames = map[string]string{ReachReachable: "在线", ReachUnreachable: "无法连接", ReachUnknown: "未知"}

func csvWriter(w http.ResponseWriter, name string) *csv.Writer {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	_, _ = w.Write([]byte{0xEF, 0xBB, 0xBF}) // UTF-8 BOM，Excel 打开中文不乱码
	return csv.NewWriter(w)
}

func (a *App) hExportPrinters(w http.ResponseWriter, r *http.Request) error {
	ps, err := a.listPrinters()
	if err != nil {
		return err
	}
	cw := csvWriter(w, "printers-"+a.now().Format("20060102")+".csv")
	_ = cw.Write([]string{"IP", "名称", "分组", "品牌", "型号", "位置", "序列号", "连接", "总页数", "耗材", "余量%", "备注", "告警", "上次成功采集"})
	for _, p := range ps {
		base := []string{p.Address, csvCell(p.Name), csvCell(p.Group), csvCell(p.Vendor), csvCell(p.Model), csvCell(p.Location),
			csvCell(p.Serial), reachNames[p.Reachability], strconv.FormatInt(p.PageCount, 10)}
		tail := []string{csvCell(strings.Join(p.Alerts, "；")), p.LastSuccessAt}
		if len(p.Supplies) == 0 {
			_ = cw.Write(append(append(append([]string{}, base...), "", "", ""), tail...))
			continue
		}
		for _, s := range p.Supplies {
			pct := ""
			if s.Percent >= 0 {
				pct = strconv.Itoa(s.Percent)
			}
			_ = cw.Write(append(append(append([]string{}, base...), csvCell(s.Name), pct, csvCell(s.Note)), tail...))
		}
	}
	cw.Flush()
	return nil
}

// maxExportTime 是一次历史导出的最长时间（每批数据写出后延长写入期限，但不超过它）。
const maxExportTime = 30 * time.Minute

func (a *App) hExportHistory(w http.ResponseWriter, r *http.Request) error {
	// 每个登录用户或令牌同时只能有一个导出；令牌的导出总数另有上限，
	// 管理员登录的导出不占这个名额（几个慢速读取的令牌不能挡住管理员）
	p := who(r)
	key := ""
	switch {
	case p != nil && p.user != nil:
		key = "user:" + p.user.ID
	case p != nil && p.api != nil:
		key = "token:" + p.api.ID
	}
	if _, busy := a.exportsBy.LoadOrStore(key, true); busy {
		return &apiError{Status: 429, Code: "busy", Message: "你已有一个导出正在进行，请等它完成"}
	}
	defer a.exportsBy.Delete(key)
	if p == nil || p.user == nil {
		select {
		case a.exports <- struct{}{}:
			defer func() { <-a.exports }()
		default:
			return &apiError{Status: 429, Code: "busy", Message: "正在进行的导出太多，请稍后再试"}
		}
	}
	days := parseDays(r, 30, 365)
	to := a.now()
	from := to.AddDate(0, 0, -days)
	var recs []PrinterRecord
	if err := a.st.View(func(tx *bolt.Tx) error {
		var err error
		recs, err = listJSON[PrinterRecord](tx, bPrinters)
		return err
	}); err != nil {
		return err
	}
	only := r.URL.Query().Get("printer")
	cw := csvWriter(w, "supply-history-"+a.now().Format("20060102")+".csv")
	// 服务器的写入超时是 60 秒；大的导出每写出一批就延长期限，总时长不超过 maxExportTime
	rc, deadline := http.NewResponseController(w), time.Now().Add(maxExportTime)
	_ = cw.Write([]string{"IP", "打印机", "耗材", "时间", "余量%", "第几次更换"})
	for _, p := range recs {
		if p.Archived || (only != "" && p.ID != only) {
			continue
		}
		for _, sl := range p.Slots {
			// 分批读取、边读边写；客户端断开（写入失败）或请求取消时停止
			err := a.st.EachHistory(r.Context(), p.ID, sl.ID, from, to, 1000, func(pts []HistoryPoint) error {
				for _, pt := range pts {
					pct := ""
					if pt.Percent >= 0 {
						pct = strconv.Itoa(pt.Percent)
					}
					if err := cw.Write([]string{p.Address, csvCell(p.Name()), csvCell(sl.Name), pt.T.Local().Format("2006-01-02 15:04"), pct, strconv.Itoa(pt.Generation)}); err != nil {
						return err
					}
				}
				cw.Flush()
				if err := cw.Error(); err != nil {
					return err
				}
				if next := time.Now().Add(time.Minute); next.Before(deadline) {
					_ = rc.SetWriteDeadline(next)
				}
				return nil
			})
			if err != nil {
				a.log.Warn("导出历史中断", "err", err)
				return nil // 响应已经开始写出，无法再返回错误页面
			}
		}
	}
	cw.Flush()
	return nil
}
