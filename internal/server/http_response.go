package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// apiError 是返回给前端的错误。
type apiError struct {
	Status  int
	Code    string
	Message string
	Field   string
}

func (e *apiError) Error() string { return e.Message }

func badRequest(field, format string, a ...any) *apiError {
	return &apiError{Status: 400, Code: "invalid", Message: fmt.Sprintf(format, a...), Field: field}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeData(w http.ResponseWriter, status int, v any) {
	writeJSON(w, status, map[string]any{"data": v})
}

func writeErr(w http.ResponseWriter, err error) {
	writeAPIErr(w, toAPIError(err))
}

func writeAPIErr(w http.ResponseWriter, ae *apiError) {
	writeJSON(w, ae.Status, map[string]any{"error": map[string]string{"code": ae.Code, "message": ae.Message, "field": ae.Field}})
}

// handlerErr 写出处理器返回的错误。内部错误不把技术细节（路径、底层报错）返回给浏览器，
// 只给一个编号，详细原因连同编号写入服务器日志，方便对照排查。
func (a *App) handlerErr(w http.ResponseWriter, r *http.Request, err error) {
	ae := toAPIError(err)
	if ae.Code == "internal" {
		id := newID("req")
		a.log.Error("请求处理失败", "request_id", id, "method", r.Method, "path", r.URL.Path, "err", truncate(err.Error(), 500))
		ae = &apiError{Status: 500, Code: "internal", Message: "服务器内部错误（编号 " + id + "），详细原因已记录在服务器日志中"}
		w.Header().Set("X-Request-ID", id)
	}
	writeAPIErr(w, ae)
}

func toAPIError(err error) *apiError {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
	case errors.Is(err, ErrNotFound):
		ae = &apiError{Status: 404, Code: "not_found", Message: "找不到该记录"}
	case errors.Is(err, ErrConflict):
		ae = &apiError{Status: 409, Code: "conflict", Message: err.Error()}
	case errors.Is(err, ErrQueueFull):
		ae = &apiError{Status: 429, Code: "busy", Message: err.Error()}
	default:
		ae = &apiError{Status: 500, Code: "internal", Message: "服务器内部错误"}
	}
	return ae
}

// decode 严格解析 JSON 请求体（最大 1 MB，不认识的字段报错）。
func decode(r *http.Request, v any) error {
	ct := r.Header.Get("Content-Type")
	if !strings.HasPrefix(ct, "application/json") {
		return &apiError{Status: 415, Code: "content_type", Message: "请求体必须是 JSON"}
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return badRequest("", "请求格式错误：%v", err)
	}
	return nil
}

func parseDays(r *http.Request, def, maxDays int) int {
	var d int
	if _, err := fmt.Sscanf(r.URL.Query().Get("days"), "%d", &d); err != nil || d <= 0 {
		return def
	}
	return min(d, maxDays)
}

func since(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// pageLimit 读取分页参数 limit（默认 def，最大 max）。
func pageLimit(r *http.Request, def, max int) int {
	var n int
	if _, err := fmt.Sscanf(r.URL.Query().Get("limit"), "%d", &n); err != nil || n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}
