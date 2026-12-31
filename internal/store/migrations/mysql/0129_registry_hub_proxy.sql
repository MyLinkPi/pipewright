-- 0129 registry_hub 新增 proxy_url(MySQL):语义同 sqlite 版 —— 上游 registry 代理地址,
-- 不启用内置镜像仓库时用于统一生成各机 daemon.json 的 registry-mirrors。
ALTER TABLE registry_hub_config ADD COLUMN proxy_url VARCHAR(512) NOT NULL DEFAULT '';
