# AEI Framework

[简体中文](README.md) | English

**Artificial Expert Intelligence (AEI) Framework** — combines the generalized reasoning capability of general-purpose large AI models with expert experience, to rapidly build trustworthy, executable, and evolvable expert-level agents (AEI Agent).

Current version: **V1.0.0** (first open-source release)

## Philosophy

The capabilities of general-purpose large AI models (LLMs) keep improving rapidly, yet general-purpose models alone can hardly accomplish work that is highly specialized, highly domain-specific, and dependent on deep expert experience. AEI establishes a methodology and framework that combines the capabilities of general-purpose LLMs with expert experience, forming a deployable AEI Framework. Once deployed it becomes an AEI System, in which users can create their own expert-level agents (AEI Agent).

Full design documentation (bilingual): [Chinese](docs/AEI%20Framework_CN_V1.0.0.md) ([HTML](docs/AEI%20Framework_CN_V1.0.0.html)) | [English](docs/AEI%20Framework_EN_V1.0.0.md) ([HTML](docs/AEI%20Framework_EN_V1.0.0.html)). All project documentation is provided in both Chinese and English.

## Composition

| Module / Group | Components |
| --- | --- |
| **Module 1: LLM** | C01–C06: Model Gateway, Model Router, Context Manager, Prompt, Output Parser, Content Safety |
| **Module 2: Expertise** | C07–C13: Expertise Manager, Raw Experience Store, Essence Distiller, Experience Evaluator, Skill Package Repository, Expertise Trigger, Expertise Editor |
| **Other components** | C14–C33: Agent Creation Proxy, Workbench & Portal, Open API Gateway, Agent Runtime Execution Engine, Memory, Decision Chain Recorder, Credential Vault, Audit, Tenant & Isolation, Structured Storage, Cache & Session Store, Object Storage, Identity & Access, Tenant & Organization Management, Data Masking, Localization, Installer & Deployment Manager, Agent Manager, etc. |

Three core flows:

1. **Extract Expertise**: entry (text / speech-to-text) → archive → AI distillation → AI conflict resolution → auto-solidification;
2. **Create Agent**: conversational creation (three-slot convergence: scenario / materials / output) → assembly preview → confirm creation;
3. **Workbench Q&A**: select Agent → ask → get task handle → poll terminal state and view the answer.

The default deployment mode is **single**: one static binary + SQLite + local object storage, with zero external dependencies; standard and scale deployment configurations for Redis / PostgreSQL / S3 are also provided (`aei/deploy/`).

## Quick Start

Requirements: Go 1.26+ (to build the backend); Node.js 20+ (only needed to build the front end).

```bash
cd aei

# Build (cgo-free single static binary)
go build -o aei.exe ./cmd/aei        # Windows
go build -o aei ./cmd/aei            # Linux / macOS

# Fresh installation (single mode)
./aei init --mode single --data-dir ./data --port 8080

# Start the service
./aei up --data-dir ./data
```

After installation, open `http://127.0.0.1:8080` (admin console `/admin`, user portal `/portal`, workbench `/workbench`). The initial administrator passphrase is printed once during the first installation.

> Single mode uses the built-in dev-mode model substitutes (`c01.dev-provider` / `c03.tokenizer`) by default; `aei doctor` exiting with code 1 (warnings present) is expected. Configure real models and speech services under "Service Configuration" in the admin console.

More commands: see `aei/usage` / `aei help`: `version`, `doctor`, `serve`, `init`, `up`, `upgrade`, `uninstall`, `model`, `storage`, `admin`, `apikey`.

## Development and Testing

```bash
cd aei
go build ./...
go vet ./internal/... ./test/... ./cmd/...
go test ./internal/... -p 3
go test ./test/... ./cmd/...

# Front end (three sites share the component library; output is embedded into siteserver/web)
cd console
npm ci
npm run lint
npm run test:guard
npm run build
```

Repository CI configuration: `.github/workflows/ci.yml`.

## Directory Structure

```text
docs/                Design documents (bilingual Chinese/English, Markdown + HTML)
aei/                 Backend and front-end source code
  cmd/               Executables (aei / aei-worker / aesign)
  internal/          Component contracts and implementations (layered by module/component)
  console/           Front end for the three sites (React + TypeScript + Vite)
  deploy/            Deployment configuration (Helm / Compose / install scripts / seed)
  migrations/        Database migrations (SQLite / PostgreSQL)
  i18n/              Language resources (Simplified Chinese / Traditional Chinese / English)
  scripts/           Build, packaging, and acceptance scripts
  test/              Contract-surface, architecture, integration, and performance tests
```

## License

Licensed under the Apache License 2.0; see [LICENSE](LICENSE). Copyright 2026 AEI Framework contributors.
