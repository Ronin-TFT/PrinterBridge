package server

import (
	"embed"
	"io"
	"io/fs"
	"net"
	"net/http"
	"strings"
)

//go:embed static
var staticFS embed.FS

// Handler 返回完整的 HTTP 处理器。
func (a *App) Handler() http.Handler {
	mux := http.NewServeMux()
	api := func(pattern string, lv level, h func(http.ResponseWriter, *http.Request) error) {
		mux.Handle(pattern, a.authed(lv, h))
	}
	open := func(pattern string, h func(http.ResponseWriter, *http.Request) error) {
		mux.Handle(pattern, a.public(h))
	}

	open("GET /api/v1/setup/status", a.hSetupStatus)
	open("POST /api/v1/setup", a.hSetup)
	open("POST /api/v1/auth/login", a.hLogin)
	open("POST /api/v1/auth/logout", a.hLogout)
	api("GET /api/v1/auth/me", levelRead, a.hMe)
	api("PUT /api/v1/auth/password", levelAdmin, a.hPassword)

	api("GET /api/v1/dashboard", levelRead, a.hDashboard)
	api("GET /api/v1/printers", levelRead, a.hPrinters)
	api("POST /api/v1/printers", levelAdmin, a.hAddPrinter)
	api("GET /api/v1/printers/{id}", levelRead, a.hPrinter)
	api("PATCH /api/v1/printers/{id}", levelAdmin, a.hPatchPrinter)
	api("DELETE /api/v1/printers/{id}", levelAdmin, a.hDeletePrinter)
	api("POST /api/v1/printers/{id}/accept-identity", levelAdmin, a.hAcceptIdentity)
	api("POST /api/v1/printers/{id}/poll", levelOperate, a.hPollOne)
	api("GET /api/v1/printers/{id}/tls-trust", levelRead, a.hTrust)
	api("POST /api/v1/printers/{id}/tls-trust/approve", levelAdmin, a.hApproveTrust)
	api("PUT /api/v1/printers/{id}/tls-trust", levelAdmin, a.hSetTrust)
	api("PUT /api/v1/printers/{id}/insecure-auth", levelAdmin, a.hSetInsecureAuth)
	api("GET /api/v1/printers/{id}/history", levelRead, a.hHistory)
	api("POST /api/v1/polls", levelOperate, a.hPollAll)
	api("POST /api/v1/printers/bulk", levelAdmin, a.hBulkPrinters)

	api("GET /api/v1/scan-targets", levelRead, a.hTargets)
	api("POST /api/v1/scan-targets", levelAdmin, a.hCreateTarget)
	api("POST /api/v1/scan-targets/preview", levelAdmin, a.hPreviewTarget)
	api("PUT /api/v1/scan-targets/{id}", levelAdmin, a.hUpdateTarget)
	api("DELETE /api/v1/scan-targets/{id}", levelAdmin, a.hDeleteTarget)
	api("POST /api/v1/scans", levelOperate, a.hScan)
	api("GET /api/v1/network/interfaces", levelAdmin, a.hInterfaces)

	api("GET /api/v1/jobs", levelRead, a.hJobs)
	api("GET /api/v1/jobs/{id}", levelRead, a.hJob)
	api("POST /api/v1/jobs/{id}/cancel", levelOperate, a.hCancelJob)

	api("GET /api/v1/rules", levelRead, a.hRules)
	api("POST /api/v1/rules", levelAdmin, a.hCreateRule)
	api("PUT /api/v1/rules/{id}", levelAdmin, a.hUpdateRule)
	api("DELETE /api/v1/rules/{id}", levelAdmin, a.hDeleteRule)
	api("GET /api/v1/alerts", levelRead, a.hAlerts)
	api("POST /api/v1/alerts/ack", levelOperate, a.hAckAlert)
	api("POST /api/v1/alerts/unack", levelOperate, a.hUnackAlert)
	api("POST /api/v1/alerts/snooze", levelOperate, a.hSnoozeAlert)
	api("POST /api/v1/alerts/unsnooze", levelOperate, a.hUnsnoozeAlert)
	api("GET /api/v1/maintenance", levelRead, a.hMaintWindows)
	api("POST /api/v1/maintenance", levelAdmin, a.hCreateMaint)
	api("PUT /api/v1/maintenance/{id}", levelAdmin, a.hUpdateMaint)
	api("DELETE /api/v1/maintenance/{id}", levelAdmin, a.hDeleteMaint)
	api("GET /api/v1/alert-events", levelRead, a.hAlertEvents)

	api("GET /api/v1/channels", levelAdmin, a.hChannels)
	api("POST /api/v1/channels", levelAdmin, a.hCreateChannel)
	api("PUT /api/v1/channels/{id}", levelAdmin, a.hUpdateChannel)
	api("DELETE /api/v1/channels/{id}", levelAdmin, a.hDeleteChannel)
	api("POST /api/v1/channels/{id}/test", levelAdmin, a.hTestChannel)
	api("GET /api/v1/deliveries", levelAdmin, a.hDeliveries)
	api("GET /api/v1/notify/check", levelAdmin, a.hSetupCheck)

	api("GET /api/v1/settings", levelAdmin, a.hSettings)
	api("PUT /api/v1/settings", levelAdmin, a.hUpdateSettings)
	api("PUT /api/v1/settings/egress", levelAdmin, a.hUpdateEgress)
	api("GET /api/v1/tokens", levelAdmin, a.hTokens)
	api("POST /api/v1/tokens", levelAdmin, a.hCreateToken)
	api("POST /api/v1/tokens/{id}/rotate", levelAdmin, a.hRotateToken)
	api("DELETE /api/v1/tokens/{id}", levelAdmin, a.hDeleteToken)
	api("GET /api/v1/system", levelRead, a.hSystem)

	// 凭据与绑定（第 1 阶段）：只允许管理员登录会话
	api("GET /api/v1/credentials", levelAdmin, a.hCredentials)
	api("POST /api/v1/credentials", levelAdmin, a.hCreateCredential)
	api("PATCH /api/v1/credentials/{id}", levelAdmin, a.hPatchCredential)
	api("DELETE /api/v1/credentials/{id}", levelAdmin, a.hDeleteCredential)
	api("GET /api/v1/credentials/{id}/usage", levelAdmin, a.hCredentialUsage)
	api("POST /api/v1/credentials/{id}/test", levelAdmin, a.hTestCredential)
	api("GET /api/v1/bindings", levelAdmin, a.hBindings)
	api("POST /api/v1/bindings", levelAdmin, a.hCreateBinding)
	api("PATCH /api/v1/bindings/{id}", levelAdmin, a.hPatchBinding)
	api("DELETE /api/v1/bindings/{id}", levelAdmin, a.hDeleteBinding)
	api("GET /api/v1/lockouts", levelAdmin, a.hLockouts)
	api("POST /api/v1/lockouts/reset", levelAdmin, a.hResetLockout)
	api("GET /api/v1/audit", levelAdmin, a.hAudit)
	api("GET /api/v1/trust/pending", levelAdmin, a.hTrustPending)
	api("GET /api/v1/printers/{id}/auth", levelAdmin, a.hPrinterAuth)
	api("POST /api/v1/printers/{id}/auth/ack", levelAdmin, a.hAckIdentity)
	api("POST /api/v1/printers/{id}/auth/engine/approve", levelAdmin, a.hApproveEngine)

	// 指标会被定时抓取：同时最多处理 2 个（包括认证），多余的立即返回 503，数据库卡住时请求不会堆积
	mux.Handle("GET /api/v1/metrics", limitInflight(2, a.authed(levelRead, a.hMetrics)))
	api("GET /api/v1/exports/printers.csv", levelRead, a.hExportPrinters)
	api("GET /api/v1/exports/history.csv", levelRead, a.hExportHistory)

	// 主机客户端（第 4 阶段）：管理接口只允许管理员登录会话
	api("GET /api/v1/agents", levelAdmin, a.hAgents)
	api("POST /api/v1/agents/enroll-codes", levelAdmin, a.hCreateEnrollCode)
	api("DELETE /api/v1/agents/enroll-codes/{id}", levelAdmin, a.hDeleteEnrollCode)
	api("POST /api/v1/agents/{id}/revoke", levelAdmin, a.hRevokeAgent)
	api("POST /api/v1/printers/{id}/approve", levelAdmin, a.hApprovePrinter)
	// 客户端接口：使用客户端密钥（不是 API 令牌），只在服务器直接提供 HTTPS 时启用
	mux.HandleFunc("POST /agent/v1/enroll", a.hAgentEnroll)
	mux.Handle("GET /agent/v1/state", a.agentRoute("state", a.hAgentState))
	mux.Handle("POST /agent/v1/nonce", a.agentRoute("nonce", a.hAgentNonce))
	mux.Handle("POST /agent/v1/report", a.agentRoute("report", a.hAgentReport))
	mux.Handle("POST /agent/v1/gap", a.agentRoute("gap", a.hAgentGap))
	mux.Handle("POST /agent/v1/history", a.agentRoute("history", a.hAgentHistory))
	mux.HandleFunc("/agent/", func(w http.ResponseWriter, r *http.Request) {
		writeAgentErr(w, 404, "not_found", "没有这个接口", 0)
	})

	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, &apiError{Status: 404, Code: "not_found", Message: "没有这个接口"})
	})
	// 存活检查：进程能响应即可，不访问数据库
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "ok\n")
	})
	// 就绪检查：数据库可读、后台循环在运行（升级后的检查、负载均衡、监控用）
	mux.HandleFunc("GET /readyz", a.hReady)
	sub, _ := fs.Sub(staticFS, "static")
	files := http.FileServerFS(sub)
	mux.Handle("GET /assets/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache") // 升级后立即使用新版本
		files.ServeHTTP(w, r)
	}))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		b, _ := fs.ReadFile(sub, "index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write(b)
	})
	return a.secure(mux)
}

// checkHost 只在测试中关闭（httptest 请求的 Host 是 example.com）。
var checkHost = true

// hostAllowed 判断请求的 Host 是否可接受。监听地址是回环地址时只接受回环 IP、localhost 和 *.localhost；
// 其他监听地址不限制（局域网访问可能用任意名称，HTTPS 下 DNS 重绑定会遇到证书错误）。
func (a *App) hostAllowed(host string) bool {
	if !checkHost {
		return true
	}
	lh, _, err := net.SplitHostPort(a.cfg.Server.Listen)
	if err != nil {
		return true
	}
	if ip := net.ParseIP(lh); ip == nil || !ip.IsLoopback() {
		if lh != "localhost" {
			return true
		}
	}
	h := host
	if hh, _, err := net.SplitHostPort(host); err == nil {
		h = hh
	}
	h = strings.ToLower(strings.TrimSuffix(strings.Trim(h, "[]"), "."))
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// secure 添加安全响应头：只允许加载本站资源，禁止被嵌入其他页面。
func (a *App) secure(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; "+
			"connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Referrer-Policy", "no-referrer")
		if a.cfg.TLS() {
			hd.Set("Strict-Transport-Security", "max-age=31536000")
		}
		if !a.hostAllowed(r.Host) {
			// 只监听本机时，Host 必须是本机地址：防止 DNS 重绑定让外部网页把请求发到本机服务
			writeErr(w, &apiError{Status: 421, Code: "host", Message: "请用 127.0.0.1 或 localhost 访问"})
			return
		}
		h.ServeHTTP(w, r)
	})
}
