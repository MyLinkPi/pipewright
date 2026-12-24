-- 0127 服务注册网关(SQLite):客户端最大请求体(client_max_body_size)。
-- Nginx 默认 1m 会导致上传/大请求 413;默认放宽到 512m(与平台 HTTPS vhost 一致)。
-- 合法形态:'0'(不限制)或正整数带可选 k/m/g 后缀;存量行同步回填 512m,下次 apply 生效。
ALTER TABLE service_reg_settings ADD COLUMN client_max_body_size TEXT NOT NULL DEFAULT '512m';
