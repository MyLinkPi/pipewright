-- 0129 registry_hub 新增 proxy_url:上游 registry 代理地址(空 = 未配置)。
-- 不启用内置镜像仓库时,daemon.json 下发把各机 registry-mirrors 统一指向该代理;
-- 启用内置镜像仓库时仍由本平台缓存 registry 接管,此值不生效。
ALTER TABLE registry_hub_config ADD COLUMN proxy_url TEXT NOT NULL DEFAULT '';
