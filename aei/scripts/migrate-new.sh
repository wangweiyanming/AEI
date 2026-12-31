#!/usr/bin/env bash
# 生成一对迁移脚本（前向 + 回滚）——6.6.6：每个迁移必须配回滚脚本。
set -euo pipefail

NAME="${1:-}"
if [ -z "$NAME" ]; then
  echo "用法：make migrate.new name=<x>" >&2
  exit 1
fi

next() {
  local dir="$1"
  local last
  last=$(ls "$dir"/*.up.sql 2>/dev/null | tail -1 | xargs -r basename | cut -d_ -f1)
  if [ -z "$last" ]; then echo "0001"; else printf "%04d" $((10#$last + 1)); fi
}

for d in migrations/sqlite migrations/postgres; do
  mkdir -p "$d"
  v=$(next "$d")
  up="$d/${v}_${NAME}.up.sql"
  down="$d/${v}_${NAME}.down.sql"
  [ -e "$up" ] && { echo "$up 已存在" >&2; exit 1; }
  printf -- '-- %s（前向）\n' "$NAME" > "$up"
  printf -- '-- %s（回滚）\n' "$NAME" > "$down"
  echo "已生成：$up"
  echo "已生成：$down"
done
