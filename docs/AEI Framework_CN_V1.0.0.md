# AEI Framework V1.0.0

## 1. AEI的概念和价值

### 1.1 AEI的概念

大语言模型（LLM）的能力持续快速提升，AGI的实现可能不再遥远，但仅靠大语言模型难以完成高度细分、高度专业化、需要深厚专家经验的工作。专家人工智能（Artificial Expert Intelligence - AEI）建立了一套方法与框架，将大语言模型的能力与专家经验结合，能够对专家经验进行保存、萃取和利用，快速构建可信赖、可执行、可进化的专家级智能体。

### 1.2 AEI的价值

对个人，可以通过AEI把自己的经验和认知进行数字化、AI化、持久化，每个人都可以借助AEI保存自己的经验、体现自己的价值，未来可能实现专家经验变现。对企业，可以通过AEI构建AEI Agent，既能保留企业内部专家的经验，又能给业务运转提供支撑，是企业面向AI时代实现AI转型的有效路径。

超级AI时代的来临，未来很多工作和职业可能会被AI取代，那么人本身是否还有价值？如何在超级AI时代体现人自身的价值？事实是，历史数千年来，人主动发现新的领域、探索新的课题并且完整经历由概念到研究到执行，并且不断总结形成的知识、数据、经验、观点和文章、书籍，都成为了现在AI大模型免费蒸馏的源泉和AI智力的基础。未来，人探索更多的新领域和即将总结形成的新的知识、数据、经验、观点、文章都会以某种方式成为AI模型和AI智力的一部分，这个过程应当以一种更加公允的方式体现出人的价值。AEI将能够帮助每个人有效保存属于自己的知识、数据、经验和观点，当这些源源不断产生的新的知识和经验具备价值的时候，就是人和AI能够和谐共存的时候。这也是AEI的终极价值。

### 1.3 AEI与AGI及传统专家系统

| 维度 | 传统专家系统 | AGI | AEI |
|------|-------------|-----|-----|
| **知识来源** | 人工编写规则 | 从海量数据自学习 | 专家经验封装 + 大模型泛化 |
| **推理能力** | 基于固定规则链 | 通用推理，但不稳定 | 大模型推理 + 规则约束 |
| **适应性** | 差，规则变更需人工 | 强，但可能产生幻觉 | 中，专家可快速迭代专家技能 |
| **可解释性** | 强，规则可追溯 | 弱，黑盒 | 强，决策链路完整记录 |
| **感知能力** | 无 | 无（只有文本输入，现场状态靠人转述） | 有（输入模块接入传感器，把物理状态连续写进系统；「取数 → 推理 → 执行 → 回执」的第一环由**一次取数**变成**连续观测**） |
| **执行能力** | 无 | 无 | 有（执行模块：约束与检查 + 输出与执行；链接智能终端后可直接驱动软件终端与硬件终端，具备真正的终端执行能力） |
| **专业深度** | 高（依赖规则质量） | 中（通用知识） | 高（融合专家经验） |
| **维护成本** | 高 | 低（但调优难） | 中（模块化，按需维护） |

### 1.4 AEI Framework

我们将会提供一整套AEI框架，AEI框架包含了AEI的所有模块和组件，AEI框架经过部署后，用户可以创建属于自己的专家级AEI智能体。

---

## 2. AEI Framework的模块和组件

### 2.1 两个模块及其组件

| 模块编号 | 模块 | 组件 | 说明 |
| --- | --- | --- | --- |
| **模块 1** | **大语言模型（LLM）** | C01–C06 | C01 模型网关、C02 模型路由、C03 上下文管理器、C04 提示词、C05 输出解析、C06 内容安全 |
| **模块 2** | **专家技能（Expertise）** | C07–C13 | C07 Expertise 管理器、C08 原始经验库、C09 精华萃取器、C10 经验评估器、C11 专业技能包仓库、C12 Expertise 触发器、C13 Expertise 编辑器 |

### 2.2 其他组件

C14、C15、C16、C17、C18、C19、C20、C21、C22、C23、C24、C25、C26、C27、C28、C29、C30、C31、C32、C33。

装配固定为 **33 项组件**：

- 模块 1 LLM：C01–C06（6）
- 模块 2 Expertise：C07–C13（7）
- 其他组件：C14–C33（20）

---

## 3. 三条核心链路

| # | 链路 | 主入口 | 关键组件 | 验收形态 |
| --- | --- | --- | --- | --- |
| 1 | **萃取经验** | 录入（文字/语音转文字）→ 归档 → AI 萃取 → AI 排解冲突 → 自动固化 | C08 → C09 → C10 → C11（C01 参与抽取） | 人只录入；AI 自动提炼规则、改写或驳回冲突条目后经 C09 确认闸写入技能包并刷新专业范围；自动固化失败时保留草稿与「让 AI 重试」兜底 |
| 2 | **创建 Agent** | 对话式创建 → 装配预览 → 确认创建 | C14 + C33 + C31 + C17 | 对话收敛出三槽（scenario / materials / output），预览列出 LLM + Expertise 组件，提交后落实例并绑定技能包 |
| 3 | **工作台问答** | 选 Agent → 提问 → 取任务句柄 → 轮询终态 | C15 → C17 两节点流程（C07 检索 → C01 生成） | `flow_spec=[expertise, llm]`、`flow_source=spec`、终态 `succeeded` |

工作台问答契约：请求只含 `agent_id` 与 `question`（已删除 `attachments` / `stream` / `idempotency_key`），服务只保留 `Ask` 与 `GetTask`；材料上传、决策链查询、任务中止与任务列表已裁撤。前端问答页只剩问题输入与任务轮询。

### 3.1 创建契约

- 创建槽位只有 **三槽**：`scenario`、`materials`、`output`。
- 删除 `channel`、复杂度（`complexity`）、可选槽与跳过语义（`optional` / `skip_optional` / `skip_all_optional`）。
- 删除创建/提交接口的 `idempotency_key` 与重复抑制；`CommitCreateRequest` 只保留 `confirmed`、可选 `bindings`（仅 `Model` / `Packages`）与可选 `name`。
- 装配绑定 `Bindings` 只保留 `Model`（模型标识）与 `Packages`（`C07` 技能包映射）；模板、工具、规则集等绑定已删除。
- `AnswerCreateRequest` 除会话标识与追踪字段外只接受 `utterance`；`CommitCreateRequest` 不再接受 `config_version` / 幂等键。

### 3.2 执行契约

- `FlowSpec` 删除 `Channels`、`ConfigVersion`、`Policy`；`Carrier` 删除 `Channel`；`rtm.Input` 删除 `Subject`。
- C17 只执行 `expertise → llm` 两节点；`validate` 分支与 clamp/ruleengine/signoff 依赖已删除。
- 回答正文不提供独立 HTTP 取回端点：执行引擎从引用环境里最后一个成功节点取出回答文本，经 `RunHandle.Answer` / `RunTrace.Answer` → 工作台 `TaskHandle.Answer` / `BackendResult.Answer` / `BackendTrace.Answer` 随任务句柄与轮询状态原样带回（未产出或失败时为空，不拿错误信息顶替）；C01 生成节点不落 C15 决策链——这是完整版已有的产品边界，验收按任务结构与终态判定。

---

## 4. 系统结构与装配

### 4.1 模块装配

- `creator/contract.BaseModules()` 只返回 `[LLM, Expertise]`（模块 1、模块 2）；`DefaultModuleOrder()` 返回 `[Expertise, LLM]`。
- 旧复杂度、按需模块与可选模块入口（`ComplexityOf` / `OnDemandModules` / `OptionalModules` 等）已随创建契约裁剪移除；`ModulesOf()` / `ComponentsFor()` 固定返回 2 个模块与 33 项组件清单。
- `baseComponents()` 显式枚举 33 个保留组件（C01–C33），不再追加任何已删组件。
- 技能包绑定：创建时 `Bindings.Packages["C07"]` 指向已固化技能包；未绑定时问答仍按 C07 检索降级路径运行。

### 4.2 系统组件职责（保留部分）

| 组件 | 职责 | 裁剪说明 |
| --- | --- | --- |
| C14 | Agent 创建代理 | 删除 DryRun 端口、试跑门禁、复杂型分支；只保留简单型三槽生命周期 |
| C15 | 工作台与门户 | 只保留问答与任务查询（`Ask` / `GetTask`）；材料上传（依赖已删的文档模块）、决策链查询、任务中止、任务列表与幂等重放已裁；任务台账只保留 `workbench_tasks` |
| C16 | 开放接口网关 | 保留对外 REST 接口调用已创建 Agent 与回调；流式通道不装配（返回能力不可用）；幂等端口、幂等键索引与 `request_fp` 审计字段已删除（同键不再重放） |
| C17 | Agent Runtime 执行引擎 | 只执行 `expertise → llm` 两节点流程，删除 tool/skill/validate/dispatch 等节点与相关依赖 |
| C18 | 记忆组件 | 保留（C03 上下文管理器实际使用）；单机为内存 + 台账持久化，向量索引为开发态内存实现（按词命中打分，非真实向量库） |
| C19–C22 | C19 决策链记录器 / C20 凭据库 / C21 审计服务 / C22 实例与租户隔离器 | 保留 |
| C23–C27 | C23 结构化存储适配器 / C24 缓存与会话存储 / C25 对象存储适配器 / C26 身份与访问服务 / C27 租户与组织管理 | 保留 |
| C28–C31 | C28 脱敏服务 / C29 多语言与本地化服务 / C30 安装与部署管理器 / C31 Agent 管理器 | 保留；C31 删除配置版本依赖 |
| C32 | 管理控制台 | 只保留健康、Agent 管理、服务配置（大模型/语音服务池与自动故障转移）、存储投影 |
| C33 | 用户站点 | 只保留「我的 Agent」工作区（选/建 Agent、经验录入与萃取投影、专业范围标签与只读历史）；`/portal/experience`、`/portal/distill` 旧入口重定向至 `/portal/agents`；删除文档/成品/导入导出投影 |

### 4.3 端口与最小替代

- C08 原始经验：自身记录保留 `source` / `timestamp` / `raw_ref` 最小血缘字段；`rawexp/contract` 已删除 `Lineage` 端口与 `LineageInput`，`archive` 不再依赖血缘端口，装配层也不再注入血缘记录器。
- C12 触发器：只保留 `keyword` / `api_event` 两类触发条件；`Trigger.SensorPattern`、`SensorExpr`、`Context.Sensor/Features` 与 `sensor_pattern` 编译、求值、样例及测试均已删除。
- C03 上下文管理器：装配层只注入 C18 记忆来源与分词器；`contextmgr/contract` 已删除 `DocumentSource` / `InputSource` / `DocumentHit` / `InputHit`，`SourceType` 只认 `memory`，注入按关键词命中评分与预算裁剪；健康检查不再有文档/输入项，也不再装配文档检索与来源端口。
- 语音经验：转写器外置到框架外服务（默认 `http://127.0.0.1:8300/transcribe`，可由 `AEI_TRANSCRIBE_URL` 或管理台「服务配置」语音池覆盖并即时生效）；服务池支持多个语音端点（完整转写 URL，含 Dify `/v1/audio-to-text` 等自定义路径，可选 Bearer 密钥或密钥环境变量）、按优先级选择、请求级故障转移与 30 秒故障冷却，探针以真实静音 WAV POST 验证；框架保留 `/api/portal/media` 媒体上传与 `pending_transcript` 状态机。
- 模型配置：只支持走 C01 网关的 `chat` 与 `embedding` 两类；专用模型（asr / ocr / video / detect / signal / forecast / control）及其执行器随 ML 模块删除。管理台「服务配置」是唯一的管理员配置入口：大模型池与语音池统一存于 `<data_dir>/config/services.json`，支持多端点、按优先级选择、请求级故障转移与连通性探针，保存即生效；旧的厂商连接/模型登记/任务路由界面与对应 `/api/admin/models*` 端点已删除，`config/models.json` 仅作为 C01 构造期兜底保留。
- 以 Agent 为中心：`userportal/contract` 新增 `AgentScope` 投影与自动排解端口；经验归属按 `(tenant, user, agent)` 固定到 `userportal_agent_scopes`，Agent 改名或进程重启不丢归属；专业范围标签按 Agent 名下经验自动归纳（大模型优先、关键词兜底），失败只降级不推翻已归档经验。归档成功后自动触发「C09 萃取草稿 → AI 逐条决议（无冲突采纳、冲突驳回或改写后采纳）→ 经 C09 `Confirm` 的授权、冲突闸与评估自动固化」；AI 不可用或固化失败时保留草稿并给出「让 AI 重试」兜底。创建对话内起名（`CommitCreateRequest.Name`），建好后可在「我的 Agent」改名。

### 4.4 端口边界复查的配套清理

| 范围 | 处理结果 |
| --- | --- |
| C15 工作台契约 | 删除 `Material` / `MediaKind` / `Chain` / `UploadRequest` / `ChainRequest` / `ListMaterialsRequest` / `GetMaterialRequest` / `AbortRequest` / `ListTasksRequest`、`DocStore` / `MaterialPut` / `ChainSource`、`Backend.StreamCapable/Stream/Abort`；`AskRequest` 去 `Attachments` / `Stream` / `IdempotencyKey`，`TaskRecord` 去 `IdempotencyKey` |
| C15 实现与装配 | `portal.Service` 只保留 `Ask` / `GetTask` / `Health`；`memstore` 只存任务；`boot/workbench.go` 只暴露 `WorkbenchAsk` / `WorkbenchGetTask`；`boot/workbenchstore.go` 只保留 `workbench_tasks`；`siteserver` 路由只剩 `POST /api/workbench/ask`、`GET /api/workbench/tasks/{id}`、`GET /api/workbench/health`；清租户只删 `workbench_tasks` |
| C16 开放接口网关 | 契约与实现删除幂等端口：`InvokeRequest` / `Subscription` / `ExecutionRequest` / `TaskRecord` 去 `IdempotencyKey`，`TaskRecord` 去 `RequestFP`，`Store` 去 `BindKey` / `GetByIdempotency` / `BindSubKey` / `GetSubByIdempotency`；错误码由 19 枚收敛为 17 枚；装配层执行任务 ID 改为每次新生成 |
| 数据迁移 | `0001_lite_baseline` 删除 `workbench_materials`、`workbench_idem` 两张表及其索引（`.down.sql` 同步）；保留 `vault_idempotency`、`adminconsole_idem`、`userportal_idem` |
| 前端与词条 | `lib/workbench.ts` 的 `ask` 只接收 `agent_id` / `question`；`Ask.tsx` 删除附件输入、`newKey()` 幂等键与相关 i18n 键（三语同步）；管理台模型端点提示改为不再提七种专用 kind |
| 自检与文案 | `aei doctor` 能力边界告警清单去掉已消失的 C03 文档注入与 C15 文档上传；C16 流式通道、C30 离线包签名、C32 config、C33 analyzer 仍按能力边界提示 |
| 契约面 | `surface_golden.txt` 按本轮收窄重签（C08/C12/C03/C15/C16 的删除项）；相关单测与契约测试同步收敛 |

---

## 5. 数据与存储基线

- **全新 schema**：`aei/migrations/sqlite` 与 `aei/migrations/postgres` 各有两对迁移文件：
  - `0001_lite_baseline.up.sql` / `0001_lite_baseline.down.sql`（基线 31 张业务表）
  - `0002_agent_scopes.up.sql` / `0002_agent_scopes.down.sql`（新增 `userportal_agent_scopes` 表，唯一键 `scope_key`，租户索引 `idx_userportal_agent_scopes_tenant`）
- `sqlcore.SchemaVersion = "0002"`；boot 层各台账建表门槛常量（`agmLedgerMigration` 等）仍为 `"0001"`，因为这些表在基线迁移创建，门槛校验的是表所属迁移版本，不随 0002 前移。
- 仅创建保留表：基线 31 张 + `0002` 新增 1 张 = **32 张业务表**（另有迁移元表 `schema_migrations` 与 SQLite 内部 `sqlite_sequence`）：审计、IAM、租户与分发、决策链、凭据库与幂等（`vault_idempotency`）、掩码规则、记忆、创建会话/实例/快照/规格、Agent 管理器档案与任务、工作台任务（仅 `workbench_tasks`）、管理台幂等/确认、用户站点语言/幂等/任务/媒体、Agent 归属与专业范围（`userportal_agent_scopes`）、隔离实例、OIDC 请求、原始经验记录与 WAL、技能包仓库与当前版本。
- **不做旧版升级兼容**：本版本为首个公开版本，不提供公开前历史版本数据库的原地升级；全新安装直接按 0001 → 0002 迁移，清租户同时删除 `userportal_agent_scopes` 对应行。
- 仍保留的幂等表（`vault_idempotency` / `adminconsole_idem` / `userportal_idem`）只服务既有写接口；工作台侧材料/幂等表（`workbench_materials` / `workbench_idem`）与网关幂等索引已随 C15 / C16 裁剪删除，创建/提交链路无幂等表与重复抑制。

---

## 6. 部署与运行

### 6.1 CLI

`aei` 保留：`version`、`doctor`、`serve`、`apikey`、`init`/`install`、`up`、`upgrade`、`rollback`、`model`、`storage`、`admin`、`uninstall`、`help`。

- `aei model` 只接受 `chat` / `embedding` 模型；`models.json` 的模型端点字段只保留所需项（含 `vision` 与可选的 `io_schema` 兼容字段，不再接受 `infer_params`）。
- `aei doctor` 报告保留组件与配置健康度；被删的 ruleset/skill-credential 检查已随功能移除。
- 开发态替身台账（`DevSubstitutes`）只保留 `c01.dev-provider` 与 `c03.tokenizer`（条件性 `c01.model-shadow:*`）。

### 6.2 模型配置示例

`<data_dir>/config/models.json` 只声明 chat / embedding 模型与厂商协议（`openai` / `anthropic` / `gemini`）：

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

管理台「服务配置」写入的 `<data_dir>/config/services.json` 是运行期服务池：`llm_pool` 与 `transcribe_pool` 各为多条端点（`id` / `name` / `endpoint` / `model` / 优先级 / `enabled` / 超时 / 密钥或密钥环境变量），保存即热重载；语音端点填完整转写 URL（可含 Dify `/v1/audio-to-text` 等自定义路径），转写请求携带 `request_id=mediaRef`。`config/models.json` 只作 C01 网关构造期兜底，管理台不再写入。

### 6.3 静态资源

`aei/internal/delivery/siteserver/web` 内嵌 `aei/console` 的构建产物；修改前端后需重新执行 `npm run build` 并将 `console/dist` 复制到 `web/`（`make console`）。

---

## 7. 前端页集

| 站点 | 页面 | 路由 | 说明 |
| --- | --- | --- | --- |
| 公共 | 登录 / 注册 | `/login`、`/register` | 注册不发会话，需再登录 |
| 用户站点 `/portal` | 我的 Agent（默认页） | `/portal/agents` | 选/建 Agent、只管录入（文字/语音转文字）、专业范围标签与只读历史；`/portal` 重定向至此 |
| 用户站点 `/portal` | 创建 Agent | `/portal/create` | 对话式创建（对话起名、三槽收敛、装配预览与确认） |
| 用户站点 `/portal` | 旧入口兼容 | `/portal/experience`、`/portal/distill` | 均重定向至 `/portal/agents`，旧书签不落空白页 |
| 工作台 `/workbench` | 问答 | `/workbench`（默认页） | 选 Agent、提问、轮询终态并展示回答正文 |
| 管理台 `/admin` | 运行状态（健康） | `/admin/health`（默认页） | 结论优先的汇总卡片与组件分组 |
| 管理台 `/admin` | Agent 管理 | `/admin/agents` | 租户内 Agent 清单与状态 |
| 管理台 `/admin` | 服务配置（大模型/语音服务池与自动故障转移） | `/admin/services`（`/admin/models` 重定向至此） | 端点卡片、优先级、密钥方式、探针与故障转移 |
| 管理台 `/admin` | 数据存储 | `/admin/storage` | 存储总览与高级设置 |

前端有效路由共 9 条（含登录/注册），另有 `/portal`、`/portal/experience`、`/portal/distill`、`/admin`、`/admin/models` 重定向。前端契约投影已同步：`lib/portal.ts` 收敛为 Agent 工作区（Agent 清单/创建/改名、经验录入与自动萃取、AgentScope 与专业范围标签）；`lib/admin.ts` 只保留健康/Agent/服务池/存储；`lib/workbench.ts` 只保留问答（无 `attachments` / `idempotency_key`）与任务查询；`sites/workbench/Ask.tsx` 只有问题输入、任务轮询与回答展示。

---

## 8. 验收与门禁

| 项 | 命令 / 判据 |
| --- | --- |
| 后端构建 | `go build ./...` |
| 后端静态检查 | `go vet ./...` |
| 后端测试 | `go test ./...` |
| 契约面冻结 | `go test ./test/contract -run TestContractSurfaceFrozen`（33 个契约包，已重签 `surface_golden.txt`） |
| 前端构建 | `cd aei/console && npm run build` |
| 前端门禁 | `cd aei/console && npm run lint`（hooks 顺序 / 界面字面量 / 取词键 / Agent 选择器 / 会话探测 / 时间格式 / 界面契约 / 未解析冲突） |
| 内嵌产物 | `go test ./internal/delivery/siteserver`（断言当前页面词条在内、已删页面词条不在） |
| 安装与迁移 | `aei init` 全新安装；迁移脚本连续性校验 |
| 健康检查 | `aei doctor`；`GET /api/health` |
| 三链路复演 | 经验录入→萃取→固化；对话创建→预览→提交；工作台选 Agent→提问→终态 `succeeded` |

> 关于 `aei doctor` 的告警（实测）：开发态默认带 `c01.dev-provider` / `c03.tokenizer` 两处替身，故退出码为 1（存在 warning），属预期；此外 C16 流式通道、C30 离线包签名、C32 config、C33 analyzer 会以「能力边界（capability）」报 warning——这些能力已按设计移除/不装配，不是故障；C03 文档注入与 C15 文档上传已随端口/装配删除，不再出现在告警中。`aei doctor` 只应保留替身与上述能力边界两类 warning，不应出现 `KindFault` 项。
