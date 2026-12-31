# AEI Framework —— 统一入口（CI 与本地使用同一套，见设计文档 6.11.4）
#
# 免 cgo 是硬要求：make build 必须能在 CGO_ENABLED=0 下完成，
# 否则单机形态的"单二进制、零依赖分发"不成立。

SHELL := /bin/bash
GO ?= go
# Python 解释器：CI（Linux）上是 python3，本机（Windows）上通常只有 python。
# 不写死 python3——写死之后在 Windows 本机直接 127。
PYTHON ?= $(shell command -v python3 2>/dev/null || command -v python 2>/dev/null || echo python3)
GOPROXY ?= https://goproxy.cn,direct
export GOPROXY

BINARY := aei
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo v1.0.0)
# 两个注入点：main.Version（`aei version`）与 boot.instVersion（安装台账）。
LDFLAGS := -s -w -X main.Version=$(VERSION) -X github.com/aei/aei/internal/boot.instVersion=$(VERSION)
BUILD_ENV := CGO_ENABLED=0

.PHONY: all generate generate.check build test test.contract test.i18n test.cover test.cover.l2 test.cover.platform lint fmt vet \
        migrate.new sbom bundle clean doctor arch bench bench.spec bench.gate bench.cache console

all: fmt vet build test

## generate：由 api/proto 与 api/openapi 生成代码（生成物一律不入库人工修改）
generate:
	@echo ">> buf generate（api/proto）"
	@command -v buf >/dev/null 2>&1 && buf generate || echo "buf 未安装，跳过"
	@echo ">> oapi-codegen（api/openapi）"
	@command -v oapi-codegen >/dev/null 2>&1 && echo "oapi-codegen 已就绪" || echo "oapi-codegen 未安装，跳过"

## generate.check：CI 重跑生成并 git diff，非空即失败
generate.check: generate
	@git diff --exit-code -- api/ || (echo "生成物已过期，请提交 make generate 的结果" && exit 1)

## build：静态单二进制（SQLite 用纯 Go 驱动，故可免 cgo）
build:
	$(BUILD_ENV) $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o build/$(BINARY) ./cmd/aei
	$(BUILD_ENV) $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o build/aei-worker ./cmd/aei-worker
	@echo ">> 产物：build/$(BINARY) build/aei-worker（CGO_ENABLED=0）"

## test：单元 + 契约 + 架构依赖方向
test: test.arch
	$(GO) test ./internal/... ./test/... -count=1

## test.contract：对同一契约的每个 impl 跑同一套用例
test.contract:
	$(GO) test ./test/contract/... -count=1 -v -run Contract

## test.arch：编译期依赖方向检查（5.2.1：只向下；禁止 import 其他组件的 impl）
test.arch:
	$(GO) test ./test/arch/... -count=1

## test.i18n：语言资源一致性门禁（6.13.3 术语三项 + 6.13.4 覆盖度与繁简）
##
## 与代码覆盖率无关，它校验的是**资源**：清单与磁盘一致、键集一致、占位符一致、
## 术语与术语表一致、覆盖度与状态一致、繁体未经机械转换。
## 这几项必须能变红——注入缺陷时若仍全绿，等于没有门禁。
test.i18n:
	$(GO) test ./test/i18n/... -count=1 -v

## test.cover：L0+L1 覆盖率门禁（6.11.6：语句覆盖 ≥ 90%）
##
## 必须用 scripts/cover.py 的"按块取并集"口径：`go test ./... -coverpkg=...`
## 会对每个测试包分别打印它对全量的覆盖率（多份 5%~12% 的假低值），不是并集。
test.cover:
	$(PYTHON) scripts/cover.py --scope l0l1 --gate 90

## test.cover.l2：L2 基础能力覆盖率门禁（6.11.6：其余组件 ≥ 80%）
test.cover.l2:
	$(PYTHON) scripts/cover.py --scope l2 --gate 80

## test.cover.platform：平台层整层覆盖率门禁（V2.22 起 10 个包全部计入分母）
##   6.11.6 的 80% 严格说只约束组件；平台层因 preflight 判"能不能启动"、
##   locator 判"引用指向哪里"、logx 串 TraceID，而整层自守 80%
##   V2.22 之前 scope 里只有 preflight，其余五包被一条过期的欠账记录挡在分母外
test.cover.platform:
	$(PYTHON) scripts/cover.py --scope platform --gate 80

## test.cover.report：只看报表，不做门禁
test.cover.report:
	$(PYTHON) scripts/cover.py --scope l0l1
	$(PYTHON) scripts/cover.py --scope l2
	$(PYTHON) scripts/cover.py --scope platform

## bench：全量基准（6.11.6 九项基线的执行者 + C61 延迟分布）
##   `make bench` 出数字（ns/op，剖析与趋势用）；
##   `make bench.gate` 按基线判死（CI 用，超基线 20% 即失败）。
bench: bench.spec bench.cache

## bench.spec：6.11.6 九项基线的 Benchmark（剖析用；判死走 bench.gate）
bench.spec:
	$(GO) test ./test/bench -run '^$$' -bench=. -benchmem

## bench.gate：九项基线判定（CI 任务）。容差 = 基线 +20%，与文档 6.11.6 一致。
##   本机（开发机）噪声大，默认不判死；`make bench.gate` 才把 AEI_BENCH_ENFORCE 打开。
##   反向验证用 AEI_BENCH_SCALE 缩放阈值，证明这道门会红（见 docs 6.11.6）。
bench.gate:
	AEI_BENCH_ENFORCE=1 $(GO) test ./test/bench -run TestPerformanceBaselines -count=1 -v

## bench.cache：C61 缓存与队列基准（6.1.1 四项判据里的"性能"维度）
##   默认后端为进程内 miniredis，结果可复现、可进 CI；
##   要测真实 Redis 时：AEI_BENCH_REDIS_ADDR=host:port make bench.cache
bench.cache:
	$(GO) test ./internal/storage/cache/impl/redis -run '^$$' -bench=. -benchtime=2000x

lint: fmt vet
	@command -v golangci-lint >/dev/null 2>&1 && golangci-lint run ./... || echo "golangci-lint 未安装，已跳过"

fmt:
	$(GO) fmt ./...

vet:
	$(GO) vet ./...

## migrate.new name=<x>：生成一对迁移脚本（前向 + 回滚，见 6.6.6）
migrate.new:
	@test -n "$(name)" || (echo "用法：make migrate.new name=xxx" && exit 1)
	@./scripts/migrate-new.sh "$(name)"

## sbom：产出 SBOM（SPDX + CycloneDX）与依赖许可报告（6.10.4）
sbom:
	@command -v syft >/dev/null 2>&1 && syft dir:. -o spdx-json=build/sbom.spdx.json || echo "syft 未安装，跳过"
	@command -v syft >/dev/null 2>&1 && syft dir:. -o cyclonedx-json=build/sbom.cdx.json || true
	$(GO) list -m -json all > build/deps.json
	@echo ">> build/deps.json（依赖清单）"

## bundle：离线交付包（6.9.5）
bundle: build
	@./scripts/bundle.sh "$(VERSION)"

## console：构建三站点前端并复制进 siteserver 的 embed 目录（单二进制硬约束）
##
## 产物落在 internal/delivery/siteserver/web——go:embed 只认编译时同包目录下的文件，
## 所以「构建」与「内嵌」之间必须有这一步复制；没有 dist 时如实保留占位页，不伪造。
##
## lint 查的是「代码里不许出现面向用户的字面量」，test:guard 查的是
## 「等待有没有上限、取消能不能当场结束」——后者是黑盒 BUG-04 的判据，
## 只能跑真实现在 src/lib/api.ts 上，所以放在构建之前。
console:
	cd console && npm run lint && npm run test:guard && npm run build
	rm -rf internal/delivery/siteserver/web
	cp -r console/dist internal/delivery/siteserver/web
	@echo ">> 前端产物已内嵌：internal/delivery/siteserver/web"

doctor:
	$(GO) run ./cmd/aei doctor

clean:
	rm -rf build
