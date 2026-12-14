-- 0124 服务注册网关(SQLite):上游基础路径(upstream_path)。
-- 上游可以挂在非根路径下(如 http://10.0.0.5:3100/test/ 的 /test):网关把请求 URI
-- 重写为 upstream_path + 原路径(勾选剥离前缀时为 upstream_path + 去掉公开前缀的路径)。
-- 归一化形态:'' = 根路径;否则以 / 开头、无尾斜杠。存量行保持 ''(渲染零变化)。
ALTER TABLE service_reg_services ADD COLUMN upstream_path TEXT NOT NULL DEFAULT '';