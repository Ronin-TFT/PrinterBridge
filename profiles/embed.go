// Package profiles 内嵌品牌适配规则（*.yaml），编译进可执行文件。
// 规则格式见本目录下的 README.md。
package profiles

import "embed"

// FS 包含本目录下的全部 YAML 规则。
//
//go:embed *.yaml
var FS embed.FS
