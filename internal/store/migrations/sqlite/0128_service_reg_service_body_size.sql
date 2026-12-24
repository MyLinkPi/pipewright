-- 0128 服务注册(SQLite):服务级最大请求体覆盖(service_reg_services.client_max_body_size)。
-- '' = 跟随网关设置(service_reg_settings.client_max_body_size);非空覆盖该服务 location 的
-- client_max_body_size。存量行默认 ''(零变化)。
ALTER TABLE service_reg_services ADD COLUMN client_max_body_size TEXT NOT NULL DEFAULT '';
