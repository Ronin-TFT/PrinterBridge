package server

import (
	"slices"

	bolt "go.etcd.io/bbolt"

	"github.com/Ronin-TFT/PrinterBridge/internal/model"
)

// printersWithIPPFaults 返回有故障告警还等着 IPP 确认解除的打印机（见 collector.Options.RefreshIPP）。
// 告警状态很少，每次轮询开始时读一遍即可。
func (a *App) printersWithIPPFaults() (map[string]bool, error) {
	out := map[string]bool{}
	err := a.st.View(func(tx *bolt.Tx) error {
		states, err := listJSON[AlertState](tx, bAlerts)
		if err != nil {
			return err
		}
		for _, s := range states {
			if slices.Contains(s.Evidence, string(model.SourceIPP)) {
				out[s.PrinterID] = true
			}
		}
		return nil
	})
	return out, err
}
