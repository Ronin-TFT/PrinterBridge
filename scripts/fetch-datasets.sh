#!/usr/bin/env bash
# 下载公开的打印机 SNMP 录制数据，用于回归测试和本地模拟。
#
# 数据来自 LibreNMS 项目的测试用例（GPL-3.0），许可证与本项目（Apache-2.0）不同，
# 因此不随仓库分发：本脚本按 testdata/datasets/librenms.lock 中固定的提交和 SHA-256
# 下载到 testdata/external/librenms/（已在 .gitignore 中忽略），校验不通过的文件会被删除。
#
# 用法：
#   scripts/fetch-datasets.sh            下载（已存在且校验通过的文件跳过）
#   go test ./internal/datasets/         下载后自动运行数据集回归测试
set -euo pipefail
cd "$(dirname "$0")/.."

LOCK=testdata/datasets/librenms.lock
OUT=testdata/external/librenms
mkdir -p "$OUT"

if command -v sha256sum >/dev/null 2>&1; then
  sha() { sha256sum "$1" | cut -d' ' -f1; }
else
  sha() { shasum -a 256 "$1" | cut -d' ' -f1; }
fi

commit=$(awk '$1 == "commit" { print $2 }' "$LOCK")
case "$commit" in
  [0-9a-f]*) ;;
  *) echo "lock 文件缺少 commit 行" >&2; exit 1 ;;
esac

ok=0 fail=0
while read -r want name; do
  case "$want" in ''|'#'*|commit) continue ;; esac
  case "$name" in
    */*|.*|'') echo "跳过非法文件名：$name" >&2; continue ;;
  esac
  dst="$OUT/$name"
  if [ -f "$dst" ] && [ "$(sha "$dst")" = "$want" ]; then
    ok=$((ok + 1)); continue
  fi
  rm -f "$dst" # 校验不通过的旧文件先删除，下载失败时也不会留下不可信的数据
  tmp="$dst.part"
  if curl -fsSL --retry 2 -o "$tmp" \
      "https://raw.githubusercontent.com/librenms/librenms/$commit/tests/snmpsim/$name" \
     && [ "$(sha "$tmp")" = "$want" ]; then
    mv "$tmp" "$dst"; ok=$((ok + 1))
  else
    rm -f "$tmp"; fail=$((fail + 1)); echo "下载或校验失败：$name" >&2
  fi
done < "$LOCK"

echo "完成：$ok 个可用，$fail 个失败。数据在 $OUT/"
[ "$fail" -eq 0 ]
