// Package registryhub 是「平台内置本地 Docker registry」的领域层。
//
// 控制机本机 docker 上自管一个双服务 registry 栈(registry:2 × 2,compose 声明式):
//   - 制品 registry(默认 :5000):构建产物 push 目标,部署机从这里 pull —— 补齐「环境
//     未绑定 ImageRegistry 时产物只有本地 tag、远程部署 pull 必败」的缺口。
//   - 缓存 registry(默认 :5001):pull-through 代理上游(默认 Docker Hub,可切镜像加速商)。
//     切换上游只改配置并重建该容器,生产机 daemon.json 零改动(pull-through 模式只读,
//     不能收 push,故必须双服务)。
//
// 各机 daemon.json 只需配一次(registry-mirrors/insecure-registries 指向本 registry 地址),
// 由设置页手动勾选机器显式下发(唯一触发方式;保存配置不触碰任何机器),覆盖前备份原文件、
// 自动重启 docker 并验证生效。未启用内置 registry 时可配置「上游 Registry 代理」统一充当
// 各机 registry-mirrors(明文 http 代理同时写 insecure-registries;启用内置后由缓存接管)。
//
// TLS 可选:配置引用「证书管理」的公共可信证书(certID 软引用,PEM 仅进程内解密落盘挂载),
// 双服务以 HTTPS 服务;此时 daemon.json 只写 https mirrors、不再写 insecure-registries
// (客户端零配置;要求各机信任该证书)。
//
// 设计原则:
//   - 命令一律 array []string,绝不拼 shell(AC-SEC-02);远端经 target.Service(SSH),
//     本机经注入的 LocalRunner(os/exec)——两者共用同一 Apply 流程。
//   - 未 enabled → 构建/部署/清理优雅关闭(构建保持旧行为:本地 tag 不推送);仅当配置了
//     上游 Registry 代理时 daemon.json 下发仍可用(镜像源指向该代理)。
//   - 无 init 副作用、无包级重对象;底层执行器全部可注入(fake 单测不触网/不碰真 docker)。
package registryhub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/huangchengsir/pipewright/internal/store"
)

// 默认值(未配置时的兜底)。
const (
	// DefaultUpstreamURL 是缓存 registry 的默认上游(Docker Hub 官方 registry API)。
	DefaultUpstreamURL = "https://registry-1.docker.io"
	// DefaultArtifactPort 是制品 registry 默认端口。
	DefaultArtifactPort = 5000
	// DefaultCachePort 是缓存 registry 默认端口。
	DefaultCachePort = 5001
)

// 领域错误(人读语义;httpapi 映射 422/503)。
var (
	// ErrInvalidAddr 表示 external_addr 非法(非 host/IP 形态)或 enabled 时为空。
	ErrInvalidAddr = errors.New("registryhub: invalid external addr")
	// ErrInvalidUpstream 表示上游 URL 非 http(s) 或无主机名。
	ErrInvalidUpstream = errors.New("registryhub: invalid upstream url")
	// ErrInvalidPort 表示端口越界(1-65535)或制品/缓存端口相同。
	ErrInvalidPort = errors.New("registryhub: invalid port")
	// ErrDisabled 表示内置 registry 未启用,操作被拒绝(部署/下发/清理)。
	ErrDisabled = errors.New("registryhub: builtin registry disabled")
	// ErrNoLocalDocker 表示控制机本机无可用容器 CLI / docker compose。
	ErrNoLocalDocker = errors.New("registryhub: no local docker/compose available")
	// ErrInvalidDataDir 表示存储目录非法:非绝对路径/根目录/含控制字符,或制品与缓存
	// 目录相同、互为父子、占用栈基目录(会互相吞数据或把 compose 文件卷进容器)。
	ErrInvalidDataDir = errors.New("registryhub: invalid data dir")
	// ErrInvalidTLSCert 表示 tls_cert_id 非法,或所指证书不存在/域名未覆盖外部地址。
	ErrInvalidTLSCert = errors.New("registryhub: invalid tls cert")
	// ErrInvalidProxy 表示 proxy_url 非法(非 http(s) 绝对地址或缺主机名)。
	ErrInvalidProxy = errors.New("registryhub: invalid proxy url")
)

// reHostAddr 校验 external_addr:纯 host/IPv4(hostname 字符集),不含 scheme/路径/端口
// (端口是独立配置项)。杜绝把 "http://x/" 之类整 URL 塞进来污染生成的 daemon.json / 镜像 tag。
var reHostAddr = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*)$`)

// Config 是内置 registry 单例配置(领域模型)。
type Config struct {
	Enabled         bool
	ExternalAddr    string // 其他机器可达的控制机地址(host/IP;enabled 时必填)
	UpstreamURL     string // 缓存 registry 上游(registry API 地址)
	ProxyURL        string // 上游 registry 代理(未启用内置时下发到各机 daemon.json registry-mirrors;空 = 未配置)
	ArtifactPort    int
	CachePort       int
	ArtifactDataDir string // 制品 registry 存储目录(空 = <BaseDir>/data 默认)
	CacheDataDir    string // 缓存 registry 存储目录(空 = <BaseDir>/cache 默认)
	TLSCertID       string // 「证书管理」证书 ID(空 = 明文 HTTP;非空 = 双服务挂载该证书走 HTTPS)
	KeepPerProject  int    // 每仓库保留最近 N tag(0=不限)
	MaxAgeDays      int    // 删除早于 N 天的 tag(0=不限)
	UpdatedAt       *time.Time
}

// ArtifactAddr 返回制品 registry 的 host:port(供构建 remoteTag 前缀与 daemon.json)。
func (c *Config) ArtifactAddr() string { return addrWithPort(c.ExternalAddr, c.ArtifactPort) }

// CacheAddr 返回缓存 registry 的 host:port。
func (c *Config) CacheAddr() string { addr := c.ExternalAddr; return addrWithPort(addr, c.CachePort) }

// TLSEnabled 报告栈是否以 TLS 服务:选了证书即开启,制品与缓存双服务同开关
// (同域名不同端口共用一张证书)。
func (c *Config) TLSEnabled() bool { return strings.TrimSpace(c.TLSCertID) != "" }

func addrWithPort(host string, port int) string {
	if port <= 0 {
		return host
	}
	if strings.Contains(host, ":") && !strings.Contains(host, "]") { // 裸 IPv6 兜底加方括号
		host = "[" + host + "]"
	}
	return fmt.Sprintf("%s:%d", host, port)
}

// Service 定义内置 registry 领域对外接口(config.go/stack.go/retention.go/daemon.go 组合实现)。
type Service interface {
	// Get 返回单例配置(无行 → 惰性默认:关闭 + 默认上游/端口)。
	Get(ctx context.Context) (*Config, error)
	// Save 校验并持久化配置(只写库,**不部署、不下发**;返回更新后配置)。
	Save(ctx context.Context, in SaveInput) (*Config, error)
}

// SaveInput 是保存配置的入参(全量字段;0 值端口表示沿用默认,空目录表示沿用默认路径)。
type SaveInput struct {
	Enabled         bool
	ExternalAddr    string
	UpstreamURL     string
	ProxyURL        string
	ArtifactPort    int
	CachePort       int
	ArtifactDataDir string
	CacheDataDir    string
	TLSCertID       string
	KeepPerProject  int
	MaxAgeDays      int
}

// service 是 store 支撑的 Service 配置实现(栈/清理/下发能力在 Hub 组合,见 hub.go)。
type configService struct {
	db      *sql.DB
	baseDir string     // 栈基目录(目录冲突校验需要;空跳过该项校验)
	certs   CertSource // TLS 证书来源(nil 时选了证书的保存会被拒绝,诚实不假装校验过)
}

// Get 读取单例配置行;无行返回惰性默认(不写库,与 ai.Config 惰性语义一致)。
func (s *configService) Get(ctx context.Context) (*Config, error) {
	var (
		enabled, artifactPort, cachePort, keep, age int
		externalAddr, upstream, proxyURL            string
		artifactDir, cacheDir, tlsCertID            string
		createdStr, updatedStr                      string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT enabled, external_addr, upstream_url, proxy_url, artifact_port, cache_port, artifact_data_dir, cache_data_dir, tls_cert_id, keep_per_project, max_age_days, created_at, updated_at
		 FROM registry_hub_config WHERE id = 1`,
	).Scan(&enabled, &externalAddr, &upstream, &proxyURL, &artifactPort, &cachePort, &artifactDir, &cacheDir, &tlsCertID, &keep, &age, &createdStr, &updatedStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return &Config{
				Enabled:      false,
				UpstreamURL:  DefaultUpstreamURL,
				ArtifactPort: DefaultArtifactPort,
				CachePort:    DefaultCachePort,
			}, nil
		}
		return nil, fmt.Errorf("registryhub: get config: %w", err)
	}
	cfg := &Config{
		Enabled:         enabled != 0,
		ExternalAddr:    strings.TrimSpace(externalAddr),
		UpstreamURL:     strings.TrimSpace(upstream),
		ProxyURL:        strings.TrimSpace(proxyURL),
		ArtifactPort:    artifactPort,
		CachePort:       cachePort,
		ArtifactDataDir: strings.TrimSpace(artifactDir),
		CacheDataDir:    strings.TrimSpace(cacheDir),
		TLSCertID:       strings.TrimSpace(tlsCertID),
		KeepPerProject:  keep,
		MaxAgeDays:      age,
	}
	if cfg.UpstreamURL == "" {
		cfg.UpstreamURL = DefaultUpstreamURL
	}
	if cfg.ArtifactPort <= 0 {
		cfg.ArtifactPort = DefaultArtifactPort
	}
	if cfg.CachePort <= 0 {
		cfg.CachePort = DefaultCachePort
	}
	if updatedStr != "" {
		if ts, perr := time.Parse(time.RFC3339, updatedStr); perr == nil {
			cfg.UpdatedAt = &ts
		}
	}
	return cfg, nil
}

// Save 校验并 upsert 单例配置。**只写库**:不部署栈、不下发 daemon.json、不触碰任何机器。
// 选了 TLS 证书时即时校验证书存在且域名覆盖外部地址(失败拒绝落库,不在部署时才炸)。
func (s *configService) Save(ctx context.Context, in SaveInput) (*Config, error) {
	cfg, err := NormalizeConfig(in, s.baseDir)
	if err != nil {
		return nil, err
	}
	if cfg.TLSCertID != "" {
		if verr := s.validateTLSCert(ctx, cfg); verr != nil {
			return nil, verr
		}
	}
	nowStr := time.Now().UTC().Format(time.RFC3339)
	enabled := 0
	if cfg.Enabled {
		enabled = 1
	}
	// 单例 upsert:首存 INSERT(id=1),已存 ON CONFLICT 更新(created_at 保留)。
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO registry_hub_config
		   (id, enabled, external_addr, upstream_url, proxy_url, artifact_port, cache_port, artifact_data_dir, cache_data_dir, tls_cert_id, keep_per_project, max_age_days, created_at, updated_at)
		 VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) `+
			store.UpsertSuffix(store.DialectOf(s.db), []string{"id"},
				[]string{"enabled", "external_addr", "upstream_url", "proxy_url", "artifact_port", "cache_port", "artifact_data_dir", "cache_data_dir", "tls_cert_id", "keep_per_project", "max_age_days", "updated_at"}),
		enabled, cfg.ExternalAddr, cfg.UpstreamURL, cfg.ProxyURL, cfg.ArtifactPort, cfg.CachePort, cfg.ArtifactDataDir, cfg.CacheDataDir, cfg.TLSCertID, cfg.KeepPerProject, cfg.MaxAgeDays, nowStr, nowStr,
	)
	if err != nil {
		return nil, fmt.Errorf("registryhub: upsert config: %w", err)
	}
	return s.Get(ctx)
}

// validateTLSCert 校验 TLS 证书引用:证书须存在且 SAN 覆盖外部地址(公共可信由证书管理
// 侧保证;本包只把「引用合法」把在保存关口)。失败一律包 ErrInvalidTLSCert(httpapi → 422)。
func (s *configService) validateTLSCert(ctx context.Context, cfg *Config) error {
	if s.certs == nil {
		return fmt.Errorf("%w: 证书能力未装配", ErrInvalidTLSCert)
	}
	c, err := s.certs.GetCert(ctx, cfg.TLSCertID)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidTLSCert, err)
	}
	if c == nil || !domainCovers(c.Domains, cfg.ExternalAddr) {
		return fmt.Errorf("%w: 证书不存在或域名未覆盖外部地址 %s", ErrInvalidTLSCert, cfg.ExternalAddr)
	}
	return nil
}

// NormalizeConfig 校验并归一 SaveInput:去空白、端口 0 值兜底默认、上游空兜底默认。
// external_addr 允许为空(=未启用态);enabled 且为空 → ErrInvalidAddr。
// baseDir 为栈基目录(用于目录冲突校验;测试或未知时可为空)。
// 存储目录:空 = 沿用默认;非空须为控制机绝对路径,且与默认/彼值解析后不得相同或互为父子。
func NormalizeConfig(in SaveInput, baseDir string) (*Config, error) {
	cfg := &Config{
		Enabled:         in.Enabled,
		ExternalAddr:    strings.TrimSpace(in.ExternalAddr),
		UpstreamURL:     strings.TrimSpace(in.UpstreamURL),
		ProxyURL:        strings.TrimSpace(in.ProxyURL),
		ArtifactPort:    in.ArtifactPort,
		CachePort:       in.CachePort,
		ArtifactDataDir: strings.TrimSpace(in.ArtifactDataDir),
		CacheDataDir:    strings.TrimSpace(in.CacheDataDir),
		TLSCertID:       strings.TrimSpace(in.TLSCertID),
		KeepPerProject:  in.KeepPerProject,
		MaxAgeDays:      in.MaxAgeDays,
	}
	if cfg.UpstreamURL == "" {
		cfg.UpstreamURL = DefaultUpstreamURL
	}
	if cfg.ArtifactPort == 0 {
		cfg.ArtifactPort = DefaultArtifactPort
	}
	if cfg.CachePort == 0 {
		cfg.CachePort = DefaultCachePort
	}
	if cfg.KeepPerProject < 0 {
		cfg.KeepPerProject = 0
	}
	if cfg.MaxAgeDays < 0 {
		cfg.MaxAgeDays = 0
	}
	if len(cfg.TLSCertID) > 128 {
		return nil, ErrInvalidTLSCert
	}
	for _, r := range cfg.TLSCertID {
		if r <= ' ' || r == 0x7f { // 证书 ID 是无空白标识形态;空白/控制字符一律拒绝(防注入面)
			return nil, ErrInvalidTLSCert
		}
	}
	if cfg.ExternalAddr != "" {
		// host/IP 形态:禁 scheme/路径/端口(端口独立配置);长度上限防滥用。
		if len(cfg.ExternalAddr) > 255 || !reHostAddr.MatchString(cfg.ExternalAddr) {
			return nil, ErrInvalidAddr
		}
	}
	if cfg.Enabled && cfg.ExternalAddr == "" {
		return nil, ErrInvalidAddr
	}
	if u, err := url.Parse(cfg.UpstreamURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, ErrInvalidUpstream
	}
	if cfg.ProxyURL != "" {
		if len(cfg.ProxyURL) > 512 {
			return nil, ErrInvalidProxy
		}
		u, err := url.Parse(cfg.ProxyURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, ErrInvalidProxy
		}
		cfg.ProxyURL = strings.TrimRight(cfg.ProxyURL, "/")
	}
	if cfg.ArtifactPort < 1 || cfg.ArtifactPort > 65535 || cfg.CachePort < 1 || cfg.CachePort > 65535 {
		return nil, ErrInvalidPort
	}
	if cfg.ArtifactPort == cfg.CachePort {
		return nil, ErrInvalidPort
	}
	artifactDir, err := normalizeDataDir(cfg.ArtifactDataDir, defaultArtifactDataDir(baseDir))
	if err != nil {
		return nil, err
	}
	cfg.ArtifactDataDir = artifactDir
	cacheDir, err := normalizeDataDir(cfg.CacheDataDir, defaultCacheDataDir(baseDir))
	if err != nil {
		return nil, err
	}
	cfg.CacheDataDir = cacheDir
	if err := checkDataDirPair(artifactDir, cacheDir); err != nil {
		return nil, err
	}
	// 目录不得罩住栈基目录(compose 文件所在),否则整卷迁移/清除会动到栈自身。
	if baseDir != "" && (dirContains(artifactDir, baseDir) || dirContains(cacheDir, baseDir)) {
		return nil, ErrInvalidDataDir
	}
	return cfg, nil
}

// normalizeDataDir 校验单个存储目录:空 → 默认值;非空须为绝对路径、无控制字符、非根目录
// (目录会被迁移/清除逻辑整体操作,相对路径与根目录都极易酿成事故)。返回 Clean 后的路径。
func normalizeDataDir(raw, def string) (string, error) {
	if raw == "" {
		return def, nil
	}
	if len(raw) > 512 {
		return "", ErrInvalidDataDir
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f { // 控制字符会污染 compose 文件(注入面)
			return "", ErrInvalidDataDir
		}
	}
	if !filepath.IsAbs(raw) {
		return "", ErrInvalidDataDir
	}
	cleaned := filepath.Clean(raw)
	if cleaned == filepath.VolumeName(cleaned)+string(filepath.Separator) || cleaned == string(filepath.Separator) {
		return "", ErrInvalidDataDir // 根目录:卷迁移/清除会把整个盘抹掉
	}
	return cleaned, nil
}

// checkDataDirPair 校验制品/缓存目录解析后互不冲突:不得相同,不得互为父子
// (缓存目录会被整目录清除,绝不能罩住制品数据,反之亦然)。
func checkDataDirPair(artifactDir, cacheDir string) error {
	if artifactDir == "" || cacheDir == "" {
		return nil
	}
	if dirContains(artifactDir, cacheDir) || dirContains(cacheDir, artifactDir) {
		return ErrInvalidDataDir
	}
	return nil
}

// dirContains 报告 child 是否等于或位于 parent 之内(按路径组件比较,纯字符串前缀会
// 误判 /a/b2 ⊂ /a/b,故用 Rel)。
func dirContains(parent, child string) bool {
	if parent == "" || child == "" {
		return false
	}
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// domainCovers 报告证书 SAN 列表是否覆盖 host:精确相等,或通配符 "*.suffix" 覆盖 host
// 的最左一个标签(遵循 TLS 通配符语义:*​.a.com 不覆盖 x.y.a.com,也不覆盖裸 a.com)。
func domainCovers(domains []string, host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" {
		return false
	}
	for _, d := range domains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d == host {
			return true
		}
		if strings.HasPrefix(d, "*.") {
			suffix := d[1:] // ".a.com"(带点)
			if strings.HasSuffix(host, suffix) && !strings.Contains(strings.TrimSuffix(host, suffix), ".") {
				return true
			}
		}
	}
	return false
}

// DetectOutboundAddr 返回控制机的出网网卡 IP(供 UI 预填 external_addr 的建议值;
// UDP dial 不发包,仅取本地路由选出的源地址)。探测失败返回空串(UI 自行留空)。
func DetectOutboundAddr() string {
	conn, err := net.DialTimeout("udp", "8.8.8.8:53", 2*time.Second)
	if err != nil {
		return ""
	}
	defer func() { _ = conn.Close() }()
	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return ""
	}
	return addr.IP.String()
}
