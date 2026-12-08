-- 0120 db_backup_compression:实例备份压缩方式(none|gzip|zstd)。
--   默认 none,升级不改变旧行为;手动与定时备份共用(RunBackup 自取配置)。
--   恢复侧按文件魔数嗅探解压,不依赖扩展名,旧裸文件透明兼容。
ALTER TABLE db_instances ADD COLUMN backup_compression TEXT NOT NULL DEFAULT 'none';
ALTER TABLE redis_instances ADD COLUMN backup_compression TEXT NOT NULL DEFAULT 'none';
