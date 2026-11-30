//go:build !windows

package agent

import "errors"

// EnumLocalPrinters 只在 Windows 上可用。
func EnumLocalPrinters() ([]WinPrinter, error) {
	return nil, errors.New("winspool 只在 Windows 上可用")
}
