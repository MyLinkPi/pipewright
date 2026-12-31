package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/huangchengsir/pipewright/internal/audit"
	"github.com/huangchengsir/pipewright/internal/servicereg"
	"github.com/huangchengsir/pipewright/internal/target"
)

// 服务注册网关(nginx)写操作审计 action / target。detail 绝无 PEM 内容/token 明文。
const (
	auditActionSRSettingsUpdate = "servicereg.settings.update"
	auditActionSRGatewayDeploy  = "servicereg.gateway.deploy"
	auditActionSRGatewayRemove  = "servicereg.gateway.remove"
	auditActionSRGatewayUpgrade = "servicereg.gateway.upgrade_image"
	auditActionSRDomainCreate   = "servicereg.domain.create"
	auditActionSRDomainDelete   = "servicereg.domain.delete"
	auditActionSRServiceCreate  = "servicereg.service.create"
	auditActionSRServiceUpdate  = "servicereg.service.update"
	auditActionSRServiceDelete  = "servicereg.service.delete"
	auditActionSRServiceEnable  = "servicereg.service.enable"
	auditActionSRInstanceAdd    = "servicereg.instance.add"
	auditActionSRInstanceRemove = "servicereg.instance.remove"
	auditActionSRInstanceAttach = "servicereg.instance.attach"
	auditActionSRApply          = "servicereg.apply"
	auditTargetServiceReg       = "service_reg"
)

// serviceRegSettingsDTO 是网关设置对外响应体(冻结契约)。
// 多机:serverIds 为全部网关主机;serverId = 第一台(兼容保留)。
type serviceRegSettingsDTO struct {
	ServerID       string   `json:"serverId"`
	ServerIDs      []string `json:"serverIds"`
	HTTPPort       int      `json:"httpPort"`
	HTTPSPort      int      `json:"httpsPort"`
	LocalHTTPPort  int      `json:"localHttpPort"`  // 本机共存回环端口(specs 7.3)
	LocalHTTPSPort int      `json:"localHttpsPort"` // 同上
	Image          string   `json:"image"`
	Network        string   `json:"network"`
	ContainerName  string   `json:"containerName"`
	VolumeName     string   `json:"volumeName"`
	StaticRoot     string   `json:"staticRoot"`
	// ClientMaxBodySize 客户端最大请求体(如 512m / 2g,"0" = 不限制)。
	ClientMaxBodySize string            `json:"clientMaxBodySize"`
	LastApplyAt       string            `json:"lastApplyAt"`
	LastApplyError    string            `json:"lastApplyError"`
	LastApplyErrors   map[string]string `json:"lastApplyErrors"`
}

func toServiceRegSettingsDTO(st *servicereg.Settings) serviceRegSettingsDTO {
	last := ""
	if !st.LastApplyAt.IsZero() {
		last = st.LastApplyAt.UTC().Format(time.RFC3339)
	}
	ids := st.ServerIDs
	if ids == nil {
		ids = []string{}
	}
	return serviceRegSettingsDTO{
		ServerID: st.PrimaryServerID(), ServerIDs: ids,
		HTTPPort: st.HTTPPort, HTTPSPort: st.HTTPSPort,
		LocalHTTPPort: st.LocalHTTPPort, LocalHTTPSPort: st.LocalHTTPSPort,
		Image: st.Image, Network: st.Network, ContainerName: st.ContainerName,
		VolumeName: st.VolumeName, StaticRoot: st.StaticRoot, ClientMaxBodySize: st.ClientMaxBodySize,
		LastApplyAt: last, LastApplyError: st.LastApplyError, LastApplyErrors: st.LastApplyErrors,
	}
}

// serviceRegDomainDTO 是基域对外响应体(绝无 PEM/密文)。
type serviceRegDomainDTO struct {
	ID            string `json:"id"`
	BaseDomain    string `json:"baseDomain"`
	HasCert       bool   `json:"hasCert"`
	CertSubject   string `json:"certSubject"`
	CertExpiresAt string `json:"certExpiresAt"`
	CreatedAt     string `json:"createdAt"`
	UpdatedAt     string `json:"updatedAt"`
}

func toServiceRegDomainDTO(d servicereg.Domain) serviceRegDomainDTO {
	exp := ""
	if !d.CertExpiresAt.IsZero() {
		exp = d.CertExpiresAt.UTC().Format(time.RFC3339)
	}
	return serviceRegDomainDTO{
		ID: d.ID, BaseDomain: d.BaseDomain, HasCert: d.HasCert,
		CertSubject: d.CertSubject, CertExpiresAt: exp,
		CreatedAt: d.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt: d.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

// serviceRegServiceDTO 是注册服务对外响应体(附基域名与完整 FQDN 便于前端直显;
// instanceCount 供列表徽标直显,免逐服务再查实例)。
type serviceRegServiceDTO struct {
	ID         string `json:"id"`
	DomainID   string `json:"domainId"`
	BaseDomain string `json:"baseDomain"`
	Name       string `json:"name"`
	FQDN       string `json:"fqdn"`
	// Aliases 是同基域额外子域名 label;FQDNs 是全部域名(主 FQDN 在前,别名随后)直显。
	Aliases      []string `json:"aliases"`
	FQDNs        []string `json:"fqdns"`
	Path         string   `json:"path"`
	Protocol     string   `json:"protocol"`
	UpstreamKind string   `json:"upstreamKind"`
	Upstream     string   `json:"upstream"`
	UpstreamPort int      `json:"upstreamPort"`
	// UpstreamPath 是上游基础路径('' = 根;如 /test),网关按「基础路径 + 原路径」转发。
	UpstreamPath  string `json:"upstreamPath"`
	TCPListenPort int    `json:"tcpListenPort"`
	// PeerNodeID / PeerServiceID 是 forward 专用的对端引用(其余类型恒空)。
	PeerNodeID    string `json:"peerNodeId"`
	PeerServiceID string `json:"peerServiceId"`
	// StripPathPrefix 反代剥离 location 前缀(默认 false = 原样透传;仅 http 反代有效)。
	StripPathPrefix bool `json:"stripPathPrefix"`
	// DisableBuffering 忽略代理缓冲(SSE/流式上游即时下发;仅 http 反代有效)。
	DisableBuffering bool `json:"disableBuffering"`
	// ClientMaxBodySize 服务级最大请求体覆盖('' = 跟随网关默认;如 512m / 2g / 0)。
	ClientMaxBodySize string `json:"clientMaxBodySize"`
	// EdgeHTTPS 是对外协议选择(false = 80 直连;true = 443 服务 + 80 该 path 301)。
	EdgeHTTPS     bool   `json:"edgeHttps"`
	Enabled       bool   `json:"enabled"`
	InstanceCount int    `json:"instanceCount"`
	CreatedAt     string `json:"createdAt"`
	UpdatedAt     string `json:"updatedAt"`
}

func toServiceRegServiceDTO(s servicereg.ServiceWithDomain) serviceRegServiceDTO {
	return serviceRegServiceDTO{
		ID: s.ID, DomainID: s.DomainID, BaseDomain: s.BaseDomain, Name: s.Name,
		FQDN: s.FQDN(s.BaseDomain), Aliases: aliasesOrEmpty(s.Aliases), FQDNs: s.FQDNs(s.BaseDomain),
		Path: s.Path, Protocol: s.Protocol, UpstreamKind: s.UpstreamKind,
		Upstream: s.Upstream, UpstreamPort: s.UpstreamPort, UpstreamPath: s.UpstreamPath, TCPListenPort: s.TCPListenPort,
		PeerNodeID: s.PeerNodeID, PeerServiceID: s.PeerServiceID,
		StripPathPrefix:   s.StripPathPrefix,
		DisableBuffering:  s.DisableBuffering,
		ClientMaxBodySize: s.ClientMaxBodySize,
		EdgeHTTPS:         s.EdgeHTTPS,
		Enabled:           s.Enabled,
		InstanceCount:     s.InstanceCount,
		CreatedAt:         s.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:         s.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

// serviceRegGatewayDTO 是网关容器状态对外响应体。
// 多机:servers 为逐台状态;旧平铺字段填第一台(兼容保留)。
type serviceRegGatewayDTO struct {
	Configured      bool                         `json:"configured"`
	ServerID        string                       `json:"serverId"`
	ServerName      string                       `json:"serverName"`
	Installed       bool                         `json:"installed"`
	Running         bool                         `json:"running"`
	Image           string                       `json:"image"`
	Ports           string                       `json:"ports"`
	Version         string                       `json:"version"`
	Servers         []serviceRegGatewayServerDTO `json:"servers"`
	LastApplyAt     string                       `json:"lastApplyAt"`
	LastApplyError  string                       `json:"lastApplyError"`
	LastApplyErrors map[string]string            `json:"lastApplyErrors"`
	// Forward 是跨环境转发数据面状态(路由对账 / ip_forward / IP 冲突);nil = 未装配。
	Forward *serviceRegForwardDTO `json:"forward,omitempty"`
}

// serviceRegForwardDTO 是跨环境转发数据面状态(网关页展示)。
type serviceRegForwardDTO struct {
	IPForwardOK     bool                            `json:"ipForwardOk"`
	IPForwardDetail string                          `json:"ipForwardDetail"`
	Routes          []servicereg.GatewayRouteStatus `json:"routes"`
	Conflicts       []string                        `json:"conflicts"`
}

// serviceRegGatewayServerDTO 是单台网关主机的容器状态。
type serviceRegGatewayServerDTO struct {
	ServerID   string `json:"serverId"`
	ServerName string `json:"serverName"`
	Installed  bool   `json:"installed"`
	Running    bool   `json:"running"`
	Image      string `json:"image"`
	Ports      string `json:"ports"`
	Version    string `json:"version"`
}

func toServiceRegGatewayDTO(g *servicereg.GatewayStatus) serviceRegGatewayDTO {
	last := ""
	if !g.LastApplyAt.IsZero() {
		last = g.LastApplyAt.UTC().Format(time.RFC3339)
	}
	servers := make([]serviceRegGatewayServerDTO, 0, len(g.Servers))
	for _, s := range g.Servers {
		servers = append(servers, serviceRegGatewayServerDTO{
			ServerID: s.ServerID, ServerName: s.ServerName,
			Installed: s.Installed, Running: s.Running, Image: s.Image, Ports: s.Ports,
			Version: s.Version,
		})
	}
	dto := serviceRegGatewayDTO{
		Configured: g.Configured, ServerID: g.ServerID, ServerName: g.ServerName,
		Installed: g.Installed, Running: g.Running, Image: g.Image, Ports: g.Ports,
		Version:     g.Version,
		Servers:     servers,
		LastApplyAt: last, LastApplyError: g.LastApplyError, LastApplyErrors: g.LastApplyErrors,
	}
	if g.Forward != nil {
		dto.Forward = &serviceRegForwardDTO{
			IPForwardOK: g.Forward.IPForwardOK, IPForwardDetail: g.Forward.IPForwardDetail,
			Routes: g.Forward.Routes, Conflicts: g.Forward.Conflicts,
		}
	}
	return dto
}

// writeServiceRegError 把领域错误映射为契约错误码/状态码(照 writeProxyError 风格)。
func writeServiceRegError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, servicereg.ErrNotFound):
		writeError(w, http.StatusNotFound, "service_reg_not_found", "基域或服务不存在")
	case errors.Is(err, servicereg.ErrDomainTaken):
		writeError(w, http.StatusConflict, "base_domain_taken", "该基域已注册")
	case errors.Is(err, servicereg.ErrServiceTaken):
		writeError(w, http.StatusConflict, "service_name_taken", "该基域下服务名已被占用")
	case errors.Is(err, servicereg.ErrPathTaken):
		writeError(w, http.StatusConflict, "path_taken", "该子域名下此路径已被其它服务占用")
	case errors.Is(err, servicereg.ErrFQDNTaken):
		writeError(w, http.StatusConflict, "fqdn_taken", "该子域名(或别名)已全局被其它服务占用")
	case errors.Is(err, servicereg.ErrStaticService):
		writeError(w, http.StatusConflict, "static_service", "静态托管服务不支持实例等上游操作(内容由静态发布部署下发)")
	case errors.Is(err, servicereg.ErrTCPPortTaken):
		writeError(w, http.StatusConflict, "tcp_port_taken", "TCP 监听端口与其它服务或 80/443 冲突")
	case errors.Is(err, servicereg.ErrInvalidBaseDomain):
		writeError(w, http.StatusBadRequest, "invalid_service_reg", "基域格式非法,请填写小写 FQDN(如 efg.com,不带 www/通配符)")
	case errors.Is(err, servicereg.ErrInvalidServiceName):
		writeError(w, http.StatusBadRequest, "invalid_service_reg", "服务名/别名非法:小写字母/数字(可含 -,不以 - 开头),将作为子域名前缀;别名不能与服务名相同且最多 10 个")
	case errors.Is(err, servicereg.ErrInvalidPath):
		writeError(w, http.StatusBadRequest, "invalid_service_reg", "子路径非法:须以 / 开头,仅含字母数字与 . _ ~ - /(如 /api;留空表示根路径;TCP 服务不支持子路径)")
	case errors.Is(err, servicereg.ErrInvalidProtocol):
		writeError(w, http.StatusBadRequest, "invalid_service_reg", "协议只支持 http 或 tcp")
	case errors.Is(err, servicereg.ErrInvalidUpstream):
		writeError(w, http.StatusBadRequest, "invalid_service_reg", "上游非法:可填 [http(s)://]主机[:端口][/基础路径],主机须为 IP / 域名 / host.docker.internal,端口 1..65535,基础路径以 / 开头(仅 HTTP 的容器/地址上游)")
	case errors.Is(err, servicereg.ErrEdgeHTTPSNoCert):
		writeError(w, http.StatusBadRequest, "invalid_service_reg", "对外 HTTPS 需要 HTTP 服务且基域已配置证书:请先在证书管理为该基域签发/上传证书,或改选 HTTP")
	case errors.Is(err, servicereg.ErrInvalidForwardPeer):
		msg := withErrDetail("转发入参非法", err, servicereg.ErrInvalidForwardPeer)
		writeError(w, http.StatusBadRequest, "invalid_forward_peer", msg)
	case errors.Is(err, servicereg.ErrForwardService):
		writeError(w, http.StatusConflict, "forward_service", "转发服务不支持实例等本地上游操作(成员来自对端服务目录)")
	case errors.Is(err, servicereg.ErrInvalidPort):
		writeError(w, http.StatusBadRequest, "invalid_service_reg", "端口必须在 1..65535 之间")
	case errors.Is(err, servicereg.ErrInvalidBodySize):
		writeError(w, http.StatusBadRequest, "invalid_service_reg", "最大请求体格式非法:填 0(不限)或正整数加 k/m/g 后缀(如 512m、2g),留空跟随网关默认")
	case errors.Is(err, servicereg.ErrInstanceTaken):
		writeError(w, http.StatusConflict, "instance_taken", "该服务下此实例容器名已被占用")
	case errors.Is(err, servicereg.ErrInvalidInstance):
		writeError(w, http.StatusBadRequest, "invalid_service_reg", "实例非法:服务器必填,容器名仅字母数字与 . _ -(非容器实例留空),端口 0..65535(0=继承)")
	case errors.Is(err, servicereg.ErrNotHTTPService):
		writeError(w, http.StatusBadRequest, "invalid_service_reg", "实例仅适用于 HTTP 服务(TCP 服务保持单上游)")
	case errors.Is(err, servicereg.ErrInvalidCert):
		writeError(w, http.StatusBadRequest, "invalid_cert", "证书/私钥 PEM 非法或两者不配对")
	case errors.Is(err, target.ErrLocalRoleDisabled):
		writeError(w, http.StatusUnprocessableEntity, "local_role_disabled",
			"本机网关角色未启用:请先在「服务器」页的本机卡片开启网关主机角色")
	case errors.Is(err, servicereg.ErrNoGateway):
		writeError(w, http.StatusBadRequest, "gateway_not_configured", "请先在网关设置中选择网关主机")
	case errors.Is(err, servicereg.ErrInvalidSetting):
		writeError(w, http.StatusBadRequest, "invalid_setting", "网关设置非法(端口/镜像/网络/容器名/卷名)")
	case errors.Is(err, servicereg.ErrNginxStart):
		msg := withErrDetail("启动网关容器失败,请确认目标主机已安装 docker 且有权限", err, servicereg.ErrNginxStart)
		writeError(w, http.StatusBadGateway, "gateway_start_failed", msg)
	case errors.Is(err, servicereg.ErrPortConflict):
		msg := withErrDetail("网关主机 HTTP/HTTPS 端口被占用,无法启动网关容器", err, servicereg.ErrPortConflict)
		writeError(w, http.StatusConflict, "port_conflict", msg)
	case errors.Is(err, servicereg.ErrUpstreamConnect):
		msg := withErrDetail("上游容器接入网关网络失败,请确认容器名正确且正在运行", err, servicereg.ErrUpstreamConnect)
		writeError(w, http.StatusBadGateway, "upstream_connect_failed", msg)
	case errors.Is(err, servicereg.ErrApply):
		// 领域层恒以 ErrApply:逐台详情 包装(见 applyFull/removeNginx 等);拼进响应,
		// 否则前端只有「详情见错误信息」却无处可看。
		writeError(w, http.StatusBadGateway, "apply_failed", "下发网关配置失败:"+strings.TrimPrefix(err.Error(), servicereg.ErrApply.Error()+":"))
	case errors.Is(err, servicereg.ErrConfRead):
		writeError(w, http.StatusBadGateway, "gateway_conf_read_failed", "读取网关配置失败:"+strings.TrimPrefix(err.Error(), servicereg.ErrConfRead.Error()+": "))
	// target(SSH)层错误:复用语义映射。
	case errors.Is(err, target.ErrVaultUnconfigured):
		writeError(w, http.StatusServiceUnavailable, "vault_unconfigured", "保险库未配置 master key,无法加密证书或取 SSH 凭据")
	case errors.Is(err, target.ErrNotFound):
		writeError(w, http.StatusUnprocessableEntity, "server_not_found", "目标主机不存在")
	case errors.Is(err, target.ErrCredentialNotFound):
		writeError(w, http.StatusUnprocessableEntity, "credential_error", "引用的 SSH 凭据不存在")
	case errors.Is(err, target.ErrAuth):
		writeError(w, http.StatusBadGateway, "ssh_auth_failed", "SSH 认证失败:密钥或口令无效,或无登录权限")
	case errors.Is(err, target.ErrUnreachable), errors.Is(err, context.DeadlineExceeded):
		writeError(w, http.StatusBadGateway, "ssh_unreachable", "无法连接目标主机:端口未开放、主机不可达或超时")
	default:
		writeError(w, http.StatusInternalServerError, "internal", "服务器内部错误")
	}
}

// ---------- 设置 ----------

// makeGetServiceRegSettingsHandler 返回 GET /api/servicereg/settings。
func makeGetServiceRegSettingsHandler(svc servicereg.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		st, err := svc.GetSettings(r.Context())
		if err != nil {
			writeServiceRegError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, toServiceRegSettingsDTO(st))
	}
}

// makeUpdateServiceRegSettingsHandler 返回 PUT /api/servicereg/settings。
func makeUpdateServiceRegSettingsHandler(svc servicereg.Service, aud audit.Recorder) http.HandlerFunc {
	type request struct {
		ServerIDs         *[]string `json:"serverIds"`
		ServerID          *string   `json:"serverId"` // 旧版单机入口,兼容保留
		HTTPPort          *int      `json:"httpPort"`
		HTTPSPort         *int      `json:"httpsPort"`
		LocalHTTPPort     *int      `json:"localHttpPort"`  // 本机共存回环端口(specs 7.3,仅 __local__ 消费)
		LocalHTTPSPort    *int      `json:"localHttpsPort"` // 同上
		Image             *string   `json:"image"`
		Network           *string   `json:"network"`
		ContainerName     *string   `json:"containerName"`
		VolumeName        *string   `json:"volumeName"`
		StaticRoot        *string   `json:"staticRoot"`
		ClientMaxBodySize *string   `json:"clientMaxBodySize"`
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "请求体格式错误")
			return
		}
		st, err := svc.UpdateSettings(r.Context(), servicereg.SettingsUpdate{
			ServerIDs: req.ServerIDs, ServerID: req.ServerID, HTTPPort: req.HTTPPort, HTTPSPort: req.HTTPSPort,
			LocalHTTPPort: req.LocalHTTPPort, LocalHTTPSPort: req.LocalHTTPSPort,
			Image: req.Image, Network: req.Network, ContainerName: req.ContainerName, VolumeName: req.VolumeName,
			StaticRoot: req.StaticRoot, ClientMaxBodySize: req.ClientMaxBodySize,
		})
		if err != nil {
			writeServiceRegError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionSRSettingsUpdate, TargetType: auditTargetServiceReg,
			TargetID: "settings", Detail: map[string]any{"ok": true, "serverIds": st.ServerIDs}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, toServiceRegSettingsDTO(st))
	}
}

// ---------- 网关 ----------

// makeGetServiceRegGatewayHandler 返回 GET /api/servicereg/gateway。
func makeGetServiceRegGatewayHandler(svc servicereg.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		g, err := svc.GatewayStatus(r.Context())
		if err != nil {
			writeServiceRegError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, toServiceRegGatewayDTO(g))
	}
}

// makeGetServiceRegGatewayConfigHandler 返回 GET /api/servicereg/gateway/config。
// 查询参数 serverId 必填(多台网关主机逐台查看)。
func makeGetServiceRegGatewayConfigHandler(svc servicereg.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		serverID := strings.TrimSpace(r.URL.Query().Get("serverId"))
		if serverID == "" {
			writeError(w, http.StatusBadRequest, "invalid_service_reg", "缺少 serverId 查询参数")
			return
		}
		files, err := svc.GetGatewayConfig(r.Context(), serverID)
		if err != nil {
			writeServiceRegError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"serverId": serverID, "files": files})
	}
}

// makeDeployServiceRegGatewayHandler 返回 POST /api/servicereg/gateway/deploy。
func makeDeployServiceRegGatewayHandler(svc servicereg.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		g, err := svc.DeployGateway(r.Context())
		if err != nil {
			writeServiceRegError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionSRGatewayDeploy, TargetType: auditTargetServiceReg,
			TargetID: g.ServerID, Detail: map[string]any{"ok": true}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, toServiceRegGatewayDTO(g))
	}
}

// makeRemoveServiceRegGatewayHandler 返回 DELETE /api/servicereg/gateway。
func makeRemoveServiceRegGatewayHandler(svc servicereg.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		if err := svc.RemoveGateway(r.Context()); err != nil {
			writeServiceRegError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionSRGatewayRemove, TargetType: auditTargetServiceReg,
			TargetID: "gateway", Detail: map[string]any{"ok": true}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

// makeUpgradeServiceRegGatewayImageHandler 返回 POST /api/servicereg/gateway/upgrade-image。
// 逐台 pull 期望镜像并按镜像 ID 比对,有变化的台重建容器 + 全量收敛(配置/证书在具名卷,
// 重建不丢);未变化的台不动容器。逐台独立成败,聚合写一条审计。
func makeUpgradeServiceRegGatewayImageHandler(svc servicereg.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		res, err := svc.UpgradeGatewayImage(r.Context())
		if err != nil {
			writeServiceRegError(w, err)
			return
		}
		okCount, changedCount := 0, 0
		for _, item := range res.Results {
			if item.OK {
				okCount++
			}
			if item.Changed {
				changedCount++
			}
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionSRGatewayUpgrade, TargetType: auditTargetServiceReg,
			TargetID: "gateway",
			Detail:   map[string]any{"image": res.Image, "total": len(res.Results), "ok": okCount, "changed": changedCount},
			IP:       clientIP(r),
		})
		writeJSON(w, http.StatusOK, res)
	}
}

// ---------- 基域 ----------

// makeListServiceRegDomainsHandler 返回 GET /api/servicereg/domains → { items: [...] }。
func makeListServiceRegDomainsHandler(svc servicereg.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		domains, err := svc.ListDomains(r.Context())
		if err != nil {
			writeServiceRegError(w, err)
			return
		}
		items := make([]serviceRegDomainDTO, 0, len(domains))
		for _, d := range domains {
			items = append(items, toServiceRegDomainDTO(d))
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
	}
}

// makeCreateServiceRegDomainHandler 返回 POST /api/servicereg/domains。
func makeCreateServiceRegDomainHandler(svc servicereg.Service, aud audit.Recorder) http.HandlerFunc {
	type request struct {
		BaseDomain string `json:"baseDomain"`
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "请求体格式错误")
			return
		}
		d, err := svc.CreateDomain(r.Context(), req.BaseDomain)
		if err != nil {
			writeServiceRegError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionSRDomainCreate, TargetType: auditTargetServiceReg,
			TargetID: d.ID, Detail: map[string]any{"baseDomain": d.BaseDomain}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusCreated, toServiceRegDomainDTO(*d))
	}
}

// makeDeleteServiceRegDomainHandler 返回 DELETE /api/servicereg/domains/{id}。
func makeDeleteServiceRegDomainHandler(svc servicereg.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		id := chi.URLParam(r, "id")
		if err := svc.DeleteDomain(r.Context(), id); err != nil {
			writeServiceRegError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionSRDomainDelete, TargetType: auditTargetServiceReg,
			TargetID: id, Detail: map[string]any{"ok": true}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

// ---------- 服务 ----------

// makeListServiceRegServicesHandler 返回 GET /api/servicereg/services → { items: [...] }。
func makeListServiceRegServicesHandler(svc servicereg.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		items, err := svc.ListServices(r.Context())
		if err != nil {
			writeServiceRegError(w, err)
			return
		}
		out := make([]serviceRegServiceDTO, 0, len(items))
		for _, s := range items {
			out = append(out, toServiceRegServiceDTO(s))
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": out})
	}
}

// aliasesOrEmpty 保证 DTO 别名恒为非 nil 数组(前端免判空)。
func aliasesOrEmpty(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

// serviceRegServiceRequest 是创建/更新服务的请求体字段(创建时全量,更新时缺省保持)。
type serviceRegServiceRequest struct {
	DomainID          *string   `json:"domainId"`
	Name              *string   `json:"name"`
	Aliases           *[]string `json:"aliases"`
	Path              *string   `json:"path"`
	Protocol          *string   `json:"protocol"`
	UpstreamKind      *string   `json:"upstreamKind"`
	Upstream          *string   `json:"upstream"`
	UpstreamPort      *int      `json:"upstreamPort"`
	UpstreamPath      *string   `json:"upstreamPath"`
	TCPListenPort     *int      `json:"tcpListenPort"`
	PeerNodeID        *string   `json:"peerNodeId"`
	PeerServiceID     *string   `json:"peerServiceId"`
	StripPathPrefix   *bool     `json:"stripPathPrefix"`
	DisableBuffering  *bool     `json:"disableBuffering"`
	ClientMaxBodySize *string   `json:"clientMaxBodySize"`
	EdgeHTTPS         *bool     `json:"edgeHttps"`
}

// serviceRegUpstreamKind 归一化请求的上游形态(缺省 = container)。
func (req serviceRegServiceRequest) serviceRegUpstreamKind() string {
	if req.UpstreamKind == nil || strings.TrimSpace(*req.UpstreamKind) == "" {
		return servicereg.UpstreamKindContainer
	}
	return strings.TrimSpace(*req.UpstreamKind)
}

// toCreateServiceInput 组装领域入参;端口必填校验对 static/forward 放行(两者无本地上游端口)。
func (req serviceRegServiceRequest) toCreateServiceInput() (servicereg.CreateServiceInput, bool) {
	kind := req.serviceRegUpstreamKind()
	if req.DomainID == nil || req.Name == nil {
		return servicereg.CreateServiceInput{}, false
	}
	port := 0
	if req.UpstreamPort != nil {
		port = *req.UpstreamPort
	} else if kind != servicereg.UpstreamKindStatic && kind != servicereg.UpstreamKindForward {
		return servicereg.CreateServiceInput{}, false
	}
	in := servicereg.CreateServiceInput{
		DomainID: *req.DomainID, Name: *req.Name, UpstreamKind: kind, UpstreamPort: port,
	}
	if kind == servicereg.UpstreamKindForward && (req.PeerNodeID == nil || req.PeerServiceID == nil) {
		return servicereg.CreateServiceInput{}, false
	}
	if req.Path != nil {
		in.Path = *req.Path
	}
	if req.Aliases != nil {
		in.Aliases = *req.Aliases
	}
	if req.Upstream != nil {
		in.Upstream = *req.Upstream
	}
	if req.UpstreamPath != nil {
		in.UpstreamPath = *req.UpstreamPath
	}
	if req.Protocol != nil {
		in.Protocol = *req.Protocol
	}
	if req.TCPListenPort != nil {
		in.TCPListenPort = *req.TCPListenPort
	}
	if req.PeerNodeID != nil {
		in.PeerNodeID = *req.PeerNodeID
	}
	if req.PeerServiceID != nil {
		in.PeerServiceID = *req.PeerServiceID
	}
	if req.StripPathPrefix != nil {
		in.StripPathPrefix = *req.StripPathPrefix
	}
	if req.DisableBuffering != nil {
		in.DisableBuffering = *req.DisableBuffering
	}
	if req.ClientMaxBodySize != nil {
		in.ClientMaxBodySize = *req.ClientMaxBodySize
	}
	// 对外协议:指针直传(nil = 缺省 → 领域层取基域证书状态,与旧版行为一致)。
	in.EdgeHTTPS = req.EdgeHTTPS
	return in, true
}

// makeCreateServiceRegServiceHandler 返回 POST /api/servicereg/services。
func makeCreateServiceRegServiceHandler(svc servicereg.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
		var req serviceRegServiceRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "请求体格式错误")
			return
		}
		in, ok := req.toCreateServiceInput()
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_service_reg", "domainId / name / upstreamPort 必填(静态托管服务可省略端口)")
			return
		}
		created, err := svc.CreateService(r.Context(), in)
		if err != nil {
			writeServiceRegError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionSRServiceCreate, TargetType: auditTargetServiceReg,
			TargetID: created.ID, Detail: map[string]any{"name": created.Name, "protocol": created.Protocol, "path": created.Path}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusCreated, map[string]any{
			"id": created.ID, "name": created.Name, "enabled": created.Enabled,
		})
	}
}

// makeEnsureServiceRegServiceHandler 返回 POST /api/servicereg/services/ensure
// (部署节点「一键生成」):幂等注册/刷新服务 —— 按(基域, 服务名, path)定位,存在即刷新上游
// 默认,不存在即创建;不自动建实例(实例由部署按目标机自动注册;static 无实例)。返回服务供表单回显。
func makeEnsureServiceRegServiceHandler(svc servicereg.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
		var req serviceRegServiceRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "请求体格式错误")
			return
		}
		in, ok := req.toCreateServiceInput()
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_service_reg", "domainId / name / upstreamPort 必填(静态托管服务可省略端口)")
			return
		}
		ensured, err := svc.EnsureService(r.Context(), in)
		if err != nil {
			writeServiceRegError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionSRServiceCreate, TargetType: auditTargetServiceReg,
			TargetID: ensured.ID, Detail: map[string]any{"name": ensured.Name, "ensured": true}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, map[string]any{
			"id": ensured.ID, "name": ensured.Name, "enabled": ensured.Enabled,
		})
	}
}

// makeUpdateServiceRegServiceHandler 返回 PUT /api/servicereg/services/{id}。
func makeUpdateServiceRegServiceHandler(svc servicereg.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
		var req serviceRegServiceRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "请求体格式错误")
			return
		}
		in := servicereg.UpdateServiceInput{}
		if req.Name != nil {
			in.Name = req.Name
		}
		if req.Aliases != nil {
			in.Aliases = req.Aliases
		}
		if req.Path != nil {
			in.Path = req.Path
		}
		if req.Protocol != nil {
			in.Protocol = req.Protocol
		}
		if req.UpstreamKind != nil {
			in.UpstreamKind = req.UpstreamKind
		}
		if req.Upstream != nil {
			in.Upstream = req.Upstream
		}
		if req.UpstreamPort != nil {
			in.UpstreamPort = req.UpstreamPort
		}
		if req.UpstreamPath != nil {
			in.UpstreamPath = req.UpstreamPath
		}
		if req.TCPListenPort != nil {
			in.TCPListenPort = req.TCPListenPort
		}
		if req.PeerNodeID != nil {
			in.PeerNodeID = req.PeerNodeID
		}
		if req.PeerServiceID != nil {
			in.PeerServiceID = req.PeerServiceID
		}
		if req.StripPathPrefix != nil {
			in.StripPathPrefix = req.StripPathPrefix
		}
		if req.DisableBuffering != nil {
			in.DisableBuffering = req.DisableBuffering
		}
		if req.ClientMaxBodySize != nil {
			in.ClientMaxBodySize = req.ClientMaxBodySize
		}
		if req.EdgeHTTPS != nil {
			in.EdgeHTTPS = req.EdgeHTTPS
		}
		id := chi.URLParam(r, "id")
		updated, err := svc.UpdateService(r.Context(), id, in)
		if err != nil {
			writeServiceRegError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionSRServiceUpdate, TargetType: auditTargetServiceReg,
			TargetID: id, Detail: map[string]any{"name": updated.Name, "ok": true}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, map[string]any{"id": updated.ID, "name": updated.Name})
	}
}

// makeDeleteServiceRegServiceHandler 返回 DELETE /api/servicereg/services/{id}。
func makeDeleteServiceRegServiceHandler(svc servicereg.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		id := chi.URLParam(r, "id")
		if err := svc.DeleteService(r.Context(), id); err != nil {
			writeServiceRegError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionSRServiceDelete, TargetType: auditTargetServiceReg,
			TargetID: id, Detail: map[string]any{"ok": true}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

// makeSetServiceRegServiceEnabledHandler 返回 POST /api/servicereg/services/{id}/enabled {enabled}。
func makeSetServiceRegServiceEnabledHandler(svc servicereg.Service, aud audit.Recorder) http.HandlerFunc {
	type request struct {
		Enabled bool `json:"enabled"`
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "请求体格式错误")
			return
		}
		id := chi.URLParam(r, "id")
		if err := svc.SetServiceEnabled(r.Context(), id, req.Enabled); err != nil {
			writeServiceRegError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionSRServiceEnable, TargetType: auditTargetServiceReg,
			TargetID: id, Detail: map[string]any{"enabled": req.Enabled}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

// makeListServiceRegForwardPeersHandler 返回 GET /api/servicereg/forward/peers:可用作
// 转发来源的 mesh 对端 + 各自服务目录可达性(服务表单「转发其他环境」的级联下拉数据)。
// Available = 对端已授权(其 forward ACL 含本节点)且目录可达。
func makeListServiceRegForwardPeersHandler(svc servicereg.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		items, err := svc.ForwardPeers(r.Context())
		if err != nil {
			writeServiceRegError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
	}
}

// makeApplyServiceRegHandler 返回 POST /api/servicereg/apply(手动全量收敛)。
func makeApplyServiceRegHandler(svc servicereg.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		if err := svc.Apply(r.Context()); err != nil {
			writeServiceRegError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionSRApply, TargetType: auditTargetServiceReg,
			TargetID: "gateway", Detail: map[string]any{"ok": true}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

// ---------- 实例 ----------

// serviceRegInstanceDTO 是服务实例对外响应体。
type serviceRegInstanceDTO struct {
	ID        string `json:"id"`
	ServiceID string `json:"serviceId"`
	ServerID  string `json:"serverId"`  // 归属服务器('' = 遗留数据待部署认领)
	Container string `json:"container"` // 容器名;非容器实例为空
	Port      int    `json:"port"`      // 服务端口(0 = 继承服务端口)
	HostPort  int    `json:"hostPort"`  // 网关反代宿主端口(0 = 继承)
	Attached  bool   `json:"attached"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

func toServiceRegInstanceDTO(i servicereg.Instance) serviceRegInstanceDTO {
	return serviceRegInstanceDTO{
		ID: i.ID, ServiceID: i.ServiceID, ServerID: i.ServerID, Container: i.Container,
		Port: i.Port, HostPort: i.HostPort, Attached: i.Attached,
		CreatedAt: i.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt: i.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

// makeListServiceRegInstancesHandler 返回 GET /api/servicereg/services/{id}/instances。
func makeListServiceRegInstancesHandler(svc servicereg.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		items, err := svc.ListInstances(r.Context(), chi.URLParam(r, "id"))
		if err != nil {
			writeServiceRegError(w, err)
			return
		}
		out := make([]serviceRegInstanceDTO, 0, len(items))
		for _, i := range items {
			out = append(out, toServiceRegInstanceDTO(i))
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": out})
	}
}

// makeAddServiceRegInstanceHandler 返回 POST /api/servicereg/services/{id}/instances
// {serverId, container, port, hostPort}(集群模型:server 必填;container 空 = 非容器实例;
// hostPort 0 = 继承。默认 attached 并立即 apply)。
func makeAddServiceRegInstanceHandler(svc servicereg.Service, aud audit.Recorder) http.HandlerFunc {
	type request struct {
		ServerID  string `json:"serverId"`
		Container string `json:"container"`
		Port      int    `json:"port"`
		HostPort  int    `json:"hostPort"`
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "请求体格式错误")
			return
		}
		inst, err := svc.AddInstance(r.Context(), chi.URLParam(r, "id"), req.ServerID, req.Container, req.Port, req.HostPort)
		if err != nil {
			writeServiceRegError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionSRInstanceAdd, TargetType: auditTargetServiceReg,
			TargetID: inst.ServiceID, Detail: map[string]any{"serverId": inst.ServerID, "container": inst.Container}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusCreated, toServiceRegInstanceDTO(*inst))
	}
}

// makeDeleteServiceRegInstanceHandler 返回 DELETE /api/servicereg/instances/{id}。
func makeDeleteServiceRegInstanceHandler(svc servicereg.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		id := chi.URLParam(r, "id")
		if err := svc.RemoveInstance(r.Context(), id); err != nil {
			writeServiceRegError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionSRInstanceRemove, TargetType: auditTargetServiceReg,
			TargetID: id, Detail: map[string]any{"ok": true}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}

// makeSetServiceRegInstanceAttachedHandler 返回 POST /api/servicereg/instances/{id}/attached
// {attached}(摘除 = 从 upstream 剔除并 reload,其余实例继续服务)。
func makeSetServiceRegInstanceAttachedHandler(svc servicereg.Service, aud audit.Recorder) http.HandlerFunc {
	type request struct {
		Attached bool `json:"attached"`
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "服务注册未初始化")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
		var req request
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "请求体格式错误")
			return
		}
		id := chi.URLParam(r, "id")
		if err := svc.SetInstanceAttached(r.Context(), id, req.Attached); err != nil {
			writeServiceRegError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: auditActor, Action: auditActionSRInstanceAttach, TargetType: auditTargetServiceReg,
			TargetID: id, Detail: map[string]any{"attached": req.Attached}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	}
}
