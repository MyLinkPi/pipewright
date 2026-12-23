-- 0126 服务注册网关(SQLite):忽略代理缓冲(disable_buffering)。
-- 用于 SSE / 流式响应上游:开启后网关渲染 proxy_buffering off、长读超时与 X-Accel-Buffering: no。
-- 存量行保持 0(默认开启缓冲,渲染零变化)。
ALTER TABLE service_reg_services ADD COLUMN disable_buffering INTEGER NOT NULL DEFAULT 0;
