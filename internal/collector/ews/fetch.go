package ews

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/Ronin-TFT/PrinterBridge/internal/netpolicy"
)

// MaxPageBytes 是单个页面的大小上限（解码后）。
const MaxPageBytes = 2 << 20

// StatusError 表示页面返回了非 200 的 HTTP 状态。
type StatusError struct {
	Path   string
	Status int
}

func (e *StatusError) Error() string { return fmt.Sprintf("%s 返回 HTTP %d", e.Path, e.Status) }

// Page 是读取并解析过的页面（dump 使用）。
type Page struct {
	Path   string
	Format string
	Root   *Node
	Bytes  int
}

// Result 是一次读取的结果。
type Result struct {
	Readings []Reading
	Pages    []Page
	// Complete：所有页面的结构都与规则相符（见 PageConfig.Extract），可以作为完整的耗材清单
	Complete bool
}

// Code 返回错误的机器可读分类：limit（超过上限）、http_status、timeout、error。
func Code(err error) string {
	var se *StatusError
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrLimit), errors.Is(err, netpolicy.ErrTooLarge):
		return "limit"
	case errors.As(err, &se):
		return "http_status"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	}
	return "error"
}

// Run 依次读取配置中的页面（只发 GET，不带自定义请求头），解析并提取耗材。
// base 是 scheme://主机:端口，client 必须已限制只能连接该目标（见 netpolicy.Session）。
// 任何一个页面失败或超过上限，整个结果作废（返回错误，Pages 中保留已读取的页面供诊断）。
func Run(ctx context.Context, c *Config, client *http.Client, base string, budget *netpolicy.Budget, scope string) (Result, error) {
	res := Result{Complete: true}
	for i := range c.Pages {
		pg := &c.Pages[i]
		root, n, err := fetchPage(ctx, client, base, pg.Path, pg.Format, budget)
		if err != nil {
			return Result{Pages: res.Pages}, err
		}
		res.Pages = append(res.Pages, Page{Path: pg.Path, Format: pg.Format, Root: root, Bytes: n})
		rs, complete, err := pg.Extract(ctx, root, scope)
		if err != nil {
			return Result{Pages: res.Pages}, err
		}
		res.Readings = append(res.Readings, rs...)
		res.Complete = res.Complete && complete
	}
	return res, nil
}

// FetchPage 读取并解析一个页面（dump 使用）。路径要先通过 CheckPath。
func FetchPage(ctx context.Context, client *http.Client, base, path, format string, budget *netpolicy.Budget) (Page, error) {
	if err := CheckPath(path); err != nil {
		return Page{}, err
	}
	root, n, err := fetchPage(ctx, client, base, path, format, budget)
	return Page{Path: path, Format: format, Root: root, Bytes: n}, err
}

func fetchPage(ctx context.Context, client *http.Client, base, path, format string, budget *netpolicy.Budget) (*Node, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, &StatusError{Path: path, Status: resp.StatusCode}
	}
	if budget == nil {
		budget = netpolicy.NewBudget(netpolicy.DefaultPollBudget)
	}
	body, err := budget.Read(resp.Body, MaxPageBytes)
	if err != nil {
		return nil, 0, fmt.Errorf("%s：%w", path, err)
	}
	root, err := Parse(ctx, format, body)
	if err != nil {
		return nil, len(body), fmt.Errorf("%s：%w", path, err)
	}
	return root, len(body), nil
}
