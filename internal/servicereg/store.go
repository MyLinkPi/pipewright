package servicereg

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/huangchengsir/pipewright/internal/store"
)

// settingsID 是 service_reg_settings 的单行主键(全库仅此一行)。
const settingsID = "default"

// 默认值(New/迁移之外,代码层的兜底单例)。
const (
	defaultNginxImage    = "nginx:stable-alpine"
	defaultNetwork       = "pipewright-gateway"
	defaultContainerName = "pipewright-nginx"
	defaultVolumeName    = "pipewright_nginx"
	// defaultStaticRoot 是静态发布根目录(各网关主机上的同一路径约定,bind mount 只读挂进
	// 网关容器;每个静态服务占 <root>/<serviceID>/ 一级,releases/ + current 软链切换)。
	defaultStaticRoot = "/var/lib/pipewright-nginx/static"
	// defaultClientMaxBodySize 默认请求体上限(与平台 HTTPS vhost 一致;nginx 原生默认 1m 太小)。
	defaultClientMaxBodySize = "512m"
)

// storedSettings 是 settings 的内部存储表示(目前与 Settings 同形,保留包装以便将来扩展)。
type storedSettings struct {
	Settings
}

// Store 持久化服务注册网关(参数化 SQL,sqlite/mysql 两方言一致)。
type Store struct {
	db *sql.DB
}

// NewStore 构造持久层。
func NewStore(db *sql.DB) *Store { return &Store{db: db} }

// ---------- settings ----------

// getOrCreateSettings 读取网关设置单例;不存在则插入默认行后回读(幂等)。
func (s *Store) getOrCreateSettings(ctx context.Context) (*Settings, error) {
	st, err := s.getSettings(ctx)
	if err == nil {
		return &st.Settings, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, ierr := s.db.ExecContext(ctx,
		`INSERT INTO service_reg_settings
		   (id, server_id, http_port, https_port, local_http_port, local_https_port, image, network, container_name, volume_name,
		    static_root, client_max_body_size, last_apply_at, last_apply_error, created_at, updated_at)
		 VALUES (?, '', 80, 443, 18080, 18443, ?, ?, ?, ?, ?, ?, '', '', ?, ?)`,
		settingsID, defaultNginxImage, defaultNetwork, defaultContainerName, defaultVolumeName,
		defaultStaticRoot, defaultClientMaxBodySize, now, now,
	)
	if ierr != nil {
		// 并发初始化撞唯一键 → 回读即可。
		if !store.IsUniqueErr(ierr) {
			return nil, fmt.Errorf("servicereg: insert settings: %w", ierr)
		}
	}
	st, err = s.getSettings(ctx)
	if err != nil {
		return nil, err
	}
	return &st.Settings, nil
}

// getSettings 读取设置单例;不存在 → ErrNotFound。
func (s *Store) getSettings(ctx context.Context) (*storedSettings, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT server_id, server_ids, http_port, https_port, COALESCE(local_http_port,18080), COALESCE(local_https_port,18443), image, network, container_name, volume_name,
		        static_root, COALESCE(client_max_body_size, '512m'), last_apply_at, last_apply_error, last_apply_errors, created_at, updated_at
		 FROM service_reg_settings WHERE id = ?`, settingsID)
	return scanSettings(row)
}

// updateSettings 落库设置(全部列;调用方已校验)。server_id 恒与 server_ids[0] 同步:
// 旧二进制读新库仍取到第一台网关(降级安全)。
func (s *Store) updateSettings(ctx context.Context, st *Settings) error {
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := s.db.ExecContext(ctx,
		`UPDATE service_reg_settings
		 SET server_id = ?, server_ids = ?, http_port = ?, https_port = ?, local_http_port = ?, local_https_port = ?, image = ?, network = ?,
		     container_name = ?, volume_name = ?, static_root = ?, client_max_body_size = ?, updated_at = ?
		 WHERE id = ?`,
		primaryServerID(st.ServerIDs), marshalStrings(st.ServerIDs), st.HTTPPort, st.HTTPSPort,
		st.LocalHTTPPort, st.LocalHTTPSPort, st.Image, st.Network, st.ContainerName, st.VolumeName, st.StaticRoot,
		normalizeClientMaxBodySize(st.ClientMaxBodySize), now, settingsID,
	)
	if err != nil {
		return fmt.Errorf("servicereg: update settings: %w", err)
	}
	return nil
}

// setApplyResult 回写最近一轮编排结果(成功 errText/serverErrs 均空;逐台明细进 serverErrs)。
func (s *Store) setApplyResult(ctx context.Context, at time.Time, errText string, serverErrs map[string]string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE service_reg_settings SET last_apply_at = ?, last_apply_error = ?, last_apply_errors = ?, updated_at = ? WHERE id = ?`,
		at.UTC().Format(time.RFC3339), truncate(errText, 2000), truncate(marshalErrMap(serverErrs), 2000),
		at.UTC().Format(time.RFC3339), settingsID)
	if err != nil {
		return fmt.Errorf("servicereg: set apply result: %w", err)
	}
	return nil
}

func scanSettings(sc scanner) (*storedSettings, error) {
	var (
		st          storedSettings
		lastApply   sql.NullString
		lastErr     sql.NullString
		srvIDs      sql.NullString
		lastSrvErrs sql.NullString
		createdStr  string
		updatedStr  string
	)
	if err := sc.Scan(
		&st.ServerID, &srvIDs, &st.HTTPPort, &st.HTTPSPort, &st.LocalHTTPPort, &st.LocalHTTPSPort,
		&st.Image, &st.Network, &st.ContainerName,
		&st.VolumeName, &st.StaticRoot, &st.ClientMaxBodySize, &lastApply, &lastErr, &lastSrvErrs, &createdStr, &updatedStr,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if st.StaticRoot == "" {
		st.StaticRoot = defaultStaticRoot // 旧行/坏行自愈
	}
	if st.ClientMaxBodySize == "" {
		st.ClientMaxBodySize = defaultClientMaxBodySize
	}
	if lastApply.String != "" {
		if t, err := time.Parse(time.RFC3339, lastApply.String); err == nil {
			st.LastApplyAt = t
		}
	}
	st.LastApplyError = lastErr.String
	// 兼容回退:server_ids 空(旧行)→ 用 server_id 单值;server_id 同步兜底(坏行自愈)。
	st.ServerIDs = unmarshalStrings(srvIDs.String)
	if len(st.ServerIDs) == 0 && st.ServerID != "" {
		st.ServerIDs = []string{st.ServerID}
	} else if len(st.ServerIDs) > 0 && st.ServerID == "" {
		st.ServerID = st.ServerIDs[0]
	}
	st.LastApplyErrors = unmarshalErrMap(lastSrvErrs.String)
	st.CreatedAt = parseTime(createdStr)
	st.UpdatedAt = parseTime(updatedStr)
	return &st, nil
}

// ---------- forward 路由托管账本(0085) ----------

// getForwardRoutes 读取网关机 /32 路由托管账本(server_id → [对端网关 IP];空 map = 从未下发)。
// 只记录本平台下发的路由,调和删除仅针对账本内的目标。
func (s *Store) getForwardRoutes(ctx context.Context) (map[string][]string, error) {
	var raw string
	err := s.db.QueryRowContext(ctx,
		`SELECT forward_routes FROM service_reg_settings WHERE id = ?`, settingsID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return map[string][]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("servicereg: load forward routes: %w", err)
	}
	out := map[string][]string{}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &out) // 坏值 → 空 map(下轮调和按全量缺失自愈)
	}
	return out, nil
}

// setForwardRoutes 覆写路由托管账本(调和完成后持久化,进程重启后删除侧仍只碰自己的路由)。
func (s *Store) setForwardRoutes(ctx context.Context, m map[string][]string) error {
	b, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("servicereg: marshal forward routes: %w", err)
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE service_reg_settings SET forward_routes = ?, updated_at = ? WHERE id = ?`,
		string(b), time.Now().UTC().Format(time.RFC3339), settingsID)
	if err != nil {
		return fmt.Errorf("servicereg: save forward routes: %w", err)
	}
	return nil
}

// ---------- JSON 列编解码(server_ids / last_apply_errors)----------

// primaryServerID 返回列表第一台(兼容旧 server_id 列);空列表 → ""。
func primaryServerID(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// marshalStrings 规范化写出字符串数组 JSON(空 → "[]")。
func marshalStrings(v []string) string {
	if len(v) == 0 {
		return "[]"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "[]"
	}
	return string(b)
}

// unmarshalStrings 解析字符串数组 JSON;空串/坏值 → nil。
func unmarshalStrings(s string) []string {
	s = strings.TrimSpace(s)
	if s == "" || s == "[]" {
		return nil
	}
	var out []string
	if json.Unmarshal([]byte(s), &out) != nil {
		return nil
	}
	return out
}

// marshalErrMap 规范化写出逐台错误 JSON(空 → "{}")。
func marshalErrMap(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// unmarshalErrMap 解析逐台错误 JSON;空串/坏值 → nil。
func unmarshalErrMap(s string) map[string]string {
	s = strings.TrimSpace(s)
	if s == "" || s == "{}" {
		return nil
	}
	var out map[string]string
	if json.Unmarshal([]byte(s), &out) != nil {
		return nil
	}
	return out
}

// ---------- domains ----------

// insertDomain 落库基域;base_domain 唯一冲突 → ErrDomainTaken。
func (s *Store) insertDomain(ctx context.Context, d *Domain) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO service_reg_domains (id, base_domain, created_at, updated_at) VALUES (?, ?, ?, ?)`,
		d.ID, d.BaseDomain, d.CreatedAt.UTC().Format(time.RFC3339), d.UpdatedAt.UTC().Format(time.RFC3339),
	)
	if err != nil {
		if store.IsUniqueErr(err) {
			return ErrDomainTaken
		}
		return fmt.Errorf("servicereg: insert domain: %w", err)
	}
	return nil
}

// getDomain 读取单个基域;不存在 → ErrNotFound。
func (s *Store) getDomain(ctx context.Context, id string) (*Domain, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, base_domain, cert_subject, cert_expires_at,
		        cert_pem_sealed IS NOT NULL AND LENGTH(cert_pem_sealed) > 0, created_at, updated_at
		 FROM service_reg_domains WHERE id = ?`, id)
	d, err := scanDomain(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return d, nil
}

// listDomains 返回全部基域(创建时间倒序)。
func (s *Store) listDomains(ctx context.Context) ([]Domain, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, base_domain, cert_subject, cert_expires_at,
		        cert_pem_sealed IS NOT NULL AND LENGTH(cert_pem_sealed) > 0, created_at, updated_at
		 FROM service_reg_domains ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, fmt.Errorf("servicereg: list domains: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]Domain, 0)
	for rows.Next() {
		d, err := scanDomain(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

// updateCert 落库证书密文 + 展示元数据;不存在 → ErrNotFound。
func (s *Store) updateCert(ctx context.Context, domainID string, sealedCert, sealedKey []byte, subject, dnsNames string, expires time.Time) (*Domain, error) {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx,
		`UPDATE service_reg_domains
		 SET cert_pem_sealed = ?, key_pem_sealed = ?, cert_subject = ?, cert_expires_at = ?, updated_at = ?
		 WHERE id = ?`,
		sealedCert, sealedKey, subject+", SAN:"+dnsNames, expires.Format(time.RFC3339), now, domainID,
	)
	if err != nil {
		return nil, fmt.Errorf("servicereg: update cert: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	return s.getDomain(ctx, domainID)
}

// clearCert 清空某基域证书(密文/元数据置空);行不存在 → ErrNotFound。
func (s *Store) clearCert(ctx context.Context, domainID string) error {
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := s.db.ExecContext(ctx,
		`UPDATE service_reg_domains
		 SET cert_pem_sealed = NULL, key_pem_sealed = NULL, cert_subject = '', cert_expires_at = '', updated_at = ?
		 WHERE id = ?`, now, domainID)
	if err != nil {
		return fmt.Errorf("servicereg: clear cert: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// getCertSealed 返回某基域的证书密文对(apply 下发时进程内解密;无证书 → ok=false)。
func (s *Store) getCertSealed(ctx context.Context, domainID string) (cert, key []byte, ok bool, err error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT cert_pem_sealed, key_pem_sealed FROM service_reg_domains WHERE id = ?`, domainID)
	var c, k []byte
	if err := row.Scan(&c, &k); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, false, ErrNotFound
		}
		return nil, nil, false, fmt.Errorf("servicereg: read cert: %w", err)
	}
	if len(c) == 0 || len(k) == 0 {
		return nil, nil, false, nil
	}
	return c, k, true, nil
}

// deleteDomain 删除基域及其下全部服务(配置层级联;apply 随后收敛);不存在 → ErrNotFound。
func (s *Store) deleteDomain(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM service_reg_domains WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("servicereg: delete domain: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM service_reg_services WHERE domain_id = ?`, id); err != nil {
		return fmt.Errorf("servicereg: cascade services: %w", err)
	}
	return nil
}

func scanDomain(sc scanner) (*Domain, error) {
	var (
		d        Domain
		hasCert  bool
		expires  sql.NullString
		createdS string
		updatedS string
	)
	if err := sc.Scan(&d.ID, &d.BaseDomain, &d.CertSubject, &expires, &hasCert, &createdS, &updatedS); err != nil {
		return nil, err
	}
	d.HasCert = hasCert
	if expires.String != "" {
		if t, err := time.Parse(time.RFC3339, expires.String); err == nil {
			d.CertExpiresAt = t
		}
	}
	d.CreatedAt = parseTime(createdS)
	d.UpdatedAt = parseTime(updatedS)
	return &d, nil
}

// ---------- services ----------

// joinServiceAliases 把别名列表序列化为库列(逗号分隔;空列表序列化为空串)。
func joinServiceAliases(aliases []string) string {
	return strings.Join(aliases, ",")
}

// splitServiceAliases 反序列化别名库列(空串 = nil)。
func splitServiceAliases(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

// insertService 落库服务;(domain_id,name,path) 唯一冲突 → ErrServiceTaken。
func (s *Store) insertService(ctx context.Context, svc *RegisteredService) error {
	enabled := 0
	if svc.Enabled {
		enabled = 1
	}
	strip := 0
	if svc.StripPathPrefix {
		strip = 1
	}
	edge := 0
	if svc.EdgeHTTPS {
		edge = 1
	}
	nobuf := 0
	if svc.DisableBuffering {
		nobuf = 1
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO service_reg_services
		   (id, domain_id, name, aliases, path, protocol, upstream_kind, upstream, upstream_port, upstream_path,
		    tcp_listen_port, strip_path_prefix, disable_buffering, client_max_body_size, edge_https, enabled, peer_node_id, peer_service_id, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		svc.ID, svc.DomainID, svc.Name, joinServiceAliases(svc.Aliases), svc.Path, svc.Protocol,
		svc.UpstreamKind, svc.Upstream, svc.UpstreamPort, svc.UpstreamPath,
		svc.TCPListenPort, strip, nobuf, svc.ClientMaxBodySize, edge, enabled, svc.PeerNodeID, svc.PeerServiceID,
		svc.CreatedAt.UTC().Format(time.RFC3339), svc.UpdatedAt.UTC().Format(time.RFC3339),
	)
	if err != nil {
		if store.IsUniqueErr(err) {
			return ErrServiceTaken
		}
		return fmt.Errorf("servicereg: insert service: %w", err)
	}
	return nil
}

// getService 读取单个服务;不存在 → ErrNotFound。
func (s *Store) getService(ctx context.Context, id string) (*RegisteredService, error) {
	row := s.db.QueryRowContext(ctx, serviceCols+` WHERE id = ?`, id)
	svc, err := scanService(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return svc, nil
}

const serviceCols = `SELECT id, domain_id, name, aliases, path, protocol, upstream_kind, upstream, upstream_port, upstream_path,
       tcp_listen_port, strip_path_prefix, disable_buffering, client_max_body_size, edge_https, enabled, peer_node_id, peer_service_id, created_at, updated_at FROM service_reg_services`

// listServices 返回全部服务(创建时间倒序)。
func (s *Store) listServices(ctx context.Context) ([]RegisteredService, error) {
	rows, err := s.db.QueryContext(ctx, serviceCols+` ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, fmt.Errorf("servicereg: list services: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]RegisteredService, 0)
	for rows.Next() {
		svc, err := scanService(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *svc)
	}
	return out, rows.Err()
}

// listServicesWithDomain 返回全部服务 + 所属基域名(join 展示用)+ 实例数(列表徽标直显,
// 免前端逐服务再查一次实例)。
func (s *Store) listServicesWithDomain(ctx context.Context) ([]ServiceWithDomain, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT s.id, s.domain_id, s.name, s.aliases, s.path, s.protocol, s.upstream_kind, s.upstream, s.upstream_port,
		        s.upstream_path, s.tcp_listen_port, s.strip_path_prefix, s.disable_buffering, s.client_max_body_size, s.edge_https, s.enabled, s.peer_node_id, s.peer_service_id,
		        s.created_at, s.updated_at, d.base_domain,
		        (SELECT COUNT(*) FROM service_reg_instances i WHERE i.service_id = s.id) AS instance_count
		 FROM service_reg_services s
		 JOIN service_reg_domains d ON d.id = s.domain_id
		 ORDER BY s.created_at DESC, s.id`)
	if err != nil {
		return nil, fmt.Errorf("servicereg: list services with domain: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]ServiceWithDomain, 0)
	for rows.Next() {
		var (
			swd      ServiceWithDomain
			enabled  int
			strip    int
			nobuf    int
			edge     int
			aliases  string
			createdS string
			updatedS string
		)
		if err := rows.Scan(
			&swd.ID, &swd.DomainID, &swd.Name, &aliases, &swd.Path, &swd.Protocol, &swd.UpstreamKind,
			&swd.Upstream, &swd.UpstreamPort, &swd.UpstreamPath, &swd.TCPListenPort, &strip, &nobuf, &swd.ClientMaxBodySize, &edge, &enabled, &swd.PeerNodeID,
			&swd.PeerServiceID, &createdS, &updatedS, &swd.BaseDomain,
			&swd.InstanceCount,
		); err != nil {
			return nil, err
		}
		swd.Aliases = splitServiceAliases(aliases)
		swd.StripPathPrefix = strip != 0
		swd.DisableBuffering = nobuf != 0
		swd.EdgeHTTPS = edge != 0
		swd.Enabled = enabled != 0
		swd.CreatedAt = parseTime(createdS)
		swd.UpdatedAt = parseTime(updatedS)
		out = append(out, swd)
	}
	return out, rows.Err()
}

// updateService 全量更新服务列(调用方已校验);不存在 → ErrNotFound。
func (s *Store) updateService(ctx context.Context, svc *RegisteredService) error {
	strip := 0
	if svc.StripPathPrefix {
		strip = 1
	}
	nobuf := 0
	if svc.DisableBuffering {
		nobuf = 1
	}
	edge := 0
	if svc.EdgeHTTPS {
		edge = 1
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE service_reg_services
		 SET name = ?, aliases = ?, path = ?, protocol = ?, upstream_kind = ?, upstream = ?, upstream_port = ?,
		     upstream_path = ?, tcp_listen_port = ?, strip_path_prefix = ?, disable_buffering = ?, client_max_body_size = ?, edge_https = ?, peer_node_id = ?,
		     peer_service_id = ?, updated_at = ?
		 WHERE id = ?`,
		svc.Name, joinServiceAliases(svc.Aliases), svc.Path, svc.Protocol, svc.UpstreamKind, svc.Upstream,
		svc.UpstreamPort, svc.UpstreamPath, svc.TCPListenPort, strip, nobuf, svc.ClientMaxBodySize, edge, svc.PeerNodeID, svc.PeerServiceID,
		svc.UpdatedAt.UTC().Format(time.RFC3339), svc.ID,
	)
	if err != nil {
		if store.IsUniqueErr(err) {
			return ErrServiceTaken
		}
		return fmt.Errorf("servicereg: update service: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// setServiceEnabled 启停服务;不存在 → ErrNotFound。
func (s *Store) setServiceEnabled(ctx context.Context, id string, on bool) error {
	v := 0
	if on {
		v = 1
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE service_reg_services SET enabled = ?, updated_at = ? WHERE id = ?`,
		v, time.Now().UTC().Format(time.RFC3339), id)
	if err != nil {
		return fmt.Errorf("servicereg: set enabled: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// deleteService 删除服务;不存在 → ErrNotFound。
func (s *Store) deleteService(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM service_reg_services WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("servicereg: delete service: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func scanService(sc scanner) (*RegisteredService, error) {
	var (
		svc      RegisteredService
		enabled  int
		strip    int
		nobuf    int
		edge     int
		aliases  string
		createdS string
		updatedS string
	)
	if err := sc.Scan(
		&svc.ID, &svc.DomainID, &svc.Name, &aliases, &svc.Path, &svc.Protocol, &svc.UpstreamKind,
		&svc.Upstream, &svc.UpstreamPort, &svc.UpstreamPath, &svc.TCPListenPort, &strip, &nobuf, &svc.ClientMaxBodySize, &edge, &enabled, &svc.PeerNodeID,
		&svc.PeerServiceID, &createdS, &updatedS,
	); err != nil {
		return nil, err
	}
	svc.Aliases = splitServiceAliases(aliases)
	svc.StripPathPrefix = strip != 0
	svc.DisableBuffering = nobuf != 0
	svc.EdgeHTTPS = edge != 0
	svc.Enabled = enabled != 0
	svc.CreatedAt = parseTime(createdS)
	svc.UpdatedAt = parseTime(updatedS)
	return &svc, nil
}

// scanner 抽象 *sql.Row 与 *sql.Rows 的 Scan。
type scanner interface {
	Scan(dest ...any) error
}

// ---------- instances(0051 单机模型 → 0068 集群模型) ----------

const instanceCols = `SELECT id, service_id, server_id, container, port, host_port, attached, created_at, updated_at
FROM service_reg_instances`

// insertInstance 落库实例;(service_id, server_id, container) 唯一冲突 → ErrInstanceTaken。
func (s *Store) insertInstance(ctx context.Context, i *Instance) error {
	attached := 0
	if i.Attached {
		attached = 1
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO service_reg_instances (id, service_id, server_id, container, port, host_port, attached, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		i.ID, i.ServiceID, i.ServerID, i.Container, i.Port, i.HostPort, attached,
		i.CreatedAt.UTC().Format(time.RFC3339), i.UpdatedAt.UTC().Format(time.RFC3339),
	)
	if err != nil {
		if store.IsUniqueErr(err) {
			return ErrInstanceTaken
		}
		return fmt.Errorf("servicereg: insert instance: %w", err)
	}
	return nil
}

// findInstanceForUpsert 定位 upsert 目标行:先精确 (service, server, container);
// 未命中且 container 非空 → 认领同 (service, container) 的遗留行(server_id=”,0068 前单机
// 模型)。都没有 → nil(调用方插入新行)。
func (s *Store) findInstanceForUpsert(ctx context.Context, serviceID, serverID, container string) *Instance {
	if container == "" {
		row := s.db.QueryRowContext(ctx, instanceCols+
			` WHERE service_id = ? AND server_id = ? AND container = ''`, serviceID, serverID)
		if i, err := scanInstance(row); err == nil {
			return i
		}
		return nil
	}
	row := s.db.QueryRowContext(ctx, instanceCols+
		` WHERE service_id = ? AND server_id = ? AND container = ?`, serviceID, serverID, container)
	if i, err := scanInstance(row); err == nil {
		return i
	}
	row = s.db.QueryRowContext(ctx, instanceCols+
		` WHERE service_id = ? AND server_id = '' AND container = ?`, serviceID, container)
	if i, err := scanInstance(row); err == nil {
		return i
	}
	return nil
}

// updateInstanceEndpoint 更新实例端点(EnsureInstance 用):归属/attached 恒更新;
// port / hostPort <=0 表示「保持原值」(容器轮转前 ensure 不覆盖既有宿主端口,Swap 负责)。
func (s *Store) updateInstanceEndpoint(ctx context.Context, id, serverID string, port, hostPort int, attached bool) error {
	v := 0
	if attached {
		v = 1
	}
	sets := []string{"server_id = ?", "attached = ?", "updated_at = ?"}
	args := []any{serverID, v, time.Now().UTC().Format(time.RFC3339)}
	if port > 0 {
		sets = append(sets, "port = ?")
		args = append(args, port)
	}
	if hostPort > 0 {
		sets = append(sets, "host_port = ?")
		args = append(args, hostPort)
	}
	args = append(args, id)
	res, err := s.db.ExecContext(ctx,
		`UPDATE service_reg_instances SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	if err != nil {
		if store.IsUniqueErr(err) {
			return ErrInstanceTaken
		}
		return fmt.Errorf("servicereg: update instance endpoint: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// deleteInstancesNotIn 删除该服务下 server_id 不在列表内的实例(含遗留 ” 行)。
func (s *Store) deleteInstancesNotIn(ctx context.Context, serviceID string, serverIDs []string) (int64, error) {
	// 动态 NOT IN 占位;列表空 → 删全量(该服务已无覆盖服务器)。
	sqlText := `DELETE FROM service_reg_instances WHERE service_id = ?`
	args := []any{serviceID}
	if len(serverIDs) > 0 {
		ph := strings.Repeat("?,", len(serverIDs))
		sqlText += ` AND server_id NOT IN (` + strings.TrimSuffix(ph, ",") + `)`
		for _, sid := range serverIDs {
			args = append(args, sid)
		}
	}
	res, err := s.db.ExecContext(ctx, sqlText, args...)
	if err != nil {
		return 0, fmt.Errorf("servicereg: prune instances: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// deleteInstancesByService 级联删除服务的全部实例(删服务时调用)。
func (s *Store) deleteInstancesByService(ctx context.Context, serviceID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM service_reg_instances WHERE service_id = ?`, serviceID); err != nil {
		return fmt.Errorf("servicereg: cascade instances: %w", err)
	}
	return nil
}

// getInstance 读取单个实例;不存在 → ErrNotFound。
func (s *Store) getInstance(ctx context.Context, id string) (*Instance, error) {
	row := s.db.QueryRowContext(ctx, instanceCols+` WHERE id = ?`, id)
	i, err := scanInstance(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return i, nil
}

// getInstanceBySlot 按(服务, 服务器, 容器)取实例;不存在 → ErrNotFound。
func (s *Store) getInstanceBySlot(ctx context.Context, serviceID, serverID, container string) (*Instance, error) {
	row := s.db.QueryRowContext(ctx, instanceCols+
		` WHERE service_id = ? AND server_id = ? AND container = ?`, serviceID, serverID, container)
	i, err := scanInstance(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return i, nil
}

// listInstances 返回某服务的全部实例(创建时间正序)。
func (s *Store) listInstances(ctx context.Context, serviceID string) ([]Instance, error) {
	rows, err := s.db.QueryContext(ctx, instanceCols+` WHERE service_id = ? ORDER BY created_at ASC, id`, serviceID)
	if err != nil {
		return nil, fmt.Errorf("servicereg: list instances: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]Instance, 0)
	for rows.Next() {
		i, err := scanInstance(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *i)
	}
	return out, rows.Err()
}

// listAllInstances 返回全部实例(渲染 / deploy 反查用)。
func (s *Store) listAllInstances(ctx context.Context) ([]Instance, error) {
	rows, err := s.db.QueryContext(ctx, instanceCols+` ORDER BY created_at ASC, id`)
	if err != nil {
		return nil, fmt.Errorf("servicereg: list all instances: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make([]Instance, 0)
	for rows.Next() {
		i, err := scanInstance(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *i)
	}
	return out, rows.Err()
}

// setInstanceAttached 摘/挂实例;不存在 → ErrNotFound。
func (s *Store) setInstanceAttached(ctx context.Context, id string, attached bool) error {
	v := 0
	if attached {
		v = 1
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE service_reg_instances SET attached = ?, updated_at = ? WHERE id = ?`,
		v, time.Now().UTC().Format(time.RFC3339), id)
	if err != nil {
		return fmt.Errorf("servicereg: set instance attached: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// updateInstanceSwap 实例行改名 + 宿主端口同步(SwapInstance 用;hostPort<=0 = 保持原值);
// 目标名撞唯一键 → ErrInstanceTaken。
func (s *Store) updateInstanceSwap(ctx context.Context, id, container string, hostPort int) error {
	sets := "container = ?, updated_at = ?"
	args := []any{container, time.Now().UTC().Format(time.RFC3339)}
	if hostPort > 0 {
		sets = "container = ?, host_port = ?, updated_at = ?"
		args = []any{container, hostPort, time.Now().UTC().Format(time.RFC3339)}
	}
	args = append(args, id)
	res, err := s.db.ExecContext(ctx,
		`UPDATE service_reg_instances SET `+sets+` WHERE id = ?`, args...)
	if err != nil {
		if store.IsUniqueErr(err) {
			return ErrInstanceTaken
		}
		return fmt.Errorf("servicereg: update instance container: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// deleteInstance 删除实例;不存在 → ErrNotFound。
func (s *Store) deleteInstance(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM service_reg_instances WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("servicereg: delete instance: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func scanInstance(sc scanner) (*Instance, error) {
	var (
		i        Instance
		attached int
		createdS string
		updatedS string
	)
	if err := sc.Scan(&i.ID, &i.ServiceID, &i.ServerID, &i.Container, &i.Port, &i.HostPort, &attached, &createdS, &updatedS); err != nil {
		return nil, err
	}
	i.Attached = attached != 0
	i.CreatedAt = parseTime(createdS)
	i.UpdatedAt = parseTime(updatedS)
	return &i, nil
}

// parseTime 解析 RFC3339 存储串(失败给零值,不炸列表)。
func parseTime(s string) time.Time {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Time{}
}

// truncate 截断长错误文本(入库/回显限制)。
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
