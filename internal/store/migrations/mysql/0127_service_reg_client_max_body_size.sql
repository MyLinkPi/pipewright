-- 0127 服务注册网关(MySQL):结构同 SQLite 版(客户端最大请求体 client_max_body_size)。
-- '0' = 不限制;否则正整数 + 可选 k/m/g 后缀。默认 512m,下次 apply 下发网关容器。
ALTER TABLE service_reg_settings ADD COLUMN client_max_body_size VARCHAR(16) NOT NULL DEFAULT '512m';
