# AEI Framework

简体中文 | [English](README_EN.md)

**专家人工智能（Artificial Expert Intelligence, AEI）框架** —— 将通用 AI 大模型的泛化推理能力与专家经验结合，用于快速构建可信赖、可执行、可进化的专家级智能体（AEI Agent）。

当前版本：**V1.0.0**（首个开源版本）

## 核心理念

通用 AI 大模型（LLM）的能力持续快速提升，但仅靠通用大模型难以完成高度细分、高度专业化、需要深厚专家经验的工作。AEI 建立了一套方法与框架，将通用大模型的能力与专家经验结合，形成可独立部署的 AEI Framework，部署后成为 AEI 系统，用户可以在其中创建属于自己的专家级智能体（AEI Agent）。

完整设计文档（中英双语）：[中文版](docs/AEI%20Framework_CN_V1.0.0.md)（[HTML](docs/AEI%20Framework_CN_V1.0.0.html)）｜ [English](docs/AEI%20Framework_EN_V1.0.0.md)（[HTML](docs/AEI%20Framework_EN_V1.0.0.html)）。项目所有文档均同时提供中文与英文版本。

## 框架组成

| 模块 / 分组 | 组件 |
| --- | --- |
| **模块 1：大语言模型（LLM）** | C01–C06：模型网关、模型路由、上下文管理器、提示词、输出解析、内容安全 |
| **模块 2：专家技能（Expertise）** | C07–C13：Expertise 管理器、原始经验库、精华萃取器、经验评估器、专业技能包仓库、Expertise 触发器、Expertise 编辑器 |
| **其他组件** | C14–C33：Agent 创建代理、工作台与门户、开放接口网关、Agent Runtime 执行引擎、记忆、决策链记录、凭据库、审计、租户与隔离、结构化存储、缓存与会话、对象存储、身份与访问、租户与组织、脱敏、多语言、安装与部署管理、Agent 管理等 |

三条核心链路：

1. **萃取经验**：录入（文字 / 语音转文字）→ 归档 → AI 萃取 → AI 排解冲突 → 自动固化；
2. **创建 Agent**：对话式创建（三槽收敛：scenario / materials / output）→ 装配预览 → 确认创建；
3. **工作台问答**：选择 Agent → 提问 → 取任务句柄 → 轮询终态并查看回答。

部署形态默认是 **单机（single）**：单个静态二进制 + SQLite + 本地对象存储，零外部依赖；同时提供 Redis / PostgreSQL / S3 的标准、规模化部署配置（`aei/deploy/`）。

## 快速开始

环境要求：Go 1.26+（构建后端）；Node.js 20+（仅构建前端时需要）。

```bash
cd aei

# 构建（免 cgo 单静态二进制）
go build -o aei.exe ./cmd/aei        # Windows
go build -o aei ./cmd/aei            # Linux / macOS

# 全新安装（single 单机形态）
./aei init --mode single --data-dir ./data --port 8080

# 启动服务
./aei up --data-dir ./data
```

安装完成后访问 `http://127.0.0.1:8080`（管理台 `/admin`、用户站点 `/portal`、工作台 `/workbench`）。首次安装会打印管理员初始口令（只显示一次）。

> 单机形态默认使用内置开发态模型替身（`c01.dev-provider` / `c03.tokenizer`），`aei doctor` 退出码为 1（存在 warning）属于预期；接入真实模型与语音服务可在管理台「服务配置」中配置。

更多命令见 `aei/usage` / `aei help`：`version`、`doctor`、`serve`、`init`、`up`、`upgrade`、`uninstall`、`model`、`storage`、`admin`、`apikey`。

## 开发与测试

```bash
cd aei
go build ./...
go vet ./internal/... ./test/... ./cmd/...
go test ./internal/... -p 3
go test ./test/... ./cmd/...

# 前端（三站点共用组件库，产物内嵌进 siteserver/web）
cd console
npm ci
npm run lint
npm run test:guard
npm run build
```

仓库 CI 配置见 `.github/workflows/ci.yml`。

## 目录结构

```text
docs/                设计文档（中英双语，Markdown + HTML）
aei/                 后端与前端源码
  cmd/               可执行程序（aei / aei-worker / aesign）
  internal/          组件契约与实现（按模块/组件分层）
  console/           三站点前端（React + TypeScript + Vite）
  deploy/            部署配置（Helm / Compose / 安装脚本 / seed）
  migrations/        数据库迁移（SQLite / PostgreSQL）
  i18n/              三语语言资源（简中 / 繁中 / 英文）
  scripts/           构建、打包与验收脚本
  test/              契约面、架构、集成与性能测试
```

## 许可证

本项目采用 Apache License 2.0 开源，详见 [LICENSE](LICENSE)。 Copyright 2026 AEI Framework contributors.
