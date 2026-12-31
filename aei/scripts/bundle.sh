# !/usr/bin/env bash
# 离线交付包：单二进制 + 迁移脚本 + 许可证与 SBOM。
set -euo pipefail

VERSION="${1:-dev}"
OUT="build/aei-bundle-${VERSION}"
rm -rf "$OUT"
mkdir -p "$OUT"/{bin,migrations,docs}

cp build/aei "$OUT"/bin/ 2>/dev/null || echo "缺少 build/aei，请先 make build"
cp build/aei-worker "$OUT"/bin/ 2>/dev/null || true
cp -r migrations/. "$OUT"/migrations/
cp LICENSE NOTICE "$OUT"/ 2>/dev/null || true
cp build/sbom.spdx.json "$OUT"/ 2>/dev/null || true
cp build/sbom.cdx.json "$OUT"/ 2>/dev/null || true

cat > "$OUT"/INSTALL.md <<'MD'
# AEI 离线部署

1. 解压后进入目录
2. 初始化：./bin/aei init
3. **补第二个管理员**：./bin/aei admin --username <账号>
   投放标准规则集的起草人与审批人必须**都持有 tenant_admin 且不是同一人**。
   第一个管理员由 init 建出（口令打印一次）；门户「注册」产出的是 operator，
   **不能审批规则集**——注册完直接投放会停在 RSM-403-001（未授权）。
4. 投放标准规则集与工具：./bin/aei seed --drafter <起草人> --approver <账号>
5. 启动：./bin/aei serve
6. 自检：./bin/aei doctor（「标准规则集（C27）」应显示 生效 5/5）
7. 升级：./bin/aei upgrade；异常时 ./bin/aei rollback
MD

tar -czf "${OUT}.tar.gz" -C build "$(basename "$OUT")"
echo "离线交付包：${OUT}.tar.gz"
