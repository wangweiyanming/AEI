-- 以 Agent 为中心的经验归属域与专业范围投影（C33）。
CREATE TABLE IF NOT EXISTS userportal_agent_scopes (
    seq          INTEGER PRIMARY KEY AUTOINCREMENT,
    scope_key    TEXT NOT NULL UNIQUE,
    tenant_id    TEXT NOT NULL DEFAULT '',
    user_id      TEXT NOT NULL DEFAULT '',
    agent_id     TEXT NOT NULL,
    payload      TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_userportal_agent_scopes_tenant ON userportal_agent_scopes(tenant_id);
