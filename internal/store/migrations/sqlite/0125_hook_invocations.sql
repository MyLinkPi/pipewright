-- 0125 hook_invocations:流水线 Hook 调试用的逐次调用记录(与 webhook_deliveries 去重账本分离)。
-- 记录实际发起/跳过的 Hook;原始内容限额保存,由 retention 独立定期清理。
CREATE TABLE IF NOT EXISTS hook_invocations (
    id                    TEXT PRIMARY KEY,
    parent_id             TEXT NOT NULL DEFAULT '',
    project_id            TEXT NULL,
    run_id                TEXT NOT NULL DEFAULT '',
    stage_id              TEXT NOT NULL DEFAULT '',
    stage_name            TEXT NOT NULL DEFAULT '',
    job_id                TEXT NOT NULL DEFAULT '',
    type                  TEXT NOT NULL,
    status                TEXT NOT NULL,
    correlation_id        TEXT NOT NULL DEFAULT '',
    attempt               INTEGER NOT NULL DEFAULT 1,
    context_json          TEXT NOT NULL DEFAULT '{}',
    request_json          TEXT NOT NULL DEFAULT '{}',
    response_json         TEXT NOT NULL DEFAULT '{}',
    raw_body              BLOB NULL,
    raw_body_encoding     TEXT NOT NULL DEFAULT '',
    raw_body_size         INTEGER NOT NULL DEFAULT 0,
    raw_body_truncated    INTEGER NOT NULL DEFAULT 0,
    error                 TEXT NOT NULL DEFAULT '',
    started_at            TEXT NOT NULL,
    finished_at           TEXT NULL,
    duration_ms           INTEGER NOT NULL DEFAULT 0,
    created_at            TEXT NOT NULL,
    updated_at            TEXT NOT NULL,
    FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_hook_invocations_project_started
    ON hook_invocations (project_id, started_at, id);
CREATE INDEX IF NOT EXISTS idx_hook_invocations_run_started
    ON hook_invocations (run_id, started_at, id);
CREATE INDEX IF NOT EXISTS idx_hook_invocations_type_status
    ON hook_invocations (type, status, started_at);
CREATE INDEX IF NOT EXISTS idx_hook_invocations_parent
    ON hook_invocations (parent_id, started_at, id);
CREATE INDEX IF NOT EXISTS idx_hook_invocations_correlation
    ON hook_invocations (correlation_id);
