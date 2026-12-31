-- AEI Framework Lite 基线 schema（0001）：只包含 Lite 使用的表。
-- 六个被删除模块的旧表/旧迁移不保留，也不做旧版升级兼容。

CREATE TABLE IF NOT EXISTS creator_sessions (
    seq        BIGSERIAL PRIMARY KEY,
    session_id TEXT NOT NULL UNIQUE,
    user_id    TEXT NOT NULL DEFAULT '',
    tenant_id  TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL DEFAULT '',
    payload    TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_creator_sessions_user ON creator_sessions(user_id);

CREATE TABLE IF NOT EXISTS creator_agents (
    seq        BIGSERIAL PRIMARY KEY,
    agent_id   TEXT NOT NULL UNIQUE,
    owner_id   TEXT NOT NULL DEFAULT '',
    tenant_id  TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL DEFAULT '',
    payload    TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_creator_agents_owner ON creator_agents(owner_id);

CREATE TABLE IF NOT EXISTS creator_snapshots (
    seq        BIGSERIAL PRIMARY KEY,
    ref        TEXT NOT NULL UNIQUE,
    tenant_id  TEXT NOT NULL DEFAULT '',
    payload    TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS creator_specs (
    seq        BIGSERIAL PRIMARY KEY,
    ref        TEXT NOT NULL UNIQUE,
    tenant_id  TEXT NOT NULL DEFAULT '',
    payload    TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS agentmgr_profiles (
    seq        BIGSERIAL PRIMARY KEY,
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
    seq        BIGSERIAL PRIMARY KEY,
    job_id     TEXT NOT NULL UNIQUE,
    agent_id   TEXT NOT NULL DEFAULT '',
    tenant_id  TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL DEFAULT '',
    payload    TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS workbench_tasks (
    seq         BIGSERIAL PRIMARY KEY,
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
    seq          BIGSERIAL PRIMARY KEY,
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
    seq          BIGSERIAL PRIMARY KEY,
    hash         TEXT NOT NULL UNIQUE,
    tenant_id    TEXT NOT NULL DEFAULT '',
    used         INTEGER NOT NULL DEFAULT 0,
    payload      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_adminconsole_confirms_tenant ON adminconsole_confirms(tenant_id);

CREATE TABLE IF NOT EXISTS userportal_locales (
    seq          BIGSERIAL PRIMARY KEY,
    tenant_id    TEXT NOT NULL DEFAULT '',
    user_id      TEXT NOT NULL,
    locale       TEXT NOT NULL,
    UNIQUE (tenant_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_userportal_locales_tenant ON userportal_locales(tenant_id);

CREATE TABLE IF NOT EXISTS userportal_idem (
    seq          BIGSERIAL PRIMARY KEY,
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
    seq          BIGSERIAL PRIMARY KEY,
    job_id       TEXT NOT NULL UNIQUE,
    tenant_id    TEXT NOT NULL DEFAULT '',
    user_id      TEXT NOT NULL DEFAULT '',
    payload      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_userportal_jobs_tenant ON userportal_jobs(tenant_id);

CREATE TABLE IF NOT EXISTS userportal_media (
    seq          BIGSERIAL PRIMARY KEY,
    media_ref    TEXT NOT NULL UNIQUE,
    tenant_id    TEXT NOT NULL DEFAULT '',
    user_id      TEXT NOT NULL DEFAULT '',
    payload      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_userportal_media_tenant ON userportal_media(tenant_id);

CREATE TABLE IF NOT EXISTS isolation_instances (
    seq          BIGSERIAL PRIMARY KEY,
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
    expires_at   BIGINT NOT NULL,
    consumed     INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_oidc_auth_requests_tenant ON oidc_auth_requests(tenant_id);

CREATE INDEX IF NOT EXISTS idx_oidc_auth_requests_expiry ON oidc_auth_requests(expires_at);

CREATE TABLE IF NOT EXISTS rawexp_records (
    seq          BIGSERIAL PRIMARY KEY,
    record_id    TEXT NOT NULL UNIQUE,
    tenant_id    TEXT NOT NULL DEFAULT '',
    payload      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_rawexp_records_tenant ON rawexp_records(tenant_id);

CREATE TABLE IF NOT EXISTS rawexp_wal (
    seq          BIGSERIAL PRIMARY KEY,
    record_id    TEXT NOT NULL,
    tenant_id    TEXT NOT NULL DEFAULT '',
    payload      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_rawexp_wal_tenant ON rawexp_wal(tenant_id);

CREATE TABLE IF NOT EXISTS pkgrepo_packages (
    seq        BIGSERIAL PRIMARY KEY,
    domain     TEXT NOT NULL,
    name       TEXT NOT NULL,
    version    TEXT NOT NULL,
    tenant_id  TEXT NOT NULL DEFAULT '',
    payload    TEXT NOT NULL,
    UNIQUE (domain, name, version)
);

CREATE INDEX IF NOT EXISTS idx_pkgrepo_packages_tenant ON pkgrepo_packages(tenant_id);

CREATE TABLE IF NOT EXISTS pkgrepo_current (
    seq        BIGSERIAL PRIMARY KEY,
    domain     TEXT NOT NULL,
    name       TEXT NOT NULL,
    tenant_id  TEXT NOT NULL DEFAULT '',
    version    TEXT NOT NULL,
    UNIQUE (domain, name)
);

CREATE INDEX IF NOT EXISTS idx_pkgrepo_current_tenant ON pkgrepo_current(tenant_id);
