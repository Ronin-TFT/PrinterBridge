package server

import (
	"time"
)

// 网页界面的 JSON 接口按资源分文件：api_printers.go、api_jobs.go、api_targets.go、api_alerts.go、
// api_channels.go、api_settings.go、api_credentials.go 等；路由表在 web.go。

// Version 由 main 包在启动时设置。
var Version = "dev"

var startedAt = time.Now()
