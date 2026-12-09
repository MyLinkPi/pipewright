-- 0123 db_copy_jobs:数据库复制/同步(功能长在 /databases 页的复制页签)。
--   一行 = 一个复制对:源实例/库 → 目标实例/库(同引擎,跨实例或同实例);
--   tables 为 JSON 数组(空串 = 整库;部分表仅基表);同步 = 重跑同一行
--   (清空目标库对象后按源库现状重建),不另立新记录。
--   status: running|completed|failed;phase: preparing|clearing|dumping|replaying
--   (进度提示,终态清空);实例引用不设外键(实例删除时由领域层连带清理);
--   服务重启时 running 记录置 failed(手动重新同步即可)。
CREATE TABLE IF NOT EXISTS db_copy_jobs (
    id                 TEXT PRIMARY KEY,
    source_instance_id TEXT NOT NULL,
    source_database    TEXT NOT NULL,
    target_instance_id TEXT NOT NULL,
    target_database    TEXT NOT NULL,
    tables             TEXT NOT NULL DEFAULT '',
    status             TEXT NOT NULL DEFAULT 'running',
    phase              TEXT NOT NULL DEFAULT '',
    error              TEXT NOT NULL DEFAULT '',
    created_at         TEXT NOT NULL,
    finished_at        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_db_copy_jobs_target ON db_copy_jobs (target_instance_id, target_database);
CREATE INDEX IF NOT EXISTS idx_db_copy_jobs_source ON db_copy_jobs (source_instance_id);