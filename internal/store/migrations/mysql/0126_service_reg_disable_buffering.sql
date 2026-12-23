-- 0126 服务注册网关(MySQL):结构同 SQLite 版(忽略代理缓冲 disable_buffering)。
-- 0 = 默认开启缓冲;1 = 反代关闭 proxy_buffering 并放宽长连接超时(SSE/流式)。存量行保持 0。
ALTER TABLE service_reg_services ADD COLUMN disable_buffering TINYINT NOT NULL DEFAULT 0;
