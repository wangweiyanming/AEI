-- AEI Framework Lite 基线 schema（0001）：只包含 Lite 使用的表。
-- 六个被删除模块的旧表/旧迁移不保留，也不做旧版升级兼容。

-- 六个被删除模块的旧表/旧迁移不保留，也不做旧版升级兼容。

CREATE TABLE IF NOT EXISTS audit_events (
    id           TEXT PRIMARY KEY,
    ts           TEXT NOT NULL,
    actor        TEXT NOT NULL,
    action       TEXT NOT NULL,
    object       TEXT NOT NULL,
    result       TEXT NOT NULL,
    reason       TEXT,
    trace_id     TEXT,
    tenant_id    TEXT NOT NULL,
    details      TEXT
);

CREATE INDEX IF NOT EXISTS idx_audit_tenant_ts ON audit_events (tenant_id, ts);

CREATE INDEX IF NOT EXISTS idx_audit_action ON audit_events (action, ts);

CREATE TABLE IF NOT EXISTS iam_accounts (
    username   TEXT PRIMARY KEY,
    tenant_id  TEXT NOT NULL,
    hash       TEXT NOT NULL,
    disabled   INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_iam_accounts_tenant ON iam_accounts (tenant_id, username);

CREATE TABLE IF NOT EXISTS iam_roles (
    subject    TEXT NOT NULL,
    role       TEXT NOT NULL,
    tenant_id  TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (subject, role)
);

CREATE TABLE IF NOT EXISTS iam_api_keys (
    key_id      TEXT PRIMARY KEY,
    subject     TEXT NOT NULL,
    tenant_id   TEXT NOT NULL,
    secret_hash TEXT NOT NULL,
    scopes      TEXT NOT NULL,
    expires_at  TEXT NOT NULL,
    revoked     INTEGER NOT NULL DEFAULT 0,
    created_at  TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_iam_api_keys_subject ON iam_api_keys (subject);

CREATE TABLE IF NOT EXISTS tenant_registry (
    tenant_id       TEXT PRIMARY KEY,
    idempotency_key TEXT NOT NULL DEFAULT '',
    payload         TEXT NOT NULL,
    created_at      TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS tenant_memberships (
    tenant_id  TEXT NOT NULL,
    user_id    TEXT NOT NULL,
    payload    TEXT NOT NULL,
    created_at TEXT NOT NULL,
    PRIMARY KEY (tenant_id, user_id)
);

CREATE TABLE IF NOT EXISTS tenant_distributions (
    distribution_id TEXT PRIMARY KEY,
    tenant_id        TEXT NOT NULL,
    payload          TEXT NOT NULL,
    created_at       TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS decision_chain (
    seq                INTEGER PRIMARY KEY AUTOINCREMENT,
    id                 TEXT NOT NULL UNIQUE,
    trace_id           TEXT NOT NULL,
    agent_id           TEXT NOT NULL,
    step               TEXT NOT NULL,
    actor              TEXT NOT NULL,
    payload            TEXT NOT NULL,
    refs               TEXT NOT NULL DEFAULT '[]',
    config_fingerprint TEXT NOT NULL DEFAULT '',
    ts                 TEXT NOT NULL,
    tenant_id          TEXT NOT NULL DEFAULT '',
    hash               TEXT NOT NULL,
    prev_hash          TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_decision_chain_trace ON decision_chain(trace_id, seq);

CREATE INDEX IF NOT EXISTS idx_decision_chain_ts ON decision_chain(ts);

CREATE TABLE IF NOT EXISTS credential_registry (
    seq             INTEGER PRIMARY KEY AUTOINCREMENT,
    ref             TEXT NOT NULL UNIQUE,
    payload         TEXT NOT NULL,
    tenant_id       TEXT NOT NULL DEFAULT '',
    created_at      TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS vault_idempotency (
    idempotency_key TEXT PRIMARY KEY,
    version         TEXT NOT NULL,
    ref             TEXT NOT NULL,
    sum             TEXT NOT NULL,
    tenant_id       TEXT NOT NULL DEFAULT '',
    created_at      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_credential_registry_tenant ON credential_registry(tenant_id);

CREATE TABLE IF NOT EXISTS mask_rule_registry (
    seq         INTEGER PRIMARY KEY AUTOINCREMENT,
    rule_id     TEXT NOT NULL UNIQUE,
    field_path  TEXT NOT NULL,
    payload     TEXT NOT NULL,
    tenant_id   TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_mask_rule_registry_tenant ON mask_rule_registry(tenant_id);

CREATE TABLE IF NOT EXISTS memory_entries (
    seq         INTEGER PRIMARY KEY AUTOINCREMENT,
    entry_id    TEXT NOT NULL UNIQUE,
    agent_id    TEXT NOT NULL,
    user_id     TEXT NOT NULL,
    kind        TEXT NOT NULL,
    session_id  TEXT NOT NULL DEFAULT '',
    tenant_id   TEXT NOT NULL DEFAULT '',
    payload     TEXT NOT NULL,
    created_at  TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_memory_entries_agent ON memory_entries(agent_id, user_id);

CREATE INDEX IF NOT EXISTS idx_memory_entries_tenant ON memory_entries(tenant_id);

CREATE TABLE IF NOT EXISTS creator_sessions (
    seq        INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id TEXT NOT NULL UNIQUE,
    user_id    TEXT NOT NULL DEFAULT '',
    tenant_id  TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL DEFAULT '',
    payload    TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_creator_sessions_user ON creator_sessions(user_id);

CREATE TABLE IF NOT EXISTS creator_agents (
    seq        INTEGER PRIMARY KEY AUTOINCREMENT,
    agent_id   TEXT NOT NULL UNIQUE,
    owner_id   TEXT NOT NULL DEFAULT '',
    tenant_id  TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL DEFAULT '',
    payload    TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_creator_agents_owner ON creator_agents(owner_id);

CREATE TABLE IF NOT EXISTS creator_snapshots (
    seq        INTEGER PRIMARY KEY AUTOINCREMENT,
    ref        TEXT NOT NULL UNIQUE,
    tenant_id  TEXT NOT NULL DEFAULT '',
    payload    TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS creator_specs (
    seq        INTEGER PRIMARY KEY AUTOINCREMENT,
    ref        TEXT NOT NULL UNIQUE,
    tenant_id  TEXT NOT NULL DEFAULT '',
    payload    TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS agentmgr_profiles (
    seq        INTEGER PRIMARY KEY AUTOINCREMENT,
    agent_id   TEXT NOT NULL UNIQUE,
    user_id    TEXT NOT NULL DEFAULT '',
    name_key   TEXT NOT NULL DEFAULT '',
    tenant_id  TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL DEFAULT '',
    payload    TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_agentmgr_profiles_name
    ON agentmgr_profiles(user_id, name_key);

CREATE TABLE IF NOT EXISTS agentmgr_jobs (
    seq        INTEGER PRIMARY KEY AUTOINCREMENT,
    job_id     TEXT NOT NULL UNIQUE,
    agent_id   TEXT NOT NULL DEFAULT '',
    tenant_id  TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL DEFAULT '',
    payload    TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS workbench_tasks (
    seq         INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id     TEXT NOT NULL UNIQUE,
    agent_id    TEXT NOT NULL DEFAULT '',
    tenant_id   TEXT NOT NULL DEFAULT '',
    subject     TEXT NOT NULL DEFAULT '',
    state       TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL DEFAULT '',
    payload     TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_workbench_tasks_agent ON workbench_tasks(agent_id, seq);

CREATE TABLE IF NOT EXISTS adminconsole_idem (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id    TEXT NOT NULL DEFAULT '',
    subject      TEXT NOT NULL,
    op           TEXT NOT NULL,
    idem_key     TEXT NOT NULL,
    done         INTEGER NOT NULL DEFAULT 0,
    payload      TEXT NOT NULL,
    UNIQUE (tenant_id, subject, op, idem_key)
);

CREATE INDEX IF NOT EXISTS idx_adminconsole_idem_tenant ON adminconsole_idem(tenant_id);

CREATE TABLE IF NOT EXISTS adminconsole_confirms (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    hash         TEXT NOT NULL UNIQUE,
    tenant_id    TEXT NOT NULL DEFAULT '',
    used         INTEGER NOT NULL DEFAULT 0,
    payload      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_adminconsole_confirms_tenant ON adminconsole_confirms(tenant_id);

CREATE TABLE IF NOT EXISTS userportal_locales (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id    TEXT NOT NULL DEFAULT '',
    user_id      TEXT NOT NULL,
    locale       TEXT NOT NULL,
    UNIQUE (tenant_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_userportal_locales_tenant ON userportal_locales(tenant_id);

CREATE TABLE IF NOT EXISTS userportal_idem (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id    TEXT NOT NULL DEFAULT '',
    user_id      TEXT NOT NULL,
    op           TEXT NOT NULL,
    idem_key     TEXT NOT NULL,
    done         INTEGER NOT NULL DEFAULT 0,
    payload      TEXT NOT NULL,
    UNIQUE (tenant_id, user_id, op, idem_key)
);

CREATE INDEX IF NOT EXISTS idx_userportal_idem_tenant ON userportal_idem(tenant_id);

CREATE TABLE IF NOT EXISTS userportal_jobs (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    job_id       TEXT NOT NULL UNIQUE,
    tenant_id    TEXT NOT NULL DEFAULT '',
    user_id      TEXT NOT NULL DEFAULT '',
    payload      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_userportal_jobs_tenant ON userportal_jobs(tenant_id);

CREATE TABLE IF NOT EXISTS userportal_media (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    media_ref    TEXT NOT NULL UNIQUE,
    tenant_id    TEXT NOT NULL DEFAULT '',
    user_id      TEXT NOT NULL DEFAULT '',
    payload      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_userportal_media_tenant ON userportal_media(tenant_id);

CREATE TABLE IF NOT EXISTS isolation_instances (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    instance_id  TEXT NOT NULL UNIQUE,
    tenant_id    TEXT NOT NULL DEFAULT '',
    payload      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_isolation_instances_tenant ON isolation_instances(tenant_id);

CREATE TABLE IF NOT EXISTS oidc_auth_requests (
    state        TEXT PRIMARY KEY,
    tenant_id    TEXT NOT NULL DEFAULT '',
    verifier     TEXT NOT NULL,
    nonce        TEXT NOT NULL,
    redirect_uri TEXT NOT NULL,
    expires_at   INTEGER NOT NULL,
    consumed     INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_oidc_auth_requests_tenant ON oidc_auth_requests(tenant_id);

CREATE INDEX IF NOT EXISTS idx_oidc_auth_requests_expiry ON oidc_auth_requests(expires_at);

CREATE TABLE IF NOT EXISTS rawexp_records (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    record_id    TEXT NOT NULL UNIQUE,
    tenant_id    TEXT NOT NULL DEFAULT '',
    payload      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_rawexp_records_tenant ON rawexp_records(tenant_id);

CREATE TABLE IF NOT EXISTS rawexp_wal (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    record_id    TEXT NOT NULL,
    tenant_id    TEXT NOT NULL DEFAULT '',
    payload      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_rawexp_wal_tenant ON rawexp_wal(tenant_id);

CREATE TABLE IF NOT EXISTS pkgrepo_packages (
    seq        INTEGER PRIMARY KEY AUTOINCREMENT,
    domain     TEXT NOT NULL,
    name       TEXT NOT NULL,
    version    TEXT NOT NULL,
    tenant_id  TEXT NOT NULL DEFAULT '',
    payload    TEXT NOT NULL,
    UNIQUE (domain, name, version)
);

CREATE INDEX IF NOT EXISTS idx_pkgrepo_packages_tenant ON pkgrepo_packages(tenant_id);

CREATE TABLE IF NOT EXISTS pkgrepo_current (
    seq        INTEGER PRIMARY KEY AUTOINCREMENT,
    domain     TEXT NOT NULL,
    name       TEXT NOT NULL,
    tenant_id  TEXT NOT NULL DEFAULT '',
    version    TEXT NOT NULL,
    UNIQUE (domain, name)
);

CREATE INDEX IF NOT EXISTS idx_pkgrepo_current_tenant ON pkgrepo_current(tenant_id);
