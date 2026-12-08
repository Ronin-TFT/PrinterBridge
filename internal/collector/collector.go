// Package collector 按优先级组合各采集方式（SNMP → IPP），输出一台打印机的完整快照。
package collector

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/Ronin-TFT/PrinterBridge/internal/collector/ipp"
	"github.com/Ronin-TFT/PrinterBridge/internal/collector/snmp"
	"github.com/Ronin-TFT/PrinterBridge/internal/model"
	"github.com/Ronin-TFT/PrinterBridge/internal/netpolicy"
	"github.com/Ronin-TFT/PrinterBridge/internal/profile"
)

// IPPEndpoint 描述一台打印机的 IPP 服务位置（通常来自 mDNS 广播）。
type IPPEndpoint struct {
	Port int
	Path string // 资源路径，如 "/ipp/print"；空表示依次尝试常见路径
	TLS  bool   // ipps
}

// Options 是采集参数。
type Options struct {
	SNMP       snmp.Config
	IPPTimeout time.Duration
	IPPPort    int
	DisableIPP bool
	// RefreshIPP 要求即使 SNMP 已读全耗材也读取一次 IPP：之前由 IPP 报告的故障（如卡纸）
	// 还没被 IPP 确认解除时，需要 IPP 的新状态才能判断
	RefreshIPP  bool
	DisableSNMP bool
	// DisableEWS 关闭管理网页兜底读取（只有品牌规则启用了 ews 且型号匹配时才会读取）
	DisableEWS bool
	// DeviceTimeout 是单台设备的总采集时间上限（含 SNMP 和 IPP），<=0 表示不限
	DeviceTimeout time.Duration
	// IPPEndpoints 是额外要尝试的 IPP 服务（优先于默认端口）
	IPPEndpoints []IPPEndpoint
	// Profiles 是品牌适配规则；为 nil 时不识别品牌、不做翻译
	Profiles *profile.Registry
	// Policy 不为 nil 时，IPP 请求经过目标地址策略（serve 使用；命令行保持直接访问）
	Policy *netpolicy.Policy

	budget *netpolicy.Budget // 本次采集共享的响应总量预算（Collect 内部设置）

	// SNMPAuth 不为 nil 时，每次使用 SNMP 前调用，决定本次用哪个凭据（serve 用它接入凭据绑定、
	// 失败锁定和身份确认）。返回 *SkipError 表示这次不使用 SNMP（阶段记为跳过）。
	// 返回的 Done 必须在本次 SNMP 使用结束后调用一次：成功读到数据时参数为 nil，否则为错误。
	SNMPAuth func(ctx context.Context, ip string) (SNMPGrant, error)

	// IPPAuth 不为 nil 时，共享队列的匿名请求被要求登录后调用，决定能否发送账号以及经由哪个
	// HTTP 客户端发送（serve 用它接入凭据绑定、失败锁定、身份确认和证书信任）。
	// ip 是本次采集已解析并通过策略检查的队列地址：网段绑定按它匹配，Client 也必须只连接它
	// （同一次采集不重新解析主机名）。
	// 返回 *SkipError 表示这次不发送账号。返回的 Done 必须调用一次，参数为本次请求的结果。
	IPPAuth func(ctx context.Context, ip netip.Addr) (IPPGrant, error)
}

// IPPGrant 是一次被允许的 IPP 账号使用：在 Ctx 内经 Client 发送，结束后调用 Done。
// Client 必须只连接 IPPAuth 收到的地址，并已按信任设置校验 TLS（或管理员明确允许明文 HTTP）。
type IPPGrant struct {
	Ctx    context.Context
	Client *http.Client
	Auth   ipp.BasicAuth
	Done   func(err error)
}

// DefaultOptions 返回默认参数（含内置品牌规则）。
func DefaultOptions() Options {
	return Options{
		SNMP:          snmp.DefaultConfig(),
		IPPTimeout:    3 * time.Second,
		IPPPort:       631,
		DeviceTimeout: 30 * time.Second,
		Profiles:      profile.MustDefault(),
	}
}

// Collect 采集一台打印机。SNMP 数据完整时不再请求 IPP；否则用 IPP 逐个补齐耗材。
// 两者都失败时返回错误。每个阶段的结果记录在返回值的 Stages 中。
func Collect(ctx context.Context, ip string, o Options) (*model.Printer, error) {
	if o.DeviceTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.DeviceTimeout)
		defer cancel()
	}
	var (
		result *model.Printer
		errs   []string
		prof   *profile.Profile
	)
	o.budget = netpolicy.NewBudget(netpolicy.DefaultPollBudget)
	snmpStage := model.StageOutcome{Source: model.SourceSNMP, Outcome: model.OutcomeSkipped, InventoryScope: model.ScopeSNMP}
	ippStage := model.StageOutcome{Source: model.SourceIPP, Outcome: model.OutcomeSkipped, InventoryScope: model.ScopeIPP}

	if !o.DisableSNMP {
		// SNMP 阶段只用总时限的一部分，给 IPP 补数据留出时间
		// 品牌私有 OID 也在这个阶段内读取，不占用 IPP 的预留时间
		snmpCtx, cancelSNMP := SNMPStage(ctx, o)
		g, gerr := grantSNMP(snmpCtx, ip, o)
		var (
			skip     *SkipError
			extraErr error
		)
		switch {
		case errors.As(gerr, &skip):
			snmpStage.Code, snmpStage.Error = skip.Code, skip.Msg
		case gerr != nil:
			snmpStage.Outcome, snmpStage.Error = model.OutcomeFailed, gerr.Error()
			errs = append(errs, "SNMP: "+gerr.Error())
		default:
			v, err := snmp.Collect(g.Ctx, ip, g.Config)
			if err != nil {
				errs = append(errs, "SNMP: "+err.Error())
			}
			// 部分表读取失败时，已读到的数据照常使用
			if v != nil && snmp.IsPrinter(v) {
				result = snmp.Parse(v)
				markSupplies(result.Supplies, model.SourceSNMP, model.ScopeSNMP)
				snmpStage.Outcome, snmpStage.InventoryComplete = model.OutcomeOK, err == nil
				if err != nil {
					snmpStage.Outcome, snmpStage.Error = model.OutcomePartial, err.Error()
				}
				prof = o.Profiles.Match(result)
				if !snmp.IsAuthFailure(err) { // 认证已失败时不再用同一凭据新建连接
					if extraErr = applyExtraOIDs(g.Ctx, ip, g.Config, prof, result); extraErr != nil {
						errs = append(errs, "SNMP 私有 OID: "+extraErr.Error())
					}
				}
				// 先应用品牌规则：规则对耗材颜色、类型的修正要参与下面“是否需要 IPP”和合并的判断
				o.Profiles.Apply(result)
			} else {
				snmpStage.Outcome = model.OutcomeFailed
				if err == nil {
					errs = append(errs, "SNMP: 没有打印机 MIB 数据")
					snmpStage.Error = "没有打印机 MIB 数据"
				} else {
					snmpStage.Error = err.Error()
				}
			}
			// 任何一次明确的认证失败都优先计入（即使之前已读到部分数据）；
			// 否则读到了数据即视为凭据可用（认证成功）
			switch {
			case snmp.IsAuthFailure(err):
				g.Done(err)
			case snmp.IsAuthFailure(extraErr):
				g.Done(extraErr)
			case v != nil:
				g.Done(nil)
			default:
				g.Done(err)
			}
		}
		cancelSNMP()
	}
	snmpOnly := len(errs) // SNMP 阶段产生的错误数
	snmpUsed := result != nil

	snmpPrefers := prof != nil && prof.PreferIPPSupplies
	if !o.DisableIPP && ctx.Err() == nil && (result == nil || NeedIPP(result.Supplies) || snmpPrefers || o.RefreshIPP) {
		r, err := getIPP(ctx, ip, o)
		ippStage.TLS = r.tls
		if err == nil {
			ippStage.Outcome, ippStage.InventoryComplete = model.OutcomeOK, ipp.MarkerInventoryComplete(r.attrs)
			fromIPP := ipp.Parse(r.attrs)
			markSupplies(fromIPP.Supplies, model.SourceIPP, model.ScopeIPP)
			o.Profiles.Apply(fromIPP)
			result = Combine(result, fromIPP, PreferIPP(o.Profiles, result, fromIPP))
			// SNMP 完全没有可用数据、IPP 提供了全部数据时，SNMP 的失败不算“数据不完整”
			if !snmpUsed {
				errs = errs[snmpOnly:]
			}
		} else {
			ippStage.Outcome, ippStage.Error = model.OutcomeFailed, err.Error()
			errs = append(errs, "IPP: "+err.Error())
		}
	}

	if result == nil {
		return nil, &StageError{Err: collectFailure(ctx, errs), Stages: []model.StageOutcome{snmpStage, ippStage}}
	}
	stages := []model.StageOutcome{snmpStage, ippStage}
	// 管理网页兜底：SNMP、IPP 之后仍有主要耗材余量未知时，只对品牌规则启用了 ews 且型号匹配的机器读取。
	// 它是可选阶段：失败只记录在阶段结果中，不影响在线状态和数据完整度
	if !o.DisableEWS && ctx.Err() == nil && NeedIPP(result.Supplies) {
		if pr := o.Profiles.Match(result); pr != nil && pr.EWS != nil && pr.EWS.Enabled && pr.EWS.ModelMatches(result.Model) {
			stages = append(stages, runEWS(ctx, ip, o, pr, result))
		}
	}
	result.IP = ip
	result.CollectedAt = time.Now()
	result.Stages = stages
	o.Profiles.Apply(result)
	// 任何请求过的数据没读全（如告警表超时、偏好的 IPP 刷新失败）都记为不完整，
	// 不只看耗材是否齐全
	if len(errs) > 0 {
		result.CollectError = strings.Join(errs, "；")
	}
	return result, nil
}

// SNMPGrant 是一次被允许的 SNMP 使用：在 Ctx 内用 Config 访问，结束后调用 Done。
type SNMPGrant struct {
	Ctx    context.Context
	Config snmp.Config
	Done   func(err error)
}

// SkipError 表示本次不使用某个阶段，Code 为机器可读原因。
type SkipError struct {
	Code string
	Msg  string
}

func (e *SkipError) Error() string { return e.Msg }

// grantSNMP 取得一次 SNMP 使用许可；没有 SNMPAuth 时直接使用 o.SNMP。
func grantSNMP(ctx context.Context, ip string, o Options) (SNMPGrant, error) {
	if o.SNMPAuth == nil {
		return SNMPGrant{Ctx: ctx, Config: o.SNMP, Done: func(error) {}}, nil
	}
	return o.SNMPAuth(ctx, ip)
}

// StageError 是没有任何可用数据时的采集错误，同时带上各阶段的结果
// （例如匿名 TLS 握手看到的证书，即使随后的请求失败也需要记录）。
type StageError struct {
	Err    error
	Stages []model.StageOutcome
}

func (e *StageError) Error() string { return e.Err.Error() }
func (e *StageError) Unwrap() error { return e.Err }

// collectFailure 生成“没有任何可用数据”时的错误；保留取消/超时的错误类型，
// 命令行据此区分“被中断”和“设备失败”。
func collectFailure(ctx context.Context, errs []string) error {
	if ctx.Err() != nil {
		errs = append(errs, ctx.Err().Error())
	}
	if len(errs) == 0 {
		errs = append(errs, "没有可用的采集方式")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", strings.Join(errs, "；"), err)
	}
	return errors.New(strings.Join(errs, "；"))
}

// markSupplies 标记耗材的数值来源和清单范围。
func markSupplies(ss []model.Supply, src model.Source, scope string) {
	for i := range ss {
		ss[i].Source, ss[i].Scope = src, scope
	}
}

// Queue 是一个共享打印队列（如 CUPS 的 ipp://主机:631/printers/队列名）。
type Queue struct {
	Scheme string // http / https
	Host   string
	Port   int
	Path   string // 精确路径，原样使用
}

// CollectQueue 读取一个共享打印队列：只用 IPP、只访问给定的精确路径，
// 不尝试默认路径，也不对所在主机做 SNMP 或其他请求。请求经过目标地址策略。
func CollectQueue(ctx context.Context, q Queue, o Options) (*model.Printer, error) {
	if o.DeviceTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.DeviceTimeout)
		defer cancel()
	}
	pol := o.Policy
	if pol == nil {
		pol = &netpolicy.Policy{}
	}
	stage := model.StageOutcome{Source: model.SourceIPP, Outcome: model.OutcomeFailed, InventoryScope: model.ScopeIPP}
	origin := netpolicy.Origin{Scheme: q.Scheme, Host: q.Host, Port: q.Port}
	fail := func(err error) error {
		stage.Error = err.Error()
		return &StageError{Err: collectFailure(ctx, []string{"IPP: " + err.Error()}), Stages: []model.StageOutcome{stage}}
	}
	sess, err := pol.NewSession(ctx, origin, o.IPPTimeout, anonTransport(q.Scheme == "https"))
	if err != nil {
		return nil, fail(err)
	}
	defer sess.Transport.CloseIdleConnections()
	c := ipp.NewClient(o.IPPTimeout)
	c.Session, c.Paths = sess, []string{q.Path}
	c.Budget = netpolicy.NewBudget(netpolicy.DefaultPollBudget)
	attrs, err := c.GetPrinterAttributes(ctx, q.Host)
	// 即使请求失败（如需要登录返回 401），握手时看到的证书也要记录，供管理员审批
	if c.PeerSPKI != "" {
		stage.TLS = []model.TLSSeen{{Origin: origin.String(), SPKI: c.PeerSPKI}}
	}
	if err != nil && ipp.IsAuthError(err) && o.IPPAuth != nil && ctx.Err() == nil {
		// 匿名读取被要求登录：经认证闸门取得账号后，只用一次带账号的请求重试
		stage.Auth = true
		attrs, err = authQueue(ctx, q, o, sess.Origin, sess.IP)
		var skip *SkipError
		if errors.As(err, &skip) {
			stage.Code = skip.Code
		}
	}
	if err != nil {
		return nil, fail(err)
	}
	p := ipp.Parse(attrs)
	markSupplies(p.Supplies, model.SourceIPP, model.ScopeIPP)
	stage.Outcome, stage.InventoryComplete = model.OutcomeOK, ipp.MarkerInventoryComplete(attrs)
	p.IP = q.Host
	p.CollectedAt = time.Now()
	p.Stages = []model.StageOutcome{stage}
	o.Profiles.Apply(p)
	return p, nil
}

// AuthQueue 直接用 o.IPPAuth 给出的账号读取队列属性（不先做匿名请求），用于测试凭据。
func AuthQueue(ctx context.Context, q Queue, o Options) (ipp.Attributes, error) {
	if o.IPPAuth == nil {
		return nil, errors.New("没有提供账号")
	}
	pol := o.Policy
	if pol == nil {
		pol = &netpolicy.Policy{}
	}
	origin := netpolicy.Origin{Scheme: q.Scheme, Host: q.Host, Port: q.Port}
	ip, err := pol.Resolve(ctx, origin)
	if err != nil {
		return nil, err
	}
	return authQueue(ctx, q, o, origin, ip)
}

// authQueue 用闸门给出的账号和客户端读取队列属性。
func authQueue(ctx context.Context, q Queue, o Options, origin netpolicy.Origin, ip netip.Addr) (ipp.Attributes, error) {
	g, err := o.IPPAuth(ctx, ip)
	if err != nil {
		return nil, err
	}
	c := ipp.NewClient(o.IPPTimeout)
	c.Session = &netpolicy.Session{Origin: origin, IP: ip, Client: g.Client}
	c.Paths = []string{q.Path}
	c.Budget = netpolicy.NewBudget(netpolicy.DefaultPollBudget)
	auth := g.Auth
	c.Auth = &auth
	attrs, err := c.GetPrinterAttributes(g.Ctx, q.Host)
	g.Done(err)
	return attrs, err
}

// anonTransport 返回匿名读取用的传输层。HTTPS 时不校验证书：匿名请求不发送任何凭据，
// 证书指纹另行记录，用于以后发送凭据前由管理员审批。
func anonTransport(https bool) *http.Transport {
	tr := &http.Transport{}
	if https {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // 见上方说明
	}
	return tr
}

// SNMPStage 返回 SNMP 阶段的上下文：启用 IPP 且有总时限时，预留 IPP 所需时间
// （至少两次 IPP 超时，但不超过剩余时间的一半）。
func SNMPStage(ctx context.Context, o Options) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok || o.DisableIPP {
		return context.WithCancel(ctx)
	}
	remain := time.Until(deadline)
	reserve := min(2*o.IPPTimeout, remain/2)
	return context.WithDeadline(ctx, deadline.Add(-reserve))
}

type ippResult struct {
	attrs ipp.Attributes
	tls   []model.TLSSeen // 按 origin 去重
}

func (r *ippResult) addTLS(t model.TLSSeen) {
	for i := range r.tls {
		if r.tls[i].Origin == t.Origin {
			r.tls[i] = t
			return
		}
	}
	r.tls = append(r.tls, t)
}

// getIPP 先尝试 mDNS 广播的服务位置，再尝试默认端口。
// 设置了 Policy 时，每个服务位置都经过目标地址策略。
func getIPP(ctx context.Context, ip string, o Options) (ippResult, error) {
	port := o.IPPPort
	if port <= 0 {
		port = 631
	}
	eps := append(append([]IPPEndpoint{}, o.IPPEndpoints...), IPPEndpoint{Port: port})
	var (
		lastErr error
		res     ippResult
	)
	tried := map[IPPEndpoint]bool{}
	for _, ep := range eps {
		if tried[ep] {
			continue
		}
		tried[ep] = true
		c := ipp.NewClient(o.IPPTimeout)
		c.Port, c.TLS, c.Budget = ep.Port, ep.TLS, o.budget
		if ep.Path != "" {
			c.Paths = ipp.WithPath(ep.Path)
		}
		origin := netpolicy.Origin{Scheme: "http", Host: ip, Port: ep.Port}
		if ep.TLS {
			origin.Scheme = "https"
		}
		if o.Policy != nil {
			sess, err := o.Policy.NewSession(ctx, origin, o.IPPTimeout, anonTransport(ep.TLS))
			if err != nil {
				lastErr = err
				continue
			}
			c.Session = sess
		}
		attrs, err := c.GetPrinterAttributes(ctx, ip)
		if c.Session != nil {
			c.Session.Transport.CloseIdleConnections()
		}
		// 每个 HTTPS 地址的证书都要记录（第一个地址可能返回 401，第二个才成功）
		if c.PeerSPKI != "" {
			res.addTLS(model.TLSSeen{Origin: origin.String(), SPKI: c.PeerSPKI})
		}
		if err == nil {
			res.attrs = attrs
			return res, nil
		}
		lastErr = err
		if ctx.Err() != nil || errors.Is(err, netpolicy.ErrBudgetExhausted) {
			break
		}
	}
	return res, lastErr
}

// supplyFamily 把耗材类型归为 "toner"、"ink"，其他返回空串。
func supplyFamily(t string) string {
	switch t {
	case "toner", "tonerCartridge":
		return "toner"
	case "ink", "inkCartridge", "inkRibbon", "solidWax", "ribbonWax":
		return "ink"
	}
	return ""
}

// isMarker 判断耗材是否是墨粉/墨水这类“需要看余量”的主要耗材。
// 类型未知（空、other、unknown）但有颜色的，保守地当作主要耗材。
func isMarker(s model.Supply) bool {
	if supplyFamily(s.Type) != "" {
		return true
	}
	switch s.Type {
	case "", "other", "unknown":
		return s.Color != ""
	}
	return false
}

// IsMarker 判断是否是主要耗材（墨粉 / 墨水），不含鼓、废粉盒等。
func IsMarker(s model.Supply) bool { return isMarker(s) }

// compatible 判断两个主要耗材的类型是否可能指同一个东西（任一方类型未知时视为兼容）。
func compatible(a, b model.Supply) bool {
	fa, fb := supplyFamily(a.Type), supplyFamily(b.Type)
	return fa == "" || fb == "" || fa == fb
}

// colorsAgree：颜色相同，或至少一方没有标明颜色。
func colorsAgree(a, b string) bool { return a == "" || b == "" || a == b }

// NeedIPP 判断是否还需要用 IPP 补充：没有耗材，或任一主要耗材余量未知。
func NeedIPP(ss []model.Supply) bool {
	if len(ss) == 0 {
		return true
	}
	for _, s := range ss {
		if isMarker(s) && s.Percent < 0 {
			return true
		}
	}
	return false
}

// PreferIPP 决定合并时是否偏好 IPP 的耗材数值。规则（实时采集和离线解析共用）：
// 以 SNMP 身份命中的品牌规则为准；SNMP 没有命中任何品牌时，再看 IPP 身份命中的规则。
func PreferIPP(reg *profile.Registry, fromSNMP, fromIPP *model.Printer) bool {
	if fromSNMP != nil {
		if b := reg.Match(fromSNMP); b != nil {
			return b.PreferIPPSupplies
		}
	}
	if fromIPP != nil {
		if b := reg.Match(fromIPP); b != nil {
			return b.PreferIPPSupplies
		}
	}
	return false
}

// Combine 合并 SNMP 与 IPP 的结果（任一可为 nil）。实时采集和离线解析共用这一逻辑。
// 其他字段以 SNMP 为准，缺失的用 IPP 补齐；耗材合并规则见 mergeSupplies。
func Combine(fromSNMP, fromIPP *model.Printer, preferIPP bool) *model.Printer {
	if fromSNMP == nil {
		return fromIPP
	}
	if fromIPP == nil {
		return fromSNMP
	}
	supplies := mergeSupplies(fromSNMP.Supplies, fromIPP.Supplies, preferIPP)
	out := Merge(fromSNMP, fromIPP)
	out.Supplies = supplies
	return out
}

// mergeSupplies 合并耗材列表：
//   - SNMP 没有耗材时直接用 IPP 的；
//   - 两边都只有一个主要耗材且类型兼容时（黑白机常见，SNMP 的名称可能不带颜色），直接配对；
//   - 否则按“颜色相同 + 类型兼容”为每个需要补值的 SNMP 主要耗材找 IPP 候选，候选恰好一个时才采用，
//     有歧义时宁可保持未知，也不猜；
//   - SNMP 中某个主要耗材余量未知、或 preferIPP 为 true 时才用 IPP 的数值；
//   - IPP 中颜色在 SNMP 主要耗材里没有出现过的主要耗材，追加到结果中（例如 SNMP 只读到了黑色）。
func mergeSupplies(sn, ip []model.Supply, preferIPP bool) []model.Supply {
	if len(sn) == 0 {
		return ip
	}
	out := make([]model.Supply, len(sn))
	copy(out, sn)

	var snM, ipM []int
	for i, s := range out {
		if isMarker(s) {
			snM = append(snM, i)
		}
	}
	for j, t := range ip {
		if isMarker(t) {
			ipM = append(ipM, j)
		}
	}
	used := map[int]bool{}
	take := func(i, j int) {
		used[j] = true
		t := ip[j]
		if t.Percent < 0 || (out[i].Percent >= 0 && !preferIPP) {
			return
		}
		s := &out[i]
		s.Level, s.Capacity, s.Unit = t.Level, t.Capacity, t.Unit
		s.Percent, s.Note = t.Percent, t.Note
		if t.Source != "" {
			s.Source = t.Source // 存在性仍以 SNMP 清单为准（Scope 不变），数值来自 IPP
		}
		if s.Color == "" {
			s.Color = t.Color
		}
	}

	if len(snM) == 1 && len(ipM) == 1 && compatible(out[snM[0]], ip[ipM[0]]) &&
		colorsAgree(out[snM[0]].Color, ip[ipM[0]].Color) {
		take(snM[0], ipM[0])
	} else {
		// 先算出所有可能的配对，只采用双向都唯一的（SNMP 这一行只对得上这一个 IPP 耗材，
		// 这个 IPP 耗材也只对得上这一行），与列表顺序无关
		cands := map[int][]int{} // SNMP 行 → IPP 候选
		rev := map[int][]int{}   // IPP 行 → SNMP 候选
		for _, i := range snM {
			if out[i].Color == "" {
				continue
			}
			for _, j := range ipM {
				if ip[j].Color == out[i].Color && compatible(out[i], ip[j]) {
					cands[i] = append(cands[i], j)
					rev[j] = append(rev[j], i)
				}
			}
		}
		for _, i := range snM {
			if c := cands[i]; len(c) == 1 && len(rev[c[0]]) == 1 {
				take(i, c[0])
			}
		}
	}

	snColors := map[string]bool{}
	for _, i := range snM {
		snColors[out[i].Color] = true
	}
	for _, j := range ipM {
		if !used[j] && ip[j].Color != "" && !snColors[ip[j].Color] {
			out = append(out, ip[j])
		}
	}
	return out
}

// Merge 合并两份快照：base 中已有的字段优先，缺失的字段用 extra 补齐（耗材列表为空时整体采用 extra 的）。
func Merge(base, extra *model.Printer) *model.Printer {
	if base == nil {
		return extra
	}
	if extra == nil {
		return base
	}
	fill := func(dst *string, src string) {
		if *dst == "" {
			*dst = src
		}
	}
	fill(&base.IP, extra.IP)
	fill(&base.MAC, extra.MAC)
	fill(&base.Hostname, extra.Hostname)
	fill(&base.Vendor, extra.Vendor)
	fill(&base.Model, extra.Model)
	fill(&base.Serial, extra.Serial)
	fill(&base.Location, extra.Location)
	fill(&base.SysObjectID, extra.SysObjectID)
	fill(&base.Description, extra.Description)
	if base.Status == model.StatusUnknown || base.Status == "" {
		base.Status = extra.Status
	}
	if base.PageCount == 0 {
		base.PageCount = extra.PageCount
	}
	if len(base.Supplies) == 0 {
		base.Supplies = extra.Supplies
	}
	// 先取出两边的原始告警，再修改显示用的告警列表，避免翻译后的文本混进原始告警
	baseRaw, extraRaw := rawAlerts(base), rawAlerts(extra)
	seen := map[string]bool{}
	for _, a := range base.Alerts {
		seen[a] = true
	}
	for _, a := range extra.Alerts {
		if !seen[a] {
			base.Alerts = append(base.Alerts, a)
			seen[a] = true
		}
	}
	// 原始告警同样合并；一方还没应用过品牌规则（RawAlerts 为空）时用它的 Alerts 作为原始告警
	rawSeen := map[string]bool{}
	base.RawAlerts = baseRaw
	for _, a := range base.RawAlerts {
		rawSeen[a] = true
	}
	for _, a := range extraRaw {
		if !rawSeen[a] {
			base.RawAlerts = append(base.RawAlerts, a)
			rawSeen[a] = true
		}
	}
	for _, f := range extra.Faults {
		base.AddFault(f)
	}
	for _, r := range extra.FaultReports {
		base.AddFaultReport(r.Source, r.Faults)
	}
	for _, s := range extra.Sources {
		base.AddSource(s)
	}
	for _, port := range extra.OpenPorts {
		found := false
		for _, q := range base.OpenPorts {
			found = found || q == port
		}
		if !found {
			base.OpenPorts = append(base.OpenPorts, port)
		}
	}
	return base
}

func rawAlerts(p *model.Printer) []string {
	if p.RawAlerts != nil {
		return p.RawAlerts
	}
	return append([]string(nil), p.Alerts...)
}

// applyExtraOIDs 读取品牌规则中的私有 OID，只补齐标准 MIB 缺失的字段。失败时忽略。
func applyExtraOIDs(ctx context.Context, ip string, cfg snmp.Config, prof *profile.Profile, p *model.Printer) error {
	if prof == nil {
		return nil
	}
	e := prof.ExtraOIDs
	// 只请求标准 MIB 没有读到的字段
	var oids []string
	for _, f := range []struct {
		oid     string
		missing bool
	}{{e.Model, p.Model == ""}, {e.Serial, p.Serial == ""}, {e.PageCount, p.PageCount == 0}} {
		if f.oid != "" && f.missing {
			oids = append(oids, strings.TrimPrefix(f.oid, "."))
		}
	}
	if len(oids) == 0 {
		return nil
	}
	v, err := snmp.GetScalars(ctx, ip, cfg, oids...)
	// 出错时也使用已经返回的值
	if v != nil {
		ApplyExtraVars(prof, v, p)
	}
	return err
}

// ApplyExtraVars 把私有 OID 的值填入快照（离线解析 dump 文件时也会用到）。
func ApplyExtraVars(prof *profile.Profile, v snmp.Vars, p *model.Printer) {
	if prof == nil {
		return
	}
	e := prof.ExtraOIDs
	if e.Model != "" && p.Model == "" {
		p.Model = v.Str(strings.TrimPrefix(e.Model, "."))
	}
	if e.Serial != "" && p.Serial == "" {
		p.Serial = v.Str(strings.TrimPrefix(e.Serial, "."))
	}
	if e.PageCount != "" && p.PageCount == 0 {
		if n, ok := v.Int(strings.TrimPrefix(e.PageCount, ".")); ok && n > 0 {
			p.PageCount = n
		}
	}
}

// AnonSerial 不带任何凭据，通过 IPP 读取设备序列号（发送凭据前核对设备身份用）。
// 读不到时返回空串。
func AnonSerial(ctx context.Context, ip string, o Options) string {
	if o.DisableIPP {
		return ""
	}
	o.budget = netpolicy.NewBudget(netpolicy.DefaultPollBudget)
	r, err := getIPP(ctx, ip, o)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(ipp.Parse(r.attrs).Serial)
}
