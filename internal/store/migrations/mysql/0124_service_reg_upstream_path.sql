-- 0124 服务注册网关(MySQL):结构同 SQLite 版(上游基础路径 upstream_path)。
-- '' = 根路径;否则以 / 开头、无尾斜杠。存量行保持 ''(渲染零变化)。
ALTER TABLE service_reg_services ADD COLUMN upstream_path VARCHAR(255) NOT NULL DEFAULT '';