-- 0121 mesh(SQLite):wss 443 监听 —— 平台节点额外以 wss://0.0.0.0:443 监听,供
--   受限网络的节点以标准 HTTPS 端口入网(启用时监听集收敛为 tcp/udp 11010 + wss
--   11012/443;默认关闭,不传 --listeners 保持 EasyTier 默认监听)。
ALTER TABLE mesh_settings ADD COLUMN listen_wss_443 INTEGER NOT NULL DEFAULT 0;
