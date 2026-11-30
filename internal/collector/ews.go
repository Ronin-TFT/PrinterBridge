package collector

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ews"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/netpolicy"
	"github.com/Ronin-TFT/PrinterBridge/internal/profile"
)

// EWSStageTimeout 是管理网页阶段的时间上限（同时受单台设备总时限约束）。
const EWSStageTimeout = 5 * time.Second

// runEWS 读取管理网页并补齐 result 中余量未知或缺失的耗材。
func runEWS(ctx context.Context, ip string, o Options, pr *profile.Profile, result *model.Printer) model.StageOutcome {
	scope := model.ScopeEWSPrefix + pr.ID
	st := model.StageOutcome{Source: model.SourceEWS, Outcome: model.OutcomeFailed, InventoryScope: scope}
	ctx, cancel := context.WithTimeout(ctx, EWSStageTimeout)
	defer cancel()
	origin := netpolicy.Origin{Scheme: "http", Host: ip, Port: pr.EWS.Port}
	var sess *netpolicy.Session
	if o.Policy != nil {
		var err error
		if sess, err = o.Policy.NewSession(ctx, origin, EWSStageTimeout, &http.Transport{}); err != nil {
			st.Error, st.Code = SanitizeError(err.Error()), "denied"
			return st
		}
	} else {
		sess = netpolicy.DirectSession(origin, EWSStageTimeout)
	}
	defer sess.Transport.CloseIdleConnections()
	budget := o.budget
	if budget == nil {
		budget = netpolicy.NewBudget(netpolicy.DefaultPollBudget)
	}
	res, err := ews.Run(ctx, pr.EWS, sess.Client, origin.String(), budget, scope)
	if err != nil {
		st.Error, st.Code = SanitizeError(err.Error()), ews.Code(err)
		return st
	}
	applied, dropped := FillFromEWS(result, res.Readings)
	// 有读数因歧义被丢弃时，这次快照里不能体现管理网页上的全部耗材：不算完整读取，
	// 否则之前由管理网页加入的耗材会被误判为“已不存在”
	// 页面结构与规则不符（如返回了错误提示）时同样不算完整
	st.Outcome, st.InventoryComplete = model.OutcomeOK, res.Complete && dropped == 0
	if applied > 0 {
		result.AddSource(model.SourceEWS)
	}
	return st
}

var errURLRe = regexp.MustCompile(`(?i)\b(https?|ipps?)://[^\s"']+`)

// SanitizeError 处理要保存或显示的错误文本：去掉网址中的账号、查询参数和片段，并截断。
func SanitizeError(s string) string {
	s = errURLRe.ReplaceAllStringFunc(s, func(u string) string {
		if i := strings.IndexAny(u, "?#"); i >= 0 {
			u = u[:i]
		}
		if i := strings.Index(u, "://"); i >= 0 {
			rest := u[i+3:]
			host := rest
			if j := strings.IndexByte(rest, '/'); j >= 0 {
				host = rest[:j]
			}
			if k := strings.LastIndexByte(host, '@'); k >= 0 {
				u = u[:i+3] + rest[k+1:]
			}
		}
		return u
	})
	s = strings.ToValidUTF8(s, "�")
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300]) + "…"
	}
	return s
}

// FillFromEWS 用管理网页读到的耗材补齐 p：
//   - 写了 slot 的读数对应原始名称相同的已有耗材；否则按“颜色 + 类型兼容”在主要耗材中找唯一对应项；
//   - 对应项只在余量未知时才被填入数值（名称、颜色、清单范围保持不变）；
//   - 没有任何对应项的读数作为新耗材加入（清单范围为 ews:<规则>）；写了 slot 却找不到对应项的丢弃；
//   - 有歧义时丢弃，宁可保持未知也不重复、不猜：多个候选、多个读数指向同一项，或读数之间可能是
//     同一个耗材（slot 相同；或颜色相同、类型兼容——与匹配已有耗材用同一套兼容规则）。
//
// 返回填入或加入的数量，以及因歧义或无法对应而丢弃的数量（丢弃时这份清单不能算完整读取）。
func FillFromEWS(p *model.Printer, rs []ews.Reading) (applied, dropped int) {
	// 读数之间的歧义
	amb := make([]bool, len(rs))
	for i := range rs {
		for j := i + 1; j < len(rs); j++ {
			a, b := rs[i], rs[j]
			same := false
			switch {
			case a.Slot != "" || b.Slot != "":
				same = strings.EqualFold(strings.TrimSpace(a.Slot), strings.TrimSpace(b.Slot))
			default:
				same = a.Supply.Color == b.Supply.Color && compatible(a.Supply, b.Supply)
			}
			if same {
				amb[i], amb[j] = true, true
			}
		}
	}
	const drop, add = -2, -1
	target := make([]int, len(rs))
	hits := map[int]int{}
	for i, r := range rs {
		target[i] = drop
		if amb[i] {
			continue
		}
		var cands []int
		for j, s := range p.Supplies {
			raw := s.RawName
			if raw == "" {
				raw = s.Name
			}
			switch {
			case r.Slot != "":
				if strings.EqualFold(strings.TrimSpace(raw), strings.TrimSpace(r.Slot)) {
					cands = append(cands, j)
				}
			case isMarker(s) && colorsAgree(s.Color, r.Supply.Color) && compatible(s, r.Supply):
				cands = append(cands, j)
			}
		}
		switch {
		case len(cands) == 1:
			target[i] = cands[0]
			hits[cands[0]]++
		case len(cands) == 0 && r.Slot == "" && r.Supply.Color != "":
			target[i] = add
		}
	}
	for i, r := range rs {
		switch t := target[i]; {
		case t == add:
			p.Supplies = append(p.Supplies, r.Supply)
			applied++
		case t >= 0 && hits[t] == 1:
			s := &p.Supplies[t]
			if s.Percent >= 0 || r.Supply.Percent < 0 {
				continue // 已有余量（或读数也未知）：这个耗材由已有清单表示
			}
			s.Level, s.Capacity, s.Unit = r.Supply.Level, r.Supply.Capacity, r.Supply.Unit
			s.Percent, s.Note, s.Source = r.Supply.Percent, r.Supply.Note, model.SourceEWS
			applied++
		default:
			dropped++
		}
	}
	return applied, dropped
}
