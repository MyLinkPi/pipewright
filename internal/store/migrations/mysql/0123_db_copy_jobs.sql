-- 0123 db_copy_jobs(MySQL):数据库复制/同步(表语义同 SQLite 0123)。
-- 幂等由 schema_migrations 一次性保证。
CREATE TABLE IF NOT EXISTS db_copy_jobs (
    id                 VARCHAR(64)  PRIMARY KEY,
    source_instance_id VARCHAR(64)  NOT NULL,
    source_database    VARCHAR(128) NOT NULL,
    target_instance_id VARCHAR(64)  NOT NULL,
    target_database    VARCHAR(128) NOT NULL,
    tables             TEXT         NOT NULL,
    status             VARCHAR(16)  NOT NULL DEFAULT 'running',
    phase              VARCHAR(16)  NOT NULL DEFAULT '',
    error              TEXT         NOT NULL,
    created_at         VARCHAR(32)  NOT NULL,
    finished_at        VARCHAR(32)  NOT NULL DEFAULT ''
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;

CREATE INDEX idx_db_copy_jobs_target ON db_copy_jobs (target_instance_id, target_database);
CREATE INDEX idx_db_copy_jobs_source ON db_copy_jobs (source_instance_id);