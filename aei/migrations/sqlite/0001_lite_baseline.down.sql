-- 回滚 Lite 基线。

-- 回滚 Lite 基线。

DROP TABLE IF EXISTS audit_events;

DROP TABLE IF EXISTS iam_roles;

DROP TABLE IF EXISTS iam_accounts;

DROP TABLE IF EXISTS iam_api_keys;

DROP TABLE IF EXISTS tenant_distributions;

DROP TABLE IF EXISTS tenant_memberships;

DROP TABLE IF EXISTS tenant_registry;

DROP TABLE IF EXISTS decision_chain;

DROP TABLE IF EXISTS vault_idempotency;

DROP TABLE IF EXISTS credential_registry;

DROP TABLE IF EXISTS mask_rule_registry;

DROP TABLE IF EXISTS memory_entries;

DROP TABLE IF EXISTS creator_specs;

DROP TABLE IF EXISTS creator_snapshots;

DROP TABLE IF EXISTS creator_agents;

DROP TABLE IF EXISTS creator_sessions;

DROP TABLE IF EXISTS agentmgr_jobs;

DROP TABLE IF EXISTS agentmgr_profiles;

DROP TABLE IF EXISTS workbench_tasks;

DROP TABLE IF EXISTS userportal_media;

DROP TABLE IF EXISTS userportal_jobs;

DROP TABLE IF EXISTS userportal_idem;

DROP TABLE IF EXISTS userportal_locales;

DROP TABLE IF EXISTS adminconsole_confirms;

DROP TABLE IF EXISTS adminconsole_idem;

DROP TABLE IF EXISTS isolation_instances;

DROP TABLE IF EXISTS oidc_auth_requests;

DROP TABLE IF EXISTS rawexp_wal;

DROP TABLE IF EXISTS rawexp_records;

DROP TABLE IF EXISTS pkgrepo_current;

DROP TABLE IF EXISTS pkgrepo_packages;
