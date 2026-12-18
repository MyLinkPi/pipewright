// mesh_admin.go 是集群管理面(本节点 UI 用,admin session 鉴权,挂受保护 /api 组内):
//   - GET/PUT /api/mesh/settings :本节点身份与 EasyTier 组网配置;
//   - GET/PUT /api/mesh/acl      :四张默认全拒绝的授权单;
//   - GET/POST/DELETE /api/mesh/peers :已知节点注册表(发现登记 + 手工补录);
//   - GET /api/mesh/overview     :集群页聚合(本节点视角:EasyTier 链路 + 节点表 + 监督器运行态);
//   - GET /api/mesh/peers/{id}/{servers,projects,runs} :经本节点代理查询对端数据
//     (对端 ACL 决定可见性;未授权时返回 403 语义的 degraded 结构,前端显示占位徽标)。
package httpapi

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"

	"github.com/huangchengsir/pipewright/internal/audit"
	"github.com/huangchengsir/pipewright/internal/firewall"
	"github.com/huangchengsir/pipewright/internal/hookinvocation"
	"github.com/huangchengsir/pipewright/internal/mesh"
	"github.com/huangchengsir/pipewright/internal/mesh/easytier"
	"github.com/huangchengsir/pipewright/internal/project"
	"github.com/huangchengsir/pipewright/internal/pushsource"
	"github.com/huangchengsir/pipewright/internal/run"
	"github.com/huangchengsir/pipewright/internal/target"
	"github.com/huangchengsir/pipewright/internal/trigger"
	"github.com/huangchengsir/pipewright/internal/version"
)

// meshAdminDeps 扩充 meshDeps:管理面额外需要集群运行时视图(EasyTier 状态/监督器)。
type meshAdminDeps struct {
	meshDeps
	runtime meshRuntimeView
	// meshDNS 是集群 DNS 映射(域名 A 记录 → 本机虚拟 IP;nil = /api/mesh/dns-records*
	// 端点 503 降级)。装配层经 WithMeshDNS 注入。
	meshDNS *meshDNSDeps
	// switcher 是 Secure Mode 全集群统一开关协调器(nil = 相关端点 503 降级;
	// 单节点集群仍可用 —— 只剩本端自翻转路径)。装配层经 WithModeSwitcher 注入。
	switcher *mesh.ModeSwitcher
	// firewall 是集群防火墙(nil = wss 443 开关翻转后不联动重放)。装配层经
	// WithFirewallGuard 注入;mesh 设置保存方在 ListenWss443 翻转后调用 Reapply。
	firewall firewall.Service
}

// meshRuntimeView 是集群页运行时视图(由 cmd 装配的运行时循环实现;nil → 空态降级)。
type meshRuntimeView interface {
	// EasyTierStatus 返回组网状态快照(含链路表:每对端 p2p/中继、延迟、丢包)。
	EasyTierStatus(ctx context.Context) *easytier.Status
	// SupervisorSnapshot 返回托管 easytier-core 进程的运行态。
	SupervisorSnapshot() easytier.Runtime
	// ExternalMode 报告是否外部模式(运维自跑 EasyTier,只读状态)。
	ExternalMode() bool
	// Binaries 返回 easytier-core/cli 就位状态与自动下载进度。
	Binaries() easytier.BinStatus
	// TriggerDownload 手动触发一次二进制自动下载(幂等;未装配下载器时返回错误)。
	TriggerDownload() error
	// CredentialProvider 返回临时凭据签发器(外部模式/未运行返回 nil → 端点 503;
	// 接口化便于测试注入 fake)。
	CredentialProvider() easytier.CredentialIssuer
}

// NewMeshDeps 是装配层构造 meshDeps 的导出入口(字段未导出,经此一次性注入;
// runSub 为 SSE 订阅源,与 WithRuns 注入的相同;pushedRevs 为修订存储;webhookReceiver
// 处理集群转发的 webhook 投递;advertisePort 为广播给对端的 HTTP 端口)。
func NewMeshDeps(
	svc mesh.Service,
	receiver *mesh.Receiver,
	client *mesh.Client,
	projects project.Service,
	runs run.Service,
	runSub runSubscriber,
	parameters run.ParameterService,
	servers target.Service,
	pipelines pipelineLister,
	aud audit.Recorder,
	pushedRevs pushsource.Store,
	webhookReceiver *trigger.Receiver,
	advertisePort int,
) meshAdminDeps {
	return meshAdminDeps{meshDeps: meshDeps{
		mesh: svc, receiver: receiver, client: client, projects: projects, runs: runs,
		runSub: runSub, parameters: parameters, servers: servers, pipelines: pipelines,
		audit: aud, pushedRevs: pushedRevs, webhookReceiver: webhookReceiver, advertisePort: advertisePort,
	}}
}

// WithHookInvocations 注入集群入站 Hook 调用记录器。
func (d meshAdminDeps) WithHookInvocations(store *hookinvocation.Store) meshAdminDeps {
	d.hookInvocations = store
	return d
}

// WithRuntime 注入集群运行时视图(集群页链路状态/监督器运行态展示;nil → 空态降级)。
func (d meshAdminDeps) WithRuntime(view meshRuntimeView) meshAdminDeps {
	d.runtime = view
	return d
}

// WithServiceCatalog 注入本端服务目录源(跨环境转发;/api/mesh/servicereg/catalog 端点;
// servicereg.Service 满足接口。nil → 端点 503 降级)。
func (d meshAdminDeps) WithServiceCatalog(src meshCatalogSource) meshAdminDeps {
	d.catalogSrc = src
	return d
}

// WithSharedBuild 注入集群级共享构建机运行时(0086;/api/mesh/build/* 入站端点与
// /api/build/shared/* 管理端点的数据源;build.SharedBuildServer 满足接口。nil → 端点缺席)。
func (d meshAdminDeps) WithSharedBuild(rt sharedBuildRuntime) meshAdminDeps {
	d.shared = rt
	return d
}

// WithModeSwitcher 注入 Secure Mode 统一开关协调器(nil = 相关端点 503 降级)。
func (d meshAdminDeps) WithModeSwitcher(sw *mesh.ModeSwitcher) meshAdminDeps {
	d.switcher = sw
	return d
}

// WithFirewallGuard 注入集群防火墙(wss 443 监听开关联动:翻转后立即重放规则,
// 443 的保护/排除即刻切换;nil = 不联动)。
func (d meshAdminDeps) WithFirewallGuard(fw firewall.Service) meshAdminDeps {
	d.firewall = fw
	return d
}

// meshServices 返回 mesh 服务(未装配集群时为 nil;供挂在受保护组的只读端点取用,
// 如 webhook-endpoints 的可选环境地址列表)。
func (o *options) meshServices() mesh.Service {
	if o.mesh == nil {
		return nil
	}
	return o.mesh.meshDeps.mesh
}

// mountMeshAdmin 把管理面端点挂进受保护 /api 组(路径前缀 /mesh;admin 组内)。
func mountMeshAdmin(ar chi.Router, d meshAdminDeps) {
	ar.Get("/mesh/settings", makeMeshSettingsGetHandler(d.mesh))
	ar.Put("/mesh/settings", makeMeshSettingsPutHandler(d.mesh, d.audit, d.firewall))
	// 443 可绑定性探测(设置界面勾选 wss 443 时的即时预检;与 PUT 守卫同一探测)。
	ar.Get("/mesh/wss443-check", makeMeshWss443CheckHandler())
	ar.Get("/mesh/acl", makeMeshACLGetHandler(d.mesh))
	ar.Put("/mesh/acl", makeMeshACLPutHandler(d.mesh, d.audit))
	ar.Get("/mesh/peers", makeMeshPeersListHandler(d.mesh))
	ar.Post("/mesh/peers", makeMeshPeersSaveHandler(d.mesh, d.audit))
	ar.Delete("/mesh/peers/{id}", makeMeshPeersDeleteHandler(d.mesh, d.audit))
	ar.Get("/mesh/overview", makeMeshOverviewHandler(d))
	ar.Get("/mesh/peers/{id}/servers", makeMeshPeerServersHandler(d))
	ar.Get("/mesh/peers/{id}/projects", makeMeshPeerProjectsHandler(d))
	ar.Get("/mesh/peers/{id}/runs", makeMeshPeerRunsHandler(d))
	// 手动触发 EasyTier 二进制自动下载(异步;进度经 overview 的 binaries 字段轮询)。
	ar.Post("/mesh/easytier/download", makeMeshEasyTierDownloadHandler(d))
	// 查看已保存的组网密钥(把新节点加入集群时需要对端输入同一密钥——密钥是管理员
	// 自创的共享密钥,非外发凭据,须可回显;每次查看留审计,同凭据 reveal 先例)。
	ar.Post("/mesh/settings/reveal-secret", makeMeshRevealSecretHandler(d))
	// 导出客户端加入配置(YAML 文件下载:网络名/密钥/peers/可路由网段,客户端导入即用;
	// 含明文密钥,与 reveal-secret 同级敏感,每次导出留审计)。
	ar.Get("/mesh/client-config", makeMeshClientConfigHandler(d))
	// 凭据 API 令牌(外部系统自动申请用;明文仅创建响应一次)。凭据签发三端点
	// (issue/list/revoke)挂根路由双通道认证,见 mesh_credentials_admin.go。
	ar.Get("/mesh/api-tokens", makeMeshApiTokenListHandler(d))
	ar.Post("/mesh/api-tokens", makeMeshApiTokenCreateHandler(d))
	ar.Delete("/mesh/api-tokens/{name}", makeMeshApiTokenDeleteHandler(d))
	// Secure Mode 全集群统一开关(发起/撤销/状态)。
	ar.Post("/mesh/secure-mode/switch", makeMeshSecureModeSwitchHandler(d))
	ar.Post("/mesh/secure-mode/abort", makeMeshSecureModeAbortHandler(d))
	ar.Get("/mesh/secure-mode/status", makeMeshSecureModeStatusHandler(d))
	// 集群 DNS 映射(域名 A 记录 → 本机虚拟 IP;自动跟随由运行时 Syncer 承担,
	// sync 端点供设置页手动「立即同步」)。
	if d.meshDNS != nil {
		ar.Get("/mesh/dns-records", makeMeshDnsRecordsListHandler(d))
		ar.Post("/mesh/dns-records", makeMeshDnsRecordsCreateHandler(d))
		ar.Put("/mesh/dns-records/{id}", makeMeshDnsRecordsUpdateHandler(d))
		ar.Delete("/mesh/dns-records/{id}", makeMeshDnsRecordsDeleteHandler(d))
		ar.Post("/mesh/dns-records/sync", makeMeshDnsRecordsSyncHandler(d))
	}
}

// clientJoinYAML / clientConfigExport 是导出文件的 YAML 结构(与 pwclient 客户端配置
// schema 对齐:join 与 routes 两个顶层键即客户端导入所取的字段)。
type clientJoinYAML struct {
	NetworkName   string `yaml:"networkName"`
	NetworkSecret string `yaml:"networkSecret"`
	// SecureMode 记录导出时本节点的 Secure Mode 状态(排障/留档);pwclient 始终以
	// Secure Mode 接入、不消费该字段。服务端未开启 Secure Mode 时客户端无法接入。
	SecureMode bool     `yaml:"secureMode"`
	Peers      []string `yaml:"peers"`
}

type clientConfigExport struct {
	Join   clientJoinYAML `yaml:"join"`
	Routes []string       `yaml:"routes"`
	Export struct {
		From            string `yaml:"from"`
		NodeID          string `yaml:"nodeId"`
		PlatformVersion string `yaml:"platformVersion"`
	} `yaml:"export"`
}

// makeMeshClientConfigHandler 导出 pipewright-client.yaml:Win11 客户端(pwclient)导入后
// 加入本集群网络,routes 预填本节点通告的自定义网段(客户端可自行删减;留空 = 路由全部
// 通告网段)。前置校验:集群已启用且网络名/组网密钥已配置。
func makeMeshClientConfigHandler(d meshAdminDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.mesh == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "集群服务未初始化")
			return
		}
		st, err := d.mesh.Settings(r.Context())
		if err != nil {
			writeServerError(w, err)
			return
		}
		secret, err := d.mesh.NetworkSecret(r.Context())
		if err != nil {
			writeMeshError(w, err)
			return
		}
		if !st.Enabled || st.NetworkName == "" || secret == "" {
			writeError(w, http.StatusConflict, "mesh_incomplete",
				"集群组网未配置完整(需启用集群并设置网络名与组网密钥),无法导出客户端配置")
			return
		}
		if len(st.Peers) == 0 {
			writeError(w, http.StatusConflict, "mesh_incomplete",
				"尚未配置任何对端地址(peers),客户端将无法找到入网入口;请先在集群设置中配置至少一个公网可达的对端地址")
			return
		}

		var doc clientConfigExport
		doc.Join = clientJoinYAML{
			NetworkName: st.NetworkName, NetworkSecret: secret,
			SecureMode: st.SecureMode, Peers: st.Peers,
		}
		doc.Routes = st.ProxyNetworksCustom
		doc.Export.From = st.Name
		doc.Export.NodeID = st.NodeID
		doc.Export.PlatformVersion = version.Version
		out, err := yaml.Marshal(doc)
		if err != nil {
			writeServerError(w, err)
			return
		}
		recordAudit(r.Context(), d.audit, audit.Entry{
			Actor: "admin", Action: "mesh_client_config_export", TargetType: "mesh_settings", TargetID: st.NodeID,
			Detail: map[string]any{"routes": len(doc.Routes), "peers": len(doc.Join.Peers)},
			IP:     clientIP(r),
		})
		w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="pipewright-client.yaml"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(out)
	}
}

// makeMeshRevealSecretHandler 返回已保存组网密钥的明文(POST + admin + CSRF + 审计)。
// 未设置时返回空串(非错误,前端据此提示先设置)。
func makeMeshRevealSecretHandler(d meshAdminDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.mesh == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "集群服务未初始化")
			return
		}
		secret, err := d.mesh.NetworkSecret(r.Context())
		if err != nil {
			writeMeshError(w, err)
			return
		}
		recordAudit(r.Context(), d.audit, audit.Entry{
			Actor: "admin", Action: "mesh_network_secret_reveal", TargetType: "mesh_settings", TargetID: "network_secret",
			IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, map[string]string{"secret": secret})
	}
}

// makeMeshEasyTierDownloadHandler 触发一次 easytier-core/cli 自动下载(镜像感知 +
// digest 校验;幂等)。写方法,过 auth + CSRF。
func makeMeshEasyTierDownloadHandler(d meshAdminDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.runtime == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "集群运行时未装配")
			return
		}
		if err := d.runtime.TriggerDownload(); err != nil {
			writeError(w, http.StatusServiceUnavailable, "internal", err.Error())
			return
		}
		recordAudit(r.Context(), d.audit, audit.Entry{
			Actor: "admin", Action: "mesh_easytier_download", TargetType: "mesh_settings", TargetID: "easytier",
			IP: clientIP(r),
		})
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true})
	}
}

// mountPushedSource 把「被推送源」项目的修订查询挂进主保护组(普通用户可访问,
// 与手动触发同级):GET /api/projects/{id}/pushed-revisions 供运行对话框的修订/条目选择器。
func mountPushedSource(ar chi.Router, d meshDeps) {
	ar.Get("/projects/{id}/pushed-revisions", makePushedRevisionsHandler(d))
}

// makePushedRevisionsHandler 列出 pushed 项目的修订(标签/条目清单/时间;条目名供多选)。
func makePushedRevisionsHandler(d meshDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.pushedRevs == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "推送源未初始化")
			return
		}
		revs, err := d.pushedRevs.List(r.Context(), chi.URLParam(r, "id"), 50)
		if err != nil {
			writeServerError(w, err)
			return
		}
		items := make([]map[string]any, 0, len(revs))
		for _, rev := range revs {
			names := make([]string, 0, len(rev.Items))
			for _, it := range rev.Items {
				names = append(names, it.Name)
			}
			items = append(items, map[string]any{
				"id": rev.ID, "label": rev.Label, "items": names,
				"originNode": rev.OriginNodeID, "createdAt": rev.CreatedAt,
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items})
	}
}

// meshSettingsDTO 是设置回显(密钥只报存在性;EasyTier 密钥绝不回显)。
type meshSettingsDTO struct {
	NodeID       string   `json:"nodeId"`
	Name         string   `json:"name"`
	Enabled      bool     `json:"enabled"`
	PublicKey    string   `json:"publicKey"`
	APIPort      int      `json:"apiPort"`
	EasyTierMode string   `json:"easytierMode"`
	EasyTierRPC  string   `json:"easytierRpc"`
	NetworkName  string   `json:"networkName"`
	VirtualIP    string   `json:"virtualIp"`
	Peers        []string `json:"peers"`
	// ProxyNetworksCustom 是管理员自定义的子网代理通告网段(cidr;本节点可达的远端网段,
	// 通告后全网经此访问,EasyTier 内置 NAT 保证返程)。
	ProxyNetworksCustom []string `json:"proxyNetworksCustom"`
	// AcceptNetworksCustom 是本节点显式接受的跨环境通告网段(路由白名单手动项;
	// 自动项仅各环境网关 /32,其他环境的自定义网段须在此逐项确认后才路由)。
	AcceptNetworksCustom []string `json:"acceptNetworksCustom"`
	// EnableExitNode 允许本节点充当客户端本地代理的出口节点(默认关)。
	EnableExitNode bool `json:"enableExitNode"`
	// ListenWss443 额外以 wss 监听 443(受限网络以标准 HTTPS 端口入网;仅 managed 模式)。
	ListenWss443 bool `json:"listenWss443"`
	// RelayOnly 中转模式:仅连接配置的对端,其余节点经中继(受限网络防 P2P 直连被断网)。
	RelayOnly bool `json:"relayOnly"`
	// SecureMode 本节点是否以 --secure-mode 运行(统一开关协议翻转;直改是恢复舱口)。
	SecureMode bool `json:"secureMode"`
	HasSecret  bool `json:"hasSecret"`
}

func toMeshSettingsDTO(st *mesh.Settings) meshSettingsDTO {
	return meshSettingsDTO{
		NodeID: st.NodeID, Name: st.Name, Enabled: st.Enabled, PublicKey: st.PublicKey,
		APIPort: st.APIPort, EasyTierMode: st.EasyTierMode, EasyTierRPC: st.EasyTierRPC,
		NetworkName: st.NetworkName, VirtualIP: st.VirtualIP, Peers: st.Peers,
		ProxyNetworksCustom:  st.ProxyNetworksCustom,
		AcceptNetworksCustom: st.AcceptNetworksCustom,
		EnableExitNode:       st.EnableExitNode,
		ListenWss443:         st.ListenWss443,
		RelayOnly:            st.RelayOnly,
		SecureMode:           st.SecureMode,
		HasSecret:            st.HasSecret,
	}
}

func makeMeshSettingsGetHandler(svc mesh.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "集群服务未初始化")
			return
		}
		st, err := svc.Settings(r.Context())
		if err != nil {
			writeServerError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, toMeshSettingsDTO(st))
	}
}

// probeTCPPort 是端口探测的可替换入口(生产指向 easytier.ProbeTCP;测试打桩覆盖)。
var probeTCPPort = easytier.ProbeTCP

// firewallReapply 是防火墙重放的可替换入口(生产直调 fw.Reapply;测试打桩覆盖)。
var firewallReapply = func(ctx context.Context, fw firewall.Service) error {
	if fw == nil {
		return nil
	}
	_, err := fw.Reapply(ctx)
	return err
}

// makeMeshWss443CheckHandler 探测本机 443 可绑定性(占用时 best-effort 带占用进程)。
func makeMeshWss443CheckHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := probeTCPPort(443)
		writeJSON(w, http.StatusOK, map[string]any{
			"available": p.Available,
			"reason":    p.Reason,
			"detail":    p.Detail,
		})
	}
}

func makeMeshSettingsPutHandler(svc mesh.Service, aud audit.Recorder, fw firewall.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "集群服务未初始化")
			return
		}
		var body struct {
			Name                 *string   `json:"name"`
			Enabled              *bool     `json:"enabled"`
			APIPort              *int      `json:"apiPort"`
			EasyTierMode         *string   `json:"easytierMode"`
			EasyTierRPC          *string   `json:"easytierRpc"`
			NetworkName          *string   `json:"networkName"`
			NetworkSecret        *string   `json:"networkSecret"`
			VirtualIP            *string   `json:"virtualIp"`
			Peers                *[]string `json:"peers"`
			ProxyNetworksCustom  *[]string `json:"proxyNetworksCustom"`
			AcceptNetworksCustom *[]string `json:"acceptNetworksCustom"`
			EnableExitNode       *bool     `json:"enableExitNode"`
			ListenWss443         *bool     `json:"listenWss443"`
			RelayOnly            *bool     `json:"relayOnly"`
			// SecureMode 直改仅作恢复舱口(节点失联错过齐切后手动对齐);常规启停
			// 走 /mesh/secure-mode/switch 统一协议。
			SecureMode *bool `json:"secureMode"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_body", "请求体不是合法 JSON")
			return
		}
		// 保存前取当前值(仅当请求携带影响 443 归属的字段时):wss 443 预检守卫与保存后
		// 的防火墙联动都以「保存前」的状态为基准。
		var cur *mesh.Settings
		if body.ListenWss443 != nil || body.Enabled != nil || body.EasyTierMode != nil || body.NetworkName != nil {
			var err error
			if cur, err = svc.Settings(r.Context()); err != nil {
				writeServerError(w, err)
				return
			}
			// wss 443 预检守卫:翻转 false→true 时探测端口,不可绑定(被 Web/Nginx 占用、
			// 非 root 无低位端口权限)直接拒绝 —— 否则 easytier-core 绑定失败进入退避重启
			// 循环。已开启状态下重存其他字段不重复拦截(探测仅是保存时点快照)。
			if body.ListenWss443 != nil && *body.ListenWss443 && !cur.ListenWss443 {
				if p := probeTCPPort(443); !p.Available {
					writeError(w, http.StatusConflict, "wss_443_unavailable", wss443UnavailableMsg(p))
					return
				}
			}
		}
		st, err := svc.SaveSettings(r.Context(), mesh.SaveSettingsInput{
			Name: body.Name, Enabled: body.Enabled, APIPort: body.APIPort,
			EasyTierMode: body.EasyTierMode, EasyTierRPC: body.EasyTierRPC,
			NetworkName: body.NetworkName, NetworkSecret: body.NetworkSecret,
			VirtualIP: body.VirtualIP, Peers: body.Peers,
			ProxyNetworksCustom:  body.ProxyNetworksCustom,
			AcceptNetworksCustom: body.AcceptNetworksCustom,
			EnableExitNode:       body.EnableExitNode,
			ListenWss443:         body.ListenWss443,
			RelayOnly:            body.RelayOnly,
			SecureMode:           body.SecureMode,
		})
		if err != nil {
			writeMeshError(w, err)
			return
		}
		// 防火墙联动:443 归属态变化后立即重放集群防火墙规则(归 easytier-core 则从保护集
		// 排除,否则恢复保护)。判据是保存前后的保留态(mesh.ReservesWss443)而非单个开关:
		// 停用集群/切外部模式/清空网络名同样会让托管进程停跑,443 须即刻交还防火墙。
		// 设置已落库,重放失败只记日志不回滚设置 —— 固化(active)阶段 KeepAlive 的生效集
		// 指纹断言会在下一拍重放自愈(见 firewall.assertRules)。
		if cur != nil && mesh.ReservesWss443(st) != mesh.ReservesWss443(cur) {
			if err := firewallReapply(r.Context(), fw); err != nil {
				log.Printf("[mesh] 443 归属态变化后重放防火墙规则失败(固化阶段将由保活重试): %v", err)
			}
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: "admin", Action: "mesh_settings_save", TargetType: "mesh_settings", TargetID: st.NodeID,
			// listenWss443 入审计:该开关经防火墙联动把 443 对公网放开,须可追溯谁开的。
			Detail: map[string]any{"enabled": st.Enabled, "easytierMode": st.EasyTierMode, "listenWss443": st.ListenWss443},
			IP:     clientIP(r),
		})
		writeJSON(w, http.StatusOK, toMeshSettingsDTO(st))
	}
}

// wss443UnavailableMsg 把探测结果转成管理员可读的拒绝原因(占用带进程,无权限带提示)。
func wss443UnavailableMsg(p easytier.PortProbe) string {
	switch p.Reason {
	case "in_use":
		if p.Detail != "" {
			return "443 端口已被占用(" + p.Detail + ");请释放端口或改用 Nginx SNI 分流"
		}
		return "443 端口已被占用;请释放端口或改用 Nginx SNI 分流"
	case "permission":
		return "当前用户无绑定 443 的权限(Linux 低位端口需 root/CAP_NET_BIND_SERVICE)"
	default:
		return "443 端口探测失败:" + p.Detail
	}
}

func makeMeshACLGetHandler(svc mesh.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "集群服务未初始化")
			return
		}
		acl, err := svc.ACL(r.Context())
		if err != nil {
			writeServerError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, acl)
	}
}

func makeMeshACLPutHandler(svc mesh.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "集群服务未初始化")
			return
		}
		var acl mesh.ACL
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&acl); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_body", "请求体不是合法 JSON")
			return
		}
		if err := svc.SaveACL(r.Context(), acl); err != nil {
			writeMeshError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: "admin", Action: "mesh_acl_save", TargetType: "mesh_acl", TargetID: "acl",
			Detail: map[string]any{
				"visibleTo": len(acl.VisibleTo), "pushAllowed": len(acl.PushAllowed),
				"triggerAllowed": len(acl.TriggerAllowed), "forwardAllowed": len(acl.ForwardAllowed),
			},
			IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, acl)
	}
}

func makeMeshPeersListHandler(svc mesh.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "集群服务未初始化")
			return
		}
		peers, err := svc.ListPeers(r.Context())
		if err != nil {
			writeServerError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": peers})
	}
}

func makeMeshPeersSaveHandler(svc mesh.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "集群服务未初始化")
			return
		}
		var p mesh.Peer
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&p); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_body", "请求体不是合法 JSON")
			return
		}
		if err := svc.SaveManualPeer(r.Context(), p); err != nil {
			writeMeshError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: "admin", Action: "mesh_peer_save", TargetType: "mesh_peer", TargetID: p.NodeID,
			Detail: map[string]any{"virtualIp": p.VirtualIP}, IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

func makeMeshPeersDeleteHandler(svc mesh.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "集群服务未初始化")
			return
		}
		id := chi.URLParam(r, "id")
		if err := svc.DeletePeer(r.Context(), id); err != nil {
			writeMeshError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor: "admin", Action: "mesh_peer_delete", TargetType: "mesh_peer", TargetID: id, IP: clientIP(r),
		})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

// meshOverviewPeer 是集群页节点行:注册表信息 + EasyTier 链路(p2p/中继)按虚拟 IP 关联。
type meshOverviewPeer struct {
	mesh.Peer
	Online    bool    `json:"online"`   // EasyTier 链路存在且 hello 最近可达
	LinkType  string  `json:"linkType"` // p2p | relay | ""
	RelayVia  string  `json:"relayVia"` // 中继节点标识(relay 时)
	LatencyMS float64 `json:"latencyMs"`
}

// makeMeshOverviewHandler 聚合本节点视角的集群状态(集群页首屏;对端明细按需另查 peers/{id}/*)。
func makeMeshOverviewHandler(d meshAdminDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if d.mesh == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "集群服务未初始化")
			return
		}
		st, err := d.mesh.Settings(r.Context())
		if err != nil {
			writeServerError(w, err)
			return
		}
		peers, _ := d.mesh.ListPeers(r.Context())
		out := map[string]any{
			"settings": toMeshSettingsDTO(st),
		}
		links := map[string]easytier.Link{}
		var et easytier.Status
		if d.runtime != nil {
			out["externalMode"] = d.runtime.ExternalMode()
			out["supervisor"] = d.runtime.SupervisorSnapshot()
			out["binaries"] = d.runtime.Binaries()
			if es := d.runtime.EasyTierStatus(r.Context()); es != nil {
				et = *es
				for _, l := range es.Links {
					links[l.VirtualIP] = l
				}
			}
		} else {
			out["externalMode"] = false
		}
		et.Links = nil // 单独摘出后不再重复内嵌全表
		out["easytier"] = et
		rows := make([]meshOverviewPeer, 0, len(peers))
		for _, p := range peers {
			// 本节点自身不进对端表:注册表语义是「对端」,而 EasyTier 链路表恒不含本机,
			// 自身行永不匹配链路 → 恒显离线(历史版本发现循环可能把自己误登记,由
			// mesh_runtime 侧清理;此处兜底不再外显)。本机信息由概览卡 selfIp 呈现。
			if p.NodeID == st.NodeID || (et.SelfIP != "" && p.VirtualIP == et.SelfIP) {
				continue
			}
			row := meshOverviewPeer{Peer: p}
			if l, ok := links[p.VirtualIP]; ok {
				row.Online = true
				row.LatencyMS = l.LatencyMS
				if l.Relay {
					row.LinkType = "relay"
					row.RelayVia = l.RelayVia
				} else {
					row.LinkType = "p2p"
				}
			}
			rows = append(rows, row)
		}
		out["peers"] = rows
		writeJSON(w, http.StatusOK, out)
	}
}

// proxyDegraded 是对端查询不可用/未授权时的统一降级结构(前端据此显示占位)。
type proxyDegraded struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason"`
}

// writeMeshProxyResult 把对端代理查询结果写回:成功原样透传 JSON;
// ErrForbidden → 200 + degraded{forbidden}(占位而非错误,集群页继续渲染其余节点);
// ErrPeerUnreachable → 200 + degraded{unreachable}。
func writeMeshProxyResult(w http.ResponseWriter, body []byte, err error) {
	if err == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
		return
	}
	msg := err.Error()
	if strings.Contains(msg, mesh.ErrForbidden.Error()) {
		writeJSON(w, http.StatusOK, proxyDegraded{Available: false, Reason: "forbidden"})
		return
	}
	writeJSON(w, http.StatusOK, proxyDegraded{Available: false, Reason: "unreachable"})
}

// peerFromRequest 解析 {id} 并定位对端(未知 → 404)。
func peerFromRequest(w http.ResponseWriter, r *http.Request, svc mesh.Service) *mesh.Peer {
	id := chi.URLParam(r, "id")
	p, err := svc.GetPeer(r.Context(), id)
	if err != nil {
		writeMeshError(w, err)
		return nil
	}
	return p
}

// makeMeshPeerServersHandler 代理查询对端服务器指标(集群页机器状态)。
func makeMeshPeerServersHandler(d meshAdminDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := peerFromRequest(w, r, d.mesh)
		if p == nil {
			return
		}
		body, err := d.client.DoRaw(r.Context(), p, http.MethodGet, "/api/mesh/servers/metrics", nil)
		writeMeshProxyResult(w, body, err)
	}
}

// makeMeshPeerProjectsHandler 代理查询对端项目清单(mesh_trigger 选择器/集群页)。
func makeMeshPeerProjectsHandler(d meshAdminDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := peerFromRequest(w, r, d.mesh)
		if p == nil {
			return
		}
		body, err := d.client.DoRaw(r.Context(), p, http.MethodGet, "/api/mesh/projects", nil)
		writeMeshProxyResult(w, body, err)
	}
}

// makeMeshPeerRunsHandler 代理查询对端项目运行(集群页流水线状态)。
func makeMeshPeerRunsHandler(d meshAdminDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := peerFromRequest(w, r, d.mesh)
		if p == nil {
			return
		}
		path := "/api/mesh/projects/" + r.URL.Query().Get("projectId") + "/runs"
		body, err := d.client.DoRaw(r.Context(), p, http.MethodGet, path, nil)
		writeMeshProxyResult(w, body, err)
	}
}
