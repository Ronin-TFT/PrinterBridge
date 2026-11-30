#!/usr/bin/env bash
# 用 snmpsim 把 testdata/snmprec 下的每个文件模拟成一台打印机。
# community 名称 = 文件名（不含 .snmprec），例如：
#   PB_COMMUNITY=pantum-mono printerbridge get -snmp-port 1161 -no-ipp 127.0.0.1
set -euo pipefail
cd "$(dirname "$0")/.."
VENV=.venv
if [ ! -x "$VENV/bin/snmpsim-command-responder" ]; then
  python3 -m venv "$VENV"
  "$VENV/bin/pip" install -q snmpsim pysmi
fi
exec "$VENV/bin/snmpsim-command-responder" \
  --data-dir=testdata/snmprec \
  --agent-udpv4-endpoint=127.0.0.1:1161 \
  --cache-dir="${TMPDIR:-/tmp}/printerbridge-snmpsim"
