#!/usr/bin/env bash
# 用 CUPS 自带的 ippeveprinter 模拟 IPP 打印机（每个 testdata/ipp/*.conf 一台，端口从 18631 起递增）。
# 只监听本机（-n localhost），并关闭 DNS-SD 广播（-r off），不会出现在局域网的打印机列表里。
#
# 需要 ippeveprinter：macOS 自带；Debian/Ubuntu 安装 cups-ipp-utils；Fedora 安装 cups-printerapp 或 cups。
# 用法：
#   scripts/sim-ipp.sh                 启动全部，Ctrl+C 结束
#   printerbridge get -ipp-port 18631 127.0.0.1
set -euo pipefail
cd "$(dirname "$0")/.."
command -v ippeveprinter >/dev/null || { echo "没有找到 ippeveprinter（见脚本开头的安装说明）" >&2; exit 1; }

port=${PB_IPP_BASE_PORT:-18631}
pids=()
trap 'kill "${pids[@]}" 2>/dev/null || true' EXIT INT TERM
for conf in testdata/ipp/*.conf; do
  name=$(basename "$conf" .conf)
  spool=$(mktemp -d "${TMPDIR:-/tmp}/pb-ipp-$name.XXXXXX")
  ippeveprinter -r off -n localhost -p "$port" -d "$spool" -a "$conf" "PBTest $name" >"$spool/log" 2>&1 &
  pids+=($!)
  echo "${name}：ipp://localhost:${port}/ipp/print    printerbridge get -ipp-port ${port} 127.0.0.1"
  port=$((port + 1))
done
echo "按 Ctrl+C 结束。"
wait
