-- 0128 服务注册(MySQL):结构同 SQLite 版(服务级最大请求体覆盖)。
-- '' = 跟随网关默认;非空如 '512m' / '2g' / '0'(不限)。
ALTER TABLE service_reg_services ADD COLUMN client_max_body_size VARCHAR(16) NOT NULL DEFAULT '';
