# syntax=docker/dockerfile:1
#
# AEI Framework 容器镜像（对应设计文档 6.2.3 标准形态 / 6.9.2 `aei up`）。
#
# 两个构建目标（compose 引用的两张镜像名即由此来）：
#   docker build -f deploy/images/Dockerfile --target core   -t aei-core:dev   .
#   docker build -f deploy/images/Dockerfile --target worker -t aei-worker:dev .
#
# 事实依据（与代码逐条对齐，不写想象接口）：
#   - 依赖全纯 Go（SQLite 走 modernc.org/sqlite、PG 走 lib/pq）⇒ CGO_ENABLED=0
#     静态构建可行，运行层不需要任何编译器；
#   - `aei serve` 缺省监听 127.0.0.1（容器外不可达）⇒ entrypoint 显式
#     `--addr 0.0.0.0:8080`；
#   - 迁移脚本按「可执行文件相邻的 migrations/<方言>」解析（sqlcore/migrate.go
#     的候选布局一）⇒ 镜像把 migrations 与二进制放同一目录，零环境变量命中；
#   - 首次启动须先 `aei init`（装现场 + 首管理员口令），entrypoint 检测
#     `<data_dir>/config/aei.yaml` 不在时执行一次 init，口令只在本次日志输出；
#   - 控制台前端已内嵌（单二进制硬约束），镜像无需额外静态资产。
#
# ⚠ 本 Dockerfile 由无 docker 的开发机编写，语法与层逻辑经过人工核对，
#   `docker build` 真实构建留待有 docker 环境的机器执行（V2.34 已知边界，
#   与 Linux/macOS 真机验证同列）。

# ---------- 构建层 ----------
FROM golang:1.26-alpine AS build
WORKDIR /src

# 先拷依赖清单单独成层：代码改动不重复下载模块。
COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG AEI_VERSION=dev
# 版本注入与发布管线同一口径：main.Version（CLI 自报）+ boot.instVersion
# （迁移目标版本，`schema_migrations` 台账以它为准）。
RUN CGO_ENABLED=0 GOFLAGS=-trimpath go build \
        -ldflags "-s -w -X main.Version=${AEI_VERSION} -X github.com/aei/aei/internal/boot.instVersion=${AEI_VERSION}" \
        -o /out/aei ./cmd/aei \
 && CGO_ENABLED=0 GOFLAGS=-trimpath go build \
        -ldflags "-s -w -X main.Version=${AEI_VERSION}" \
        -o /out/aei-worker ./cmd/aei-worker

# ---------- 运行层（共享准备） ----------
FROM alpine:3.20 AS runtime-base
RUN addgroup -g 10001 -S aei && adduser -u 10001 -S -G aei aei \
 && mkdir -p /var/lib/aei && chown -R aei:aei /var/lib/aei

# 二进制与迁移脚本同目录（exe 相邻布局），scripts 挂到 PATH。
COPY --from=build /out/aei /out/aei-worker /usr/local/bin/
COPY migrations/ /usr/local/bin/migrations/
COPY deploy/images/docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod +x /usr/local/bin/docker-entrypoint.sh

ENV AEI_DATA_DIR=/var/lib/aei
USER aei
WORKDIR /var/lib/aei
VOLUME ["/var/lib/aei"]

# ---------- 目标：aei-core（Web 服务进程） ----------
FROM runtime-base AS core
EXPOSE 8080
ENV AEI_LISTEN=0.0.0.0:8080
HEALTHCHECK --interval=15s --timeout=3s --start-period=10s --retries=5 \
    CMD wget -qO- http://127.0.0.1:8080/api/health >/dev/null || exit 1
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]

# ---------- 目标：aei-worker（异步任务进程骨架） ----------
FROM runtime-base AS worker
ENTRYPOINT ["/usr/local/bin/aei-worker"]
