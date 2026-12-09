-- 0122 mesh(SQLite):中转模式 —— 本节点仅连接显式配置的对端(--disable-p2p),
--   其余节点经中继可达;受限网络下向其他节点端口的 P2P 直连会被防火墙断网。默认关闭。
ALTER TABLE mesh_settings ADD COLUMN relay_only INTEGER NOT NULL DEFAULT 0;
