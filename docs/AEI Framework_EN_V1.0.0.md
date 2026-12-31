# AEI Framework V1.0.0

## 1. Concept and Value of AEI

### 1.1 Concept of AEI

The capabilities of large language models (LLMs) continue to improve rapidly, and the realization of AGI may no longer be far away; yet LLMs alone can hardly accomplish work that is highly specialized, highly domain-specific, and dependent on deep expert experience. Artificial Expert Intelligence (AEI) establishes a methodology and framework that combines the capabilities of LLMs with expert experience, making it possible to preserve, distill, and utilize expert experience and to rapidly build trustworthy, executable, and evolvable expert-level agents.

### 1.2 Value of AEI

For individuals, AEI makes it possible to digitize, AI-enable, and preserve one's own experience and knowledge. Everyone can rely on AEI to retain their experience and demonstrate their value, and in the future may even realize the monetization of expert experience. For enterprises, AEI makes it possible to build AEI Agents that both preserve the experience of internal experts and support business operations—an effective path toward AI transformation in the age of AI.

As the era of superintelligence arrives, many jobs and professions of the future may be replaced by AI. Do people themselves still hold value? How can human value be expressed in the era of superintelligence? The fact is that, over thousands of years of history, the knowledge, data, experience, opinions, articles, and books that humans have continuously summarized and formed by actively discovering new fields, exploring new topics, and fully going through the journey from concept to research to execution have all become the free distillation source for today's large AI models and the foundation of AI intelligence. In the future, the new knowledge, data, experience, opinions, and articles that humans form while exploring more new fields will, in one way or another, become part of AI models and AI intelligence. This process should reflect the value of humanity in a fairer way. AEI will enable every person to effectively preserve their own knowledge, data, experience, and opinions. When this continuously generated new knowledge and experience carries value, that is the moment when humans and AI can coexist in harmony. This is also the ultimate value of AEI.

### 1.3 AEI vs. AGI and Traditional Expert Systems

| Dimension | Traditional Expert System | AGI | AEI |
|------|-------------|-----|-----|
| **Source of knowledge** | Rules written manually | Self-learning from massive data | Encapsulated expert experience + LLM generalization |
| **Reasoning capability** | Based on fixed rule chains | General reasoning, but unstable | LLM reasoning + rule constraints |
| **Adaptability** | Poor; rule changes require manual work | Strong, but prone to hallucination | Moderate; experts can iterate expertise quickly |
| **Explainability** | Strong; rules are traceable | Weak; black box | Strong; the complete decision chain is recorded |
| **Perception** | None | None (text input only; on-site status is relayed by humans) | Yes (the input module connects to sensors and continuously writes physical state into the system; the first stage of "acquire → reason → execute → receipt" changes from **one-time data acquisition** to **continuous observation**) |
| **Execution capability** | None | None | Yes (execution module: constraints and checks + output and execution; once connected to intelligent terminals, it can directly drive software terminals and hardware terminals, possessing true terminal execution capability) |
| **Domain depth** | High (depends on rule quality) | Medium (general knowledge) | High (integrates expert experience) |
| **Maintenance cost** | High | Low (but hard to tune) | Medium (modular, maintained on demand) |

### 1.4 AEI Framework

We will provide a complete AEI Framework. The AEI Framework contains all of AEI's modules and components. Once the AEI Framework is deployed, users can create their own expert-level AEI agents.

---

## 2. Modules and Components of the AEI Framework

### 2.1 Two Modules and Their Components

| Module No. | Module | Components | Description |
| --- | --- | --- | --- |
| **Module 1** | **LLM** | C01–C06 | C01 Model Gateway, C02 Model Router, C03 Context Manager, C04 Prompt, C05 Output Parser, C06 Content Safety |
| **Module 2** | **Expertise** | C07–C13 | C07 Expertise Manager, C08 Raw Experience Store, C09 Essence Distiller, C10 Experience Evaluator, C11 Skill Package Repository, C12 Expertise Trigger, C13 Expertise Editor |

### 2.2 Other Components

C14, C15, C16, C17, C18, C19, C20, C21, C22, C23, C24, C25, C26, C27, C28, C29, C30, C31, C32, C33.

The assembly is fixed at **33 components**:

- Module 1 LLM: C01–C06 (6)
- Module 2 Expertise: C07–C13 (7)
- Other components: C14–C33 (20)

---

## 3. Three Core Flows

| # | Flow | Main Entry | Key Components | Acceptance |
| --- | --- | --- | --- | --- |
| 1 | **Extract Expertise** | Entry (text / speech-to-text) → Archive → AI distillation → AI conflict resolution → Auto-solidification | C08 → C09 → C10 → C11 (C01 participates in extraction) | Humans only enter material; AI automatically derives rules, rewrites or rejects conflicting entries, then writes them into the skill package through the C09 confirmation gate and refreshes the expertise scope; when auto-solidification fails, the draft is kept with an "Ask AI to retry" fallback |
| 2 | **Create Agent** | Conversational creation → Assembly preview → Confirm creation | C14 + C33 + C31 + C17 | The conversation converges on three slots (scenario / materials / output); the preview lists the LLM + Expertise components; after submission the instance is persisted and skill packages are bound |
| 3 | **Workbench Q&A** | Select Agent → Ask → Get task handle → Poll terminal state | C15 → two-node C17 flow (C07 retrieval → C01 generation) | `flow_spec=[expertise, llm]`, `flow_source=spec`, terminal state `succeeded` |

Workbench Q&A contract: a request contains only `agent_id` and `question` (`attachments` / `stream` / `idempotency_key` have been removed); the service retains only `Ask` and `GetTask`; material upload, decision-chain queries, task abort, and task listing have been removed. The front-end Q&A page contains only the question input and task polling.

### 3.1 Creation Contract

- Creation has only **three slots**: `scenario`, `materials`, `output`.
- Removed `channel`, complexity (`complexity`), optional slots, and skip semantics (`optional` / `skip_optional` / `skip_all_optional`).
- Removed `idempotency_key` and duplicate suppression from the create/submit interfaces; `CommitCreateRequest` retains only `confirmed`, optional `bindings` (`Model` / `Packages` only), and optional `name`.
- Assembly `Bindings` retains only `Model` (model identifier) and `Packages` (`C07` skill-package mapping); template, tool, and ruleset bindings have been removed.
- Besides the session identifier and trace fields, `AnswerCreateRequest` accepts only `utterance`; `CommitCreateRequest` no longer accepts `config_version` or an idempotency key.

### 3.2 Execution Contract

- `FlowSpec` removes `Channels`, `ConfigVersion`, `Policy`; `Carrier` removes `Channel`; `rtm.Input` removes `Subject`.
- C17 executes only the two-node `expertise → llm` flow; the `validate` branch and the clamp/ruleengine/signoff dependencies have been removed.
- The answer text has no separate HTTP retrieval endpoint: the execution engine takes the answer text from the last successful node in the reference environment and returns it as-is with the task handle and polling status via `RunHandle.Answer` / `RunTrace.Answer` → workbench `TaskHandle.Answer` / `BackendResult.Answer` / `BackendTrace.Answer` (empty when nothing was produced or the task failed; error messages are not substituted). The C01 generation node does not write to the C15 decision chain—this is an existing product boundary of the full edition, and acceptance is judged by the task structure and terminal state.

---

## 4. System Structure and Assembly

### 4.1 Module Assembly

- `creator/contract.BaseModules()` returns only `[LLM, Expertise]` (Module 1, Module 2); `DefaultModuleOrder()` returns `[Expertise, LLM]`.
- Legacy complexity, on-demand module, and optional module entry points (`ComplexityOf` / `OnDemandModules` / `OptionalModules`, etc.) have been removed together with the trimmed creation contract; `ModulesOf()` / `ComponentsFor()` always return the 2 modules and the 33-component list.
- `baseComponents()` explicitly enumerates the 33 retained components (C01–C33) and appends no removed components.
- Skill-package binding: at creation time `Bindings.Packages["C07"]` points to a solidified skill package; when unbound, Q&A still runs through the C07 retrieval fallback path.

### 4.2 Responsibilities of System Components (Retained Part)

| Component | Responsibility | Trimming Notes |
| --- | --- | --- |
| C14 | Agent creation proxy | Removed the DryRun port, trial-run gate, and complex-type branch; retains only the simple three-slot lifecycle |
| C15 | Workbench & portal | Retains only Q&A and task queries (`Ask` / `GetTask`); material upload (which relies on the removed document module), decision-chain queries, task abort, task listing, and idempotent replay have been removed; the task ledger retains only `workbench_tasks` |
| C16 | Open API gateway | Retains external REST calls to created Agents and callbacks; the streaming channel is not wired (returns capability unavailable); the idempotency port, idempotency-key index, and `request_fp` audit field have been removed (the same key no longer replays) |
| C17 | Agent Runtime execution engine | Executes only the two-node `expertise → llm` flow; removed tool/skill/validate/dispatch nodes and related dependencies |
| C18 | Memory component | Retained (used by the C03 context manager); single-machine mode uses in-memory storage plus ledger persistence; the vector index is a dev-mode in-memory implementation (term-hit scoring, not a real vector store) |
| C19–C22 | C19 decision-chain recorder / C20 credential vault / C21 audit service / C22 instance & tenant isolator | Retained |
| C23–C27 | C23 structured storage adapter / C24 cache & session store / C25 object storage adapter / C26 identity & access service / C27 tenant & organization management | Retained |
| C28–C31 | C28 data masking service / C29 i18n & localization service / C30 installer & deployment manager / C31 Agent manager | Retained; C31 removes the configuration-version dependency |
| C32 | Admin console | Retains only health, Agent management, service configuration (LLM/speech service pools with automatic failover), and storage projection |
| C33 | User portal | Retains only the "My Agents" workspace (select/create Agent, experience entry and distillation projection, expertise-scope tags, and read-only history); legacy `/portal/experience` and `/portal/distill` redirect to `/portal/agents`; document, artifact, and import/export projections have been removed |

### 4.3 Ports and Minimal Replacements

- C08 raw experience: its own record keeps the minimal lineage fields `source` / `timestamp` / `raw_ref`; `rawexp/contract` has removed the `Lineage` port and `LineageInput`, `archive` no longer depends on a lineage port, and the assembly layer no longer injects a lineage recorder.
- C12 trigger: retains only two kinds of trigger conditions, `keyword` / `api_event`; `Trigger.SensorPattern`, `SensorExpr`, `Context.Sensor/Features`, and the `sensor_pattern` compilation, evaluation, samples, and tests have all been removed.
- C03 context manager: the assembly layer injects only the C18 memory source and the tokenizer; `contextmgr/contract` has removed `DocumentSource` / `InputSource` / `DocumentHit` / `InputHit`, `SourceType` recognizes only `memory`, and injection uses keyword-hit scoring with budget trimming; health checks no longer include document/input items, and document retrieval and source ports are no longer wired.
- Speech experience: the transcriber is external to the framework (default `http://127.0.0.1:8300/transcribe`; it can be overridden via `AEI_TRANSCRIBE_URL` or the admin console's "Service Configuration" speech pool, taking effect immediately). The service pool supports multiple speech endpoints (full transcription URLs, including custom paths such as Dify `/v1/audio-to-text`; optional Bearer key or key environment variable), priority-based selection, per-request failover, and a 30-second failure cooldown; probes verify with a real silent WAV POST. The framework retains `/api/portal/media` media upload and the `pending_transcript` state machine.
- Model configuration: only `chat` and `embedding` models are supported through the C01 gateway; dedicated models (asr / ocr / video / detect / signal / forecast / control) and their executors have been removed together with the ML module. The admin console's "Service Configuration" is the only administrator configuration entry: the LLM pool and speech pool are both stored in `<data_dir>/config/services.json`, supporting multiple endpoints, priority-based selection, per-request failover, and connectivity probes, effective upon save. The legacy vendor-connection / model-registration / task-routing pages and the corresponding `/api/admin/models*` endpoints have been removed; `config/models.json` is retained only as a fallback for C01 construction.
- Agent-centric: `userportal/contract` adds an `AgentScope` projection and an automatic resolution port; experience ownership is pinned to `userportal_agent_scopes` by `(tenant, user, agent)`, so ownership is not lost when an Agent is renamed or the process restarts. Expertise-scope tags are automatically induced from the experience under each Agent (LLM first, keyword fallback); failure only degrades and never overturns archived experience. After a successful archive, the system automatically triggers "C09 distillation draft → AI item-by-item decision (accept when there is no conflict; reject or rewrite-then-accept on conflict) → auto-solidify through the C09 `Confirm` authorization, conflict gate, and evaluation"; when AI is unavailable or solidification fails, the draft is kept with an "Ask AI to retry" fallback. Naming happens inside the creation conversation (`CommitCreateRequest.Name`), and an Agent can be renamed in "My Agents" after creation.

### 4.4 Cleanup Accompanying the Port-Boundary Review

| Scope | Result |
| --- | --- |
| C15 workbench contract | Removed `Material` / `MediaKind` / `Chain` / `UploadRequest` / `ChainRequest` / `ListMaterialsRequest` / `GetMaterialRequest` / `AbortRequest` / `ListTasksRequest`, `DocStore` / `MaterialPut` / `ChainSource`, `Backend.StreamCapable/Stream/Abort`; `AskRequest` drops `Attachments` / `Stream` / `IdempotencyKey`, `TaskRecord` drops `IdempotencyKey` |
| C15 implementation & wiring | `portal.Service` keeps only `Ask` / `GetTask` / `Health`; `memstore` stores only tasks; `boot/workbench.go` exposes only `WorkbenchAsk` / `WorkbenchGetTask`; `boot/workbenchstore.go` keeps only `workbench_tasks`; `siteserver` routes are only `POST /api/workbench/ask`, `GET /api/workbench/tasks/{id}`, `GET /api/workbench/health`; purging a tenant deletes only `workbench_tasks` |
| C16 open API gateway | Contract and implementation remove the idempotency port: `InvokeRequest` / `Subscription` / `ExecutionRequest` / `TaskRecord` drop `IdempotencyKey`, `TaskRecord` drops `RequestFP`, `Store` drops `BindKey` / `GetByIdempotency` / `BindSubKey` / `GetSubByIdempotency`; error codes are reduced from 19 to 17; execution task IDs in the assembly layer are generated fresh each time |
| Data migration | `0001_lite_baseline` removes the `workbench_materials` and `workbench_idem` tables and their indexes (`.down.sql` synchronized); `vault_idempotency`, `adminconsole_idem`, and `userportal_idem` are retained |
| Front-end & i18n entries | `ask` in `lib/workbench.ts` accepts only `agent_id` / `question`; `Ask.tsx` removes the attachment input, the `newKey()` idempotency key, and the related i18n keys (all three languages synchronized); the admin-console model endpoint hint no longer mentions the seven dedicated kinds |
| Self-check & copy | The `aei doctor` capability-boundary warning list drops the vanished C03 document injection and C15 document upload; C16 streaming channel, C30 offline package signature, C32 config, and C33 analyzer are still reported as capability boundaries |
| Contract surface | `surface_golden.txt` is re-signed for this round of trimming (removed items in C08/C12/C03/C15/C16); related unit and contract tests are converged accordingly |

---

## 5. Data and Storage Baseline

- **Fresh schema**: `aei/migrations/sqlite` and `aei/migrations/postgres` each have two pairs of migration files:
  - `0001_lite_baseline.up.sql` / `0001_lite_baseline.down.sql` (baseline: 31 business tables)
  - `0002_agent_scopes.up.sql` / `0002_agent_scopes.down.sql` (adds the `userportal_agent_scopes` table, unique key `scope_key`, tenant index `idx_userportal_agent_scopes_tenant`)
- `sqlcore.SchemaVersion = "0002"`; the boot-layer ledger table-creation threshold constants (`agmLedgerMigration`, etc.) remain `"0001"`, because these tables are created by the baseline migration; the threshold checks the migration version the table belongs to and does not advance with 0002.
- Only retained tables are created: baseline 31 + 1 added by `0002` = **32 business tables** (plus the migration meta table `schema_migrations` and SQLite's internal `sqlite_sequence`): audit, IAM, tenant & distribution, decision chain, credential vault & idempotency (`vault_idempotency`), masking rules, memory, creation sessions/instances/snapshots/specs, Agent manager profiles & tasks, workbench tasks (`workbench_tasks` only), admin-console idempotency/confirmations, user-portal locale/idempotency/tasks/media, Agent ownership & expertise scopes (`userportal_agent_scopes`), isolated instances, OIDC requests, raw experience records & WAL, skill package repository & current versions.
- **No legacy upgrade compatibility**: this is the first public release and does not provide in-place upgrades of pre-public legacy databases; a fresh installation migrates directly 0001 → 0002, and purging a tenant also deletes the corresponding rows in `userportal_agent_scopes`.
- The remaining idempotency tables (`vault_idempotency` / `adminconsole_idem` / `userportal_idem`) serve only existing write interfaces; workbench material/idempotency tables (`workbench_materials` / `workbench_idem`) and the gateway idempotency index have been removed with the C15 / C16 trimming; the creation/submission flows have no idempotency tables or duplicate suppression.

---

## 6. Deployment and Operation

### 6.1 CLI

`aei` retains: `version`, `doctor`, `serve`, `apikey`, `init`/`install`, `up`, `upgrade`, `rollback`, `model`, `storage`, `admin`, `uninstall`, `help`.

- `aei model` accepts only `chat` / `embedding` models; the model endpoint fields in `models.json` keep only the required items (including `vision` and the optional `io_schema` compatibility field; `infer_params` is no longer accepted).
- `aei doctor` reports the health of retained components and configuration; the removed ruleset/skill-credential checks have been removed together with the features.
- The dev-mode substitute ledger (`DevSubstitutes`) retains only `c01.dev-provider` and `c03.tokenizer` (conditionally `c01.model-shadow:*`).

### 6.2 Model Configuration Example

`<data_dir>/config/models.json` declares only chat / embedding models and vendor protocols (`openai` / `anthropic` / `gemini`):

```json
{
  "providers": [
    { "id": "deepseek", "kind": "openai", "endpoint": "https://api.deepseek.com", "api_key_env": "DEEPSEEK_API_KEY" }
  ],
  "models": [
    { "id": "deepseek-chat", "provider": "deepseek", "kind": "chat", "native_id": "deepseek-chat" }
  ],
  "routes": [
    { "task": "qa", "model": "deepseek-chat" }
  ]
}
```

`<data_dir>/config/services.json`, written by the admin console's "Service Configuration", is the runtime service pool: `llm_pool` and `transcribe_pool` each hold multiple endpoints (`id` / `name` / `endpoint` / `model` / priority / `enabled` / timeout / key or key environment variable), hot-reloaded on save; speech endpoints take a full transcription URL (which may include custom paths such as Dify `/v1/audio-to-text`), and transcription requests carry `request_id=mediaRef`. `config/models.json` serves only as a construction-time fallback for the C01 gateway and is no longer written by the admin console.

### 6.3 Static Assets

`aei/internal/delivery/siteserver/web` embeds the build output of `aei/console`; after changing the front end, re-run `npm run build` and copy `console/dist` into `web/` (`make console`).

---

## 7. Front-end Page Set

| Site | Page | Route | Notes |
| --- | --- | --- | --- |
| Public | Login / Register | `/login`, `/register` | Registration does not create a session; the user must sign in afterwards |
| User portal `/portal` | My Agents (default) | `/portal/agents` | Select/create Agent, entry only (text / speech-to-text), expertise-scope tags and read-only history; `/portal` redirects here |
| User portal `/portal` | Create Agent | `/portal/create` | Conversational creation (naming in the conversation, three-slot convergence, assembly preview and confirmation) |
| User portal `/portal` | Legacy entry compatibility | `/portal/experience`, `/portal/distill` | Both redirect to `/portal/agents` so old bookmarks do not land on a blank page |
| Workbench `/workbench` | Q&A | `/workbench` (default) | Select Agent, ask, poll the terminal state and display the answer text |
| Admin console `/admin` | Runtime status (health) | `/admin/health` (default) | Conclusion-first summary cards and component groups |
| Admin console `/admin` | Agent management | `/admin/agents` | List and status of Agents in the tenant |
| Admin console `/admin` | Service configuration (LLM/speech service pools and automatic failover) | `/admin/services` (`/admin/models` redirects here) | Endpoint cards, priority, key mode, probes, and failover |
| Admin console `/admin` | Data storage | `/admin/storage` | Storage overview and advanced settings |

The front end has 9 effective routes in total (including login/register), plus redirects for `/portal`, `/portal/experience`, `/portal/distill`, `/admin`, and `/admin/models`. The front-end contract projection is synchronized accordingly: `lib/portal.ts` is narrowed to the Agent workspace (Agent list/creation/rename, experience entry and automatic distillation, AgentScope and expertise-scope tags); `lib/admin.ts` keeps only health/Agents/service pools/storage; `lib/workbench.ts` keeps only Q&A (no `attachments` / `idempotency_key`) and task queries; `sites/workbench/Ask.tsx` contains only the question input, task polling, and answer display.

---

## 8. Acceptance and Gates

| Item | Command / Criterion |
| --- | --- |
| Backend build | `go build ./...` |
| Backend static check | `go vet ./...` |
| Backend tests | `go test ./...` |
| Contract surface freeze | `go test ./test/contract -run TestContractSurfaceFrozen` (33 contract packages, `surface_golden.txt` re-signed) |
| Front-end build | `cd aei/console && npm run build` |
| Front-end gates | `cd aei/console && npm run lint` (hooks order / UI literals / i18n keys / Agent picker / session probe / time format / UI contract / unparsed conflicts) |
| Embedded assets | `go test ./internal/delivery/siteserver` (asserts current page entries are present and removed page entries are absent) |
| Installation & migration | `aei init` fresh installation; migration script continuity check |
| Health check | `aei doctor`; `GET /api/health` |
| Three-flow replay | Experience entry → distillation → solidification; conversational creation → preview → submit; workbench select Agent → ask → terminal state `succeeded` |

> On the warnings of `aei doctor` (measured): dev mode ships two substitutes, `c01.dev-provider` / `c03.tokenizer`, by default, so the exit code is 1 (warnings exist) as expected; in addition, the C16 streaming channel, C30 offline package signature, C32 config, and C33 analyzer report warnings as "capability boundaries"—these capabilities were removed or left unwired by design and are not faults; the C03 document injection and C15 document upload have been removed along with their ports/wiring and no longer appear in the warnings. `aei doctor` should retain only the substitute warnings and the capability-boundary warnings above, and must not show `KindFault` items.
