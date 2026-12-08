package server

import (
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

var keyFaultRuleAdded = []byte("fault_rule_added")

// migrateFaultRule 给旧版本升级上来的数据库补上设备故障规则（只做一次：管理员之后删掉也不会再加）。
// 收离线告警的人同样需要知道卡纸、缺纸，所以每条启用的离线规则对应一条故障规则，沿用它的分组和通知渠道
// （按楼栋分别通知的配置不会因此把别的楼栋的故障发过来）；没有启用的离线规则时加一条不发通知的默认规则。
func migrateFaultRule(tx *bolt.Tx, now time.Time) error {
	meta := tx.Bucket(bMeta)
	if meta.Get(keyFaultRuleAdded) != nil {
		return nil
	}
	rules, err := listJSON[Rule](tx, bRules)
	if err != nil {
		return err
	}
	var add []Rule
	for _, r := range rules {
		if r.Kind == RuleFault {
			return meta.Put(keyFaultRuleAdded, []byte("1")) // 新安装已经带有
		}
		if r.Kind == RuleOffline && r.Enabled {
			f := DefaultFaultRule()
			f.ChannelIDs = append([]string(nil), r.ChannelIDs...)
			f.Groups = append([]string(nil), r.Groups...)
			if len(r.Groups) > 0 {
				f.Name = truncate(f.Name+"·"+strings.Join(r.Groups, "、"), 64)
			}
			add = append(add, f)
		}
	}
	if len(add) == 0 {
		add = []Rule{DefaultFaultRule()}
	}
	// 不受“最多 maxRules 条”的限制（那是给手动添加规则的）：升级必须完整，否则部分打印机没有故障告警
	for _, f := range add {
		f.Revision = 1
		if err := putJSON(tx, bRules, f.ID, f); err != nil {
			return err
		}
		if err := addAudit(tx, now, "system", "rule.create", f.ID, "升级后新增默认规则："+f.Name); err != nil {
			return err
		}
	}
	return meta.Put(keyFaultRuleAdded, []byte("1"))
}
