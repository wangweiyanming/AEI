#!/bin/sh
# AEI Framework 容器入口（aei-core）。
#
# 职责只有两段：
#   1) 首次启动（`<data_dir>/config/aei.yaml` 不存在）先跑 `aei init`：
#      建安装现场（aei.yaml / master.key / SQLite 库迁移）、建首管理员。
#      口令只这一次打印——落进容器日志，部署方必须立刻登录改掉。
#   2) `aei serve` 前台运行。容器里必须显式 `--addr 0.0.0.0`：
#      serve 的缺省监听是 127.0.0.1（本机形态的安全缺省），
#      容器里用它会让端口映射看着通、实际连不上。
#
# 传参进 serve 的环境（由 compose / helm / docker run 注入，见 envnames.go）：
#   AEI_PG_DSN / AEI_REDIS_ADDR / AEI_S3_*（存储与缓存形态选择）
#   AEI_DATA_DIR（数据目录，镜像缺省 /var/lib/aei）
#   AEI_PORT / AEI_LISTEN（安装端口 / 监听地址覆盖）
set -e

DATA_DIR="${AEI_DATA_DIR:-/var/lib/aei}"
PORT="${AEI_PORT:-8080}"
LISTEN="${AEI_LISTEN:-0.0.0.0:${PORT}}"

if [ ! -f "${DATA_DIR}/config/aei.yaml" ]; then
    echo "aei: 未发现安装现场（${DATA_DIR}/config/aei.yaml），执行首次安装——首管理员口令只在本次输出："
    aei init --data-dir "${DATA_DIR}" --noninteractive --port "${PORT}"
fi

exec aei serve --data-dir "${DATA_DIR}" --addr "${LISTEN}"
