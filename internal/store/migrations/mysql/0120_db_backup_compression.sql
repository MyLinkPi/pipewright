-- 0120 db_backup_compression(MySQL):实例备份压缩方式(表语义同 SQLite 0120)。
-- ALTER 无 IF NOT EXISTS,幂等由 schema_migrations 一次性保证。
ALTER TABLE db_instances ADD COLUMN backup_compression VARCHAR(16) NOT NULL DEFAULT 'none';
ALTER TABLE redis_instances ADD COLUMN backup_compression VARCHAR(16) NOT NULL DEFAULT 'none';
