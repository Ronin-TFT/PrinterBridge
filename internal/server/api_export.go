package server

import (
	"encoding/csv"
	"net/http"
	"strconv"
	"strings"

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

func (a *App) hExportHistory(w http.ResponseWriter, r *http.Request) error {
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
	_ = cw.Write([]string{"IP", "打印机", "耗材", "时间", "余量%", "第几次更换"})
	for _, p := range recs {
		if p.Archived || (only != "" && p.ID != only) {
			continue
		}
		for _, sl := range p.Slots {
			pts, err := a.st.History(p.ID, sl.ID, from, to, 0)
			if err != nil {
				return err
			}
			for _, pt := range pts {
				pct := ""
				if pt.Percent >= 0 {
					pct = strconv.Itoa(pt.Percent)
				}
				_ = cw.Write([]string{p.Address, csvCell(p.Name()), csvCell(sl.Name), pt.T.Local().Format("2006-01-02 15:04"), pct, strconv.Itoa(pt.Generation)})
			}
		}
	}
	cw.Flush()
	return nil
}
