// Package projectpurge 编排「删除项目时的完整清理」。
//
// 删除项目本身(平台数据库数据)由 internal/project 负责;本包负责**可选的额外清理项**,
// 每一项由调用方独立勾选(也可全不选):
//
//	repoMirror    平台本地 git 仓库镜像缓存(无其它项目共用同一 repo_url 才删)
//	services      本项目**独占**的已注册服务(级联删实例 + 网关配置收敛);被其它项目引用的跳过
//	containers    目标机上由这些服务注册出的容器(docker rm -f);依赖 services
//	anonymousVolumes 删除容器时一并清理匿名卷(docker rm -f -v);依赖 containers;
//	                  具名卷(含平台自动生成的 pw-* 卷)与宿主目录绑定不受影响
//	notifications 项目级通知路由与模板(无外键的孤儿行;全局行绝不动)
//	artifacts     触发一轮制品库孤儿回收(内容寻址跨项目去重,只能交给 GC,24h 宽限)
//
// 执行顺序与失败语义(关键:先做不可逆的远端动作,全部成功才删平台数据):
//  1. 校验项目存在 / 无进行中运行 / 选项合法,并快照 refs、实例、服务器名、repo_url;
//  2. 容器(勾选时):任一失败 → 立即返回 ErrContainerCleanupFailed,**什么都不删**
//     (删掉实例/服务行后就再也定位不到容器);
//  3. 服务(勾选时):行删失败阻断;仅网关收敛(apply)失败记 warning(下次 apply 自愈);
//  4. 通知(勾选时):失败阻断;
//  5. 平台数据:project.Service.Delete,失败阻断;
//  6. 镜像回收 / 制品 GC:best-effort,失败仅 warning。
//
// 定位规则:
//   - 服务归属来自流水线 spec 部署节点的 regServiceId(legacy gatewayService 按服务名兜底),
//     与 httpapi 的 matchProjectServiceRegs 同一语义;服务注册表本身没有 project_id。
//   - 容器以**服务注册实例表**为准(Instance.ServerID + Instance.Container):deploy_targets
//     没有容器列,spec 的 containerName 只是基础名(滚动升级会改名),都不可靠。
//   - 未绑定服务注册的部署容器无法定位 → 预览 warnings 提示需手工清理。
package projectpurge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/huangchengsir/pipewright/internal/project"
	"github.com/huangchengsir/pipewright/internal/servicereg"
	"github.com/huangchengsir/pipewright/internal/target"
)

// 领域错误。错误体绝不含明文 / 凭据 / 内部栈。
var (
	// ErrInvalidOptions 表示清理选项组合非法(如勾了容器清理却没勾服务清理:
	// 只删容器会让网关 upstream 指向已消失的端点)。
	ErrInvalidOptions = errors.New("projectpurge: invalid options")
	// ErrContainerCleanupFailed 表示目标机容器清理失败;调用方必须中止删除(平台数据未动)。
	ErrContainerCleanupFailed = errors.New("projectpurge: container cleanup failed")
)

// containerExecTimeout 是单台目标机单条容器命令的执行超时(防一台挂死拖垮整次删除)。
const containerExecTimeout = 30 * time.Second

// containerNameRe 是容器名白名单(与 internal/httpapi 的 reDockerTgt 同纪律:仅字母数字与 . _ -,
// 不以 - 开头),杜绝把用户数据拼进 docker 参数。
var containerNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// volumeNameRe 是数据卷名白名单(与容器名同纪律);卷名来自 docker inspect,仍过白名单后才拼入命令参数。
var volumeNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// anonymousVolumeLabel 是 Docker Engine 23.0+ 为匿名卷自动打的标签;显式命名卷(含平台自动生成的
// pw-* 卷)没有该标签。
const anonymousVolumeLabel = "com.docker.volume.anonymous"

// anonymousVolumeIDRe 匹配 Docker 为匿名卷自动生成的卷名(stringid.GenerateRandomID,64 位小写十六进制)。
// 23.0 之前创建的匿名卷没有 anonymousVolumeLabel 标签,只能靠这一形态识别。
var anonymousVolumeIDRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Options 是本次删除要额外执行的清理项(全 false = 只删平台数据)。
type Options struct {
	RepoMirror bool `json:"repoMirror"`
	Services   bool `json:"services"`
	Containers bool `json:"containers"`
	// AnonymousVolumes 删除容器时附带 -v,清理容器关联的匿名卷(具名卷不会删);依赖 Containers。
	AnonymousVolumes bool `json:"anonymousVolumes"`
	Notifications    bool `json:"notifications"`
	Artifacts        bool `json:"artifacts"`
}

// Any 报告是否有任一额外清理项被勾选。
func (o Options) Any() bool {
	return o.RepoMirror || o.Services || o.Containers || o.AnonymousVolumes || o.Notifications || o.Artifacts
}

// ProjectService 是 project.Service 的窄面(本包只需读项目 + 删项目)。
type ProjectService interface {
	Get(ctx context.Context, id string) (*project.Project, error)
	Delete(ctx context.Context, id string) error
}

// RegRefReader 是 pipeline.Service 的只读窄面:项目流水线绑定的服务注册引用。
type RegRefReader interface {
	RegServiceRefs(ctx context.Context, projectID string) ([]string, error)
	RegServiceRefsByProject(ctx context.Context) (map[string][]string, error)
}

// ServiceRegistry 是 servicereg.Service 的窄面(列服务 / 列实例 / 删服务)。
type ServiceRegistry interface {
	ListServices(ctx context.Context) ([]servicereg.ServiceWithDomain, error)
	ListInstances(ctx context.Context, serviceID string) ([]servicereg.Instance, error)
	DeleteService(ctx context.Context, id string) error
}

// TargetExec 是 target.Service 的窄面(取服务器 + array 化命令执行)。
type TargetExec interface {
	Get(ctx context.Context, id string) (*target.Server, error)
	Exec(ctx context.Context, serverID string, cmd []string) (*target.ExecResult, error)
}

// Deps 是编排所需的依赖。
type Deps struct {
	// DB 用于计数与删除项目级通知路由/模板(这两张表无外键,不会随项目级联清理)。
	DB        *sql.DB
	Projects  ProjectService
	Pipelines RegRefReader
	Registry  ServiceRegistry
	Targets   TargetExec
	// Mirror 回收平台本地 git 镜像(既有 projectMirrorCleaner);nil = 不装配。
	Mirror func(ctx context.Context, repoURL string)
	// GC 触发一轮制品库孤儿回收(retention.GCOrphans);nil = 不装配。
	GC func(ctx context.Context) (int, error)
}

// Service 是清理编排器。
type Service struct {
	deps Deps
}

// New 构造编排器。
func New(d Deps) *Service { return &Service{deps: d} }

// ProjectRef 是「引用某资源的另一个项目」的展示信息。
type ProjectRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ServiceImpact 是一个与本项目绑定的已注册服务及其影响面。
type ServiceImpact struct {
	ID             string       `json:"id"`
	Name           string       `json:"name"`
	FQDN           string       `json:"fqdn"`
	Exclusive      bool         `json:"exclusive"`
	ReferencedBy   []ProjectRef `json:"referencedBy"`
	InstanceCount  int          `json:"instanceCount"`
	ContainerCount int          `json:"containerCount"`
}

// ContainerImpact 是目标机上一个可定位的容器(来自服务注册实例表)。
type ContainerImpact struct {
	ServerID    string `json:"serverId"`
	ServerName  string `json:"serverName"`
	Container   string `json:"container"`
	ServiceID   string `json:"serviceId"`
	ServiceName string `json:"serviceName"`
}

// MirrorImpact 是本地 git 镜像的影响面(是否与其它项目共用同一 repo_url)。
type MirrorImpact struct {
	Shared     bool         `json:"shared"`
	SharedWith []ProjectRef `json:"sharedWith"`
}

// Counts 是「平台数据」必清项的规模(仅供展示;恒会清理)。
type Counts struct {
	PipelineConfigs int `json:"pipelineConfigs"`
	Runs            int `json:"runs"`
	DeployTargets   int `json:"deployTargets"`
	RunLogs         int `json:"runLogs"`
	Artifacts       int `json:"artifacts"`
	Routes          int `json:"routes"`
	Templates       int `json:"templates"`
}

// Preview 是删除前的影响预览(只读)。
type Preview struct {
	ProjectID   string            `json:"projectId"`
	ProjectName string            `json:"projectName"`
	Platform    Counts            `json:"platform"`
	RepoMirror  MirrorImpact      `json:"repoMirror"`
	Services    []ServiceImpact   `json:"services"`
	Containers  []ContainerImpact `json:"containers"`
	Warnings    []string          `json:"warnings"`
}

// ContainerResult 是单个容器的清理结果。
type ContainerResult struct {
	ServerID   string `json:"serverId"`
	ServerName string `json:"serverName"`
	Container  string `json:"container"`
	// Removed=false 表示目标机上该容器已不存在(幂等,视为已清理)。
	Removed bool `json:"removed"`
}

// AnonymousVolumeResult 是一个匿名卷的清理结果(删除后经 docker volume ls 复核)。
type AnonymousVolumeResult struct {
	ServerID   string `json:"serverId"`
	ServerName string `json:"serverName"`
	Container  string `json:"container"`
	Volume     string `json:"volume"`
	// Removed=false 表示删除容器后该卷仍存在或无法确认(仍被其它容器占用、删除命令未清理,或复核失败)。
	Removed bool `json:"removed"`
}

// NotificationItem 是清理掉的一条项目级通知配置(回执核对用:只有 ID / 事件 / 渠道,绝无消息正文)。
type NotificationItem struct {
	Kind        string `json:"kind"` // route | template
	ID          string `json:"id"`
	Event       string `json:"event"`
	ChannelID   string `json:"channelId,omitempty"`
	ChannelName string `json:"channelName,omitempty"`
}

// Cleaned 是实际清理掉的东西。
type Cleaned struct {
	Containers        []ContainerResult  `json:"containers"`
	Services          []string           `json:"services"`
	Routes            int                `json:"routes"`
	Templates         int                `json:"templates"`
	NotificationItems []NotificationItem `json:"notificationItems"`
	PipelineConfigs   int                `json:"pipelineConfigs"`
	Runs              int                `json:"runs"`
	DeployTargets     int                `json:"deployTargets"`
	RunLogs           int                `json:"runLogs"`
	Artifacts         int                `json:"artifacts"`
	MirrorRemoved     bool               `json:"mirrorRemoved"`
	GCRemoved         int                `json:"gcRemoved"`
	// AnonymousVolumesRequested 表示本次勾选了匿名卷清理(用于在没有任何匿名卷时也明确回报)。
	AnonymousVolumesRequested bool `json:"anonymousVolumesRequested"`
	// AnonymousVolumes 逐个列出定位到的匿名卷及删除结果(删除后用 docker volume ls 复核)。
	AnonymousVolumes []AnonymousVolumeResult `json:"anonymousVolumes"`
	// AnonymousVolumesCleaned 表示至少有一个匿名卷被确认删除(兼容旧字段)。
	AnonymousVolumesCleaned bool `json:"anonymousVolumesCleaned"`
}

// Skipped 是被跳过未清理的资源及原因。
type Skipped struct {
	Kind         string       `json:"kind"` // service | container
	ID           string       `json:"id"`
	Name         string       `json:"name"`
	Reason       string       `json:"reason"`
	ReferencedBy []ProjectRef `json:"referencedBy,omitempty"`
}

// Result 是一次完整清理的结果明细。
type Result struct {
	Cleaned  Cleaned   `json:"cleaned"`
	Skipped  []Skipped `json:"skipped"`
	Warnings []string  `json:"warnings"`
}

// snapshot 是删除前采集的只读快照(所有删除动作都基于它,删完平台数据也不怕丢定位信息)。
type snapshot struct {
	proj       *project.Project
	counts     Counts
	mirror     MirrorImpact
	services   []ServiceImpact   // 本项目绑定的全部服务(独占 + 共用)
	containers []ContainerImpact // 仅「独占服务」下可定位的容器
	warnings   []string
}

// Preview 返回删除该项目将影响到的资源清单(不做任何写操作)。
func (s *Service) Preview(ctx context.Context, projectID string) (*Preview, error) {
	snap, err := s.buildSnapshot(ctx, projectID)
	if err != nil {
		return nil, err
	}
	return &Preview{
		ProjectID:   snap.proj.ID,
		ProjectName: snap.proj.Name,
		Platform:    snap.counts,
		RepoMirror:  snap.mirror,
		Services:    snap.services,
		Containers:  snap.containers,
		Warnings:    snap.warnings,
	}, nil
}

// Execute 执行完整清理:按顺序先清远端容器 → 已注册服务 → 通知 → 平台数据,最后 best-effort
// 回收镜像与制品。任一「阻断级」步骤失败即返回错误且平台数据保持不变(容器步骤除外:
// 容器步骤失败时已删的容器不可回滚,但平台数据与服务行都不会被删,可重试)。
func (s *Service) Execute(ctx context.Context, projectID string, opt Options) (*Result, error) {
	if (opt.Containers && !opt.Services) || (opt.AnonymousVolumes && !opt.Containers) {
		return nil, ErrInvalidOptions
	}
	if strings.TrimSpace(projectID) == "" {
		return nil, project.ErrNotFound
	}

	snap, err := s.buildSnapshot(ctx, projectID)
	if err != nil {
		return nil, err
	}
	// 前置校验进行中运行:project.Delete 也会查,但必须赶在动远端容器之前(否则删了容器才发现删不了项目)。
	if err := s.ensureNoActiveRuns(ctx, projectID); err != nil {
		return nil, err
	}

	res := &Result{Skipped: []Skipped{}, Warnings: append([]string{}, snap.warnings...)}
	res.Cleaned.PipelineConfigs = snap.counts.PipelineConfigs
	res.Cleaned.Runs = snap.counts.Runs
	res.Cleaned.DeployTargets = snap.counts.DeployTargets
	res.Cleaned.RunLogs = snap.counts.RunLogs
	res.Cleaned.Artifacts = snap.counts.Artifacts
	res.Cleaned.Containers = []ContainerResult{}
	res.Cleaned.Services = []string{}
	res.Cleaned.NotificationItems = []NotificationItem{}
	res.Cleaned.AnonymousVolumes = []AnonymousVolumeResult{}
	res.Cleaned.AnonymousVolumesRequested = opt.AnonymousVolumes

	// 1) 容器(仅独占服务的实例;必须先于服务删除 —— 删服务会连带删掉实例行)。
	if opt.Containers {
		removed, volumes, skipped, warnings, cerr := s.removeContainers(ctx, snap, opt.AnonymousVolumes)
		res.Cleaned.Containers = removed
		res.Cleaned.AnonymousVolumes = volumes
		res.Skipped = append(res.Skipped, skipped...)
		res.Warnings = append(res.Warnings, warnings...)
		if cerr != nil {
			return nil, fmt.Errorf("%w: %v", ErrContainerCleanupFailed, cerr)
		}
		for _, v := range volumes {
			if v.Removed {
				res.Cleaned.AnonymousVolumesCleaned = true
				break
			}
		}
	}

	// 2) 已注册服务(仅独占);被其它项目引用的跳过并在结果中说明。
	if opt.Services {
		for _, svc := range snap.services {
			if !svc.Exclusive {
				res.Skipped = append(res.Skipped, Skipped{
					Kind: "service", ID: svc.ID, Name: svc.FQDN,
					Reason: "referenced_by_other_projects", ReferencedBy: svc.ReferencedBy,
				})
				continue
			}
			if derr := s.deps.Registry.DeleteService(ctx, svc.ID); derr != nil {
				// 行已删 → 失败只可能出在网关收敛(apply):记 warning 继续(下次 apply 自愈);
				// 行仍在 → 阻断(避免留下半清理状态)。
				still, lerr := s.serviceExists(ctx, svc.ID)
				if lerr != nil || still {
					return nil, fmt.Errorf("projectpurge: delete service %s: %w", svc.FQDN, derr)
				}
				res.Warnings = append(res.Warnings,
					fmt.Sprintf("服务 %s 已删除,但网关配置收敛失败(下次收敛自愈):%v", svc.FQDN, derr))
			}
			res.Cleaned.Services = append(res.Cleaned.Services, svc.FQDN)
		}
	}

	// 3) 项目级通知路由与模板(无外键,不删会留孤儿;全局行 project_id IS NULL 绝不动)。
	if opt.Notifications {
		routes, templates, items, nerr := s.deleteProjectNotifications(ctx, projectID)
		if nerr != nil {
			return nil, nerr
		}
		res.Cleaned.Routes = routes
		res.Cleaned.Templates = templates
		res.Cleaned.NotificationItems = items
	}

	// 4) 平台数据(项目行 + 级联;含 run_logs / deploy_targets 显式清理)。
	if derr := s.deps.Projects.Delete(ctx, projectID); derr != nil {
		return nil, derr
	}

	// 5) best-effort:本地 git 镜像 + 制品孤儿回收。
	if opt.RepoMirror && s.deps.Mirror != nil {
		s.deps.Mirror(context.WithoutCancel(ctx), snap.proj.RepoURL)
		// 共用同一 repo_url 时 cleaner 实际不会删镜像,结果如实回报(预览已提示不会删除)。
		res.Cleaned.MirrorRemoved = !snap.mirror.Shared
	}
	if opt.Artifacts && s.deps.GC != nil {
		n, gerr := s.deps.GC(context.WithoutCancel(ctx))
		if gerr != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("制品孤儿回收失败(定时任务会兜底):%v", gerr))
		}
		res.Cleaned.GCRemoved = n
	}

	return res, nil
}

// buildSnapshot 采集删除所需的全部只读信息。
func (s *Service) buildSnapshot(ctx context.Context, projectID string) (*snapshot, error) {
	proj, err := s.deps.Projects.Get(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if proj == nil {
		return nil, project.ErrNotFound
	}
	snap := &snapshot{proj: proj, warnings: []string{}}

	if err := s.loadCounts(ctx, projectID, proj.RepoURL, snap); err != nil {
		return nil, err
	}
	if err := s.loadServices(ctx, projectID, snap); err != nil {
		return nil, err
	}
	// 有部署历史却一个可定位容器都没有 → 提示用户目标机上可能仍有需手工清理的容器。
	if snap.counts.DeployTargets > 0 && len(snap.containers) == 0 {
		snap.warnings = append(snap.warnings,
			"该项目有部署历史,但没有绑定服务注册的容器实例:未绑定服务注册的部署容器无法定位,需在目标机手工清理")
	}
	return snap, nil
}

// loadCounts 统计必清的平台数据规模 + 本地镜像是否与其它项目共用。
func (s *Service) loadCounts(ctx context.Context, projectID, repoURL string, snap *snapshot) error {
	db := s.deps.DB
	runScoped := `SELECT COUNT(1) FROM %s WHERE run_id IN (SELECT id FROM pipeline_runs WHERE project_id = ?)`
	for _, item := range []struct {
		sql  string
		dest *int
	}{
		{`SELECT COUNT(1) FROM pipeline_configs WHERE project_id = ?`, &snap.counts.PipelineConfigs},
		{`SELECT COUNT(1) FROM pipeline_runs WHERE project_id = ?`, &snap.counts.Runs},
		{fmt.Sprintf(runScoped, "deploy_targets"), &snap.counts.DeployTargets},
		{fmt.Sprintf(runScoped, "run_logs"), &snap.counts.RunLogs},
		{fmt.Sprintf(runScoped, "run_artifacts"), &snap.counts.Artifacts},
		{`SELECT COUNT(1) FROM notification_routes WHERE project_id = ?`, &snap.counts.Routes},
		{`SELECT COUNT(1) FROM notification_templates WHERE project_id = ?`, &snap.counts.Templates},
	} {
		if err := db.QueryRowContext(ctx, item.sql, projectID).Scan(item.dest); err != nil {
			return fmt.Errorf("projectpurge: count platform data: %w", err)
		}
	}

	if strings.TrimSpace(repoURL) == "" {
		return nil
	}
	rows, err := db.QueryContext(ctx, `SELECT id, name FROM projects WHERE repo_url = ? AND id <> ?`, repoURL, projectID)
	if err != nil {
		return fmt.Errorf("projectpurge: list mirror sharers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var ref ProjectRef
		if serr := rows.Scan(&ref.ID, &ref.Name); serr != nil {
			return fmt.Errorf("projectpurge: scan mirror sharer: %w", serr)
		}
		snap.mirror.Shared = true
		snap.mirror.SharedWith = append(snap.mirror.SharedWith, ref)
	}
	return rows.Err()
}

// loadServices 解析本项目绑定的服务、判定独占/共用,并据此列出可定位的目标机容器。
func (s *Service) loadServices(ctx context.Context, projectID string, snap *snapshot) error {
	if s.deps.Registry == nil || s.deps.Pipelines == nil {
		return nil
	}
	all, err := s.deps.Registry.ListServices(ctx)
	if err != nil {
		return fmt.Errorf("projectpurge: list services: %w", err)
	}
	refs, err := s.deps.Pipelines.RegServiceRefs(ctx, projectID)
	if err != nil {
		return fmt.Errorf("projectpurge: load project reg refs: %w", err)
	}
	byProject, err := s.deps.Pipelines.RegServiceRefsByProject(ctx)
	if err != nil {
		return fmt.Errorf("projectpurge: load all reg refs: %w", err)
	}

	// 其它项目解析出的服务 id → 引用它的项目(用于共用判定与结果说明)。
	names, err := s.projectNames(ctx)
	if err != nil {
		return err
	}
	otherRefs := map[string][]ProjectRef{}
	for otherID, refsOfOther := range byProject {
		if otherID == projectID {
			continue
		}
		for _, id := range resolveServiceIDs(refsOfOther, all) {
			otherRefs[id] = append(otherRefs[id], ProjectRef{ID: otherID, Name: names[otherID]})
		}
	}

	for _, id := range resolveServiceIDs(refs, all) {
		svc := findService(all, id)
		if svc == nil {
			continue
		}
		impact := ServiceImpact{
			ID:           svc.ID,
			Name:         svc.Name,
			FQDN:         svc.FQDN(svc.BaseDomain),
			ReferencedBy: otherRefs[svc.ID],
		}
		impact.Exclusive = len(impact.ReferencedBy) == 0

		instances, ierr := s.deps.Registry.ListInstances(ctx, svc.ID)
		if ierr != nil {
			return fmt.Errorf("projectpurge: list instances of %s: %w", impact.FQDN, ierr)
		}
		impact.InstanceCount = len(instances)
		for _, inst := range instances {
			if inst.Container == "" {
				snap.warnings = append(snap.warnings,
					fmt.Sprintf("服务 %s 在服务器 %s 上是非容器实例(进程),不在容器清理范围", impact.FQDN, inst.ServerID))
				continue
			}
			if inst.ServerID == "" {
				snap.warnings = append(snap.warnings,
					fmt.Sprintf("服务 %s 的容器实例 %s 缺少服务器归属(历史遗留行),无法定位目标机,需手工清理", impact.FQDN, inst.Container))
				continue
			}
			impact.ContainerCount++
			// 只清独占服务的容器:共用服务的容器可能承载其它项目的流量。
			if !impact.Exclusive {
				continue
			}
			snap.containers = append(snap.containers, ContainerImpact{
				ServerID:    inst.ServerID,
				ServerName:  s.serverName(ctx, inst.ServerID),
				Container:   inst.Container,
				ServiceID:   svc.ID,
				ServiceName: impact.FQDN,
			})
		}
		snap.services = append(snap.services, impact)
	}
	return nil
}

// containerCleanupPlan 是删除前采集好的单容器清理计划(先完整定位,再统一执行删除)。
type containerCleanupPlan struct {
	target     ContainerImpact
	serverName string
	// exists 是阶段一确认的「目标机上是否仍存在」;阶段二不再重复探测,直接据此决定是否发删除命令。
	exists  bool
	volumes []string // 仅匿名卷;removeAnonymousVolumes=false 时为空
}

// anonymousVolumeRef 是待复核的匿名卷引用(容器删除后按服务器批量核对是否真的消失)。
type anonymousVolumeRef struct {
	ServerID   string
	ServerName string
	Container  string
	Volume     string
}

// removeContainers 删除目标机容器;返回 (容器结果, 匿名卷结果, 跳过项, 警告, 失败摘要)。
// 幂等:目标机上已不存在的容器视为已清理。任一失败即返回错误(调用方中止后续删除)。
// 全部只读探测(存在性 / docker inspect / docker volume inspect)都发生在任何删除之前:任一探测失败
// 时目标机毫发无损。勾选匿名卷清理时:先对全部容器采集匿名卷名,
// 再开始删除,最后用 docker volume ls 复核每个卷是否真的消失 —— 回执里逐个列出卷名与结果。
func (s *Service) removeContainers(ctx context.Context, snap *snapshot, removeAnonymousVolumes bool) ([]ContainerResult, []AnonymousVolumeResult, []Skipped, []string, error) {
	if s.deps.Targets == nil {
		return nil, nil, nil, nil, fmt.Errorf("目标服务器服务未装配,无法清理容器")
	}
	plans := make([]containerCleanupPlan, 0, len(snap.containers))
	skipped := []Skipped{}
	warnings := []string{}
	var failures []string

	// 阶段一:定位 + 采集匿名卷名(只读)。任何定位失败都在删除前返回,避免边删边丢定位信息。
	for _, c := range snap.containers {
		if !containerNameRe.MatchString(c.Container) || len(c.Container) > 128 {
			skipped = append(skipped, Skipped{
				Kind: "container", ID: c.ServerID, Name: c.Container, Reason: "invalid_container_name",
			})
			continue
		}
		srv, gerr := s.deps.Targets.Get(ctx, c.ServerID)
		if errors.Is(gerr, target.ErrNotFound) || (gerr == nil && srv == nil) {
			// 目标机已注销:无从清理,记跳过(不阻断)。
			skipped = append(skipped, Skipped{
				Kind: "container", ID: c.ServerID, Name: c.Container, Reason: "server_not_found",
			})
			continue
		}
		if gerr != nil {
			// 其它错误(如 DB 瞬时故障)绝不能当「已注销」跳过:一旦随后删掉实例/服务行,
			// 容器就再也无法定位。按失败阻断整次删除。
			failures = append(failures, fmt.Sprintf("%s@%s: %v", c.Container, c.ServerID, gerr))
			continue
		}
		name := srv.Name
		if name == "" {
			name = c.ServerID
		}
		// 存在性探测放在阶段一:后续的只读探测与删除都以它为准,探测失败时还没有任何容器被删。
		exists, eerr := s.containerExists(ctx, c.ServerID, c.Container)
		if eerr != nil {
			failures = append(failures, fmt.Sprintf("%s@%s: %v", c.Container, name, eerr))
			continue
		}
		var volumes []string
		if removeAnonymousVolumes {
			if exists {
				// 容器仍在才能 inspect 出匿名卷;此时 inspect 失败会阻断整次删除,不会留下「删了却没记录」。
				vols, verr := s.anonymousVolumesOf(ctx, c.ServerID, c.Container)
				if verr != nil {
					failures = append(failures, fmt.Sprintf("%s@%s: 读取匿名卷失败: %v", c.Container, name, verr))
					continue
				}
				volumes = vols
			} else {
				// 容器已不存在:其匿名卷可能仍悬空,但已无法定位;如实告警,交给人工确认。
				warnings = append(warnings,
					fmt.Sprintf("容器 %s 在目标机 %s 上已不存在,无法定位并清理其匿名卷,需手工确认", c.Container, name))
			}
		}
		plans = append(plans, containerCleanupPlan{target: c, serverName: name, exists: exists, volumes: volumes})
	}
	if len(failures) > 0 {
		return nil, nil, skipped, nil, errors.New(strings.Join(failures, "; "))
	}

	// 阶段二:删除容器(勾选匿名卷清理时带 -v)。阶段一确认不存在的不再发命令,直接记为幂等通过。
	out := make([]ContainerResult, 0, len(plans))
	for _, p := range plans {
		if !p.exists {
			out = append(out, ContainerResult{
				ServerID: p.target.ServerID, ServerName: p.serverName,
				Container: p.target.Container, Removed: false,
			})
			continue
		}
		rmErr := s.removeExistingContainer(ctx, p.target.ServerID, p.target.Container, removeAnonymousVolumes)
		if rmErr != nil {
			// 阶段一之后容器恰好消失(如 --rm 容器退出、外部删除)时 rm 会报 No such container:
			// 复核一次,确认已不存在即幂等通过并如实告警;仍存在或无法确认则按失败阻断整次删除。
			still, cerr := s.containerExists(ctx, p.target.ServerID, p.target.Container)
			if cerr != nil || still {
				failures = append(failures, fmt.Sprintf("%s@%s: %v", p.target.Container, p.serverName, rmErr))
				continue
			}
			warnings = append(warnings,
				fmt.Sprintf("容器 %s 已不在目标机 %s 上(删除命令返回:%v)", p.target.Container, p.serverName, rmErr))
		}
		out = append(out, ContainerResult{
			ServerID: p.target.ServerID, ServerName: p.serverName,
			Container: p.target.Container, Removed: rmErr == nil,
		})
	}
	if len(failures) > 0 {
		return out, nil, skipped, nil, errors.New(strings.Join(failures, "; "))
	}

	// 阶段三:复核匿名卷是否真的消失(docker rm -v 对仍被其它容器占用的卷不会强删)。
	volumeResults := []AnonymousVolumeResult{}
	if removeAnonymousVolumes {
		refs := make([]anonymousVolumeRef, 0, len(plans))
		for _, p := range plans {
			for _, vol := range p.volumes {
				refs = append(refs, anonymousVolumeRef{
					ServerID: p.target.ServerID, ServerName: p.serverName,
					Container: p.target.Container, Volume: vol,
				})
			}
		}
		var verifyWarnings []string
		volumeResults, verifyWarnings = s.verifyAnonymousVolumes(ctx, refs)
		warnings = append(warnings, verifyWarnings...)
	}
	return out, volumeResults, skipped, warnings, nil
}

// dockerMount 是 docker inspect --format {{json .Mounts}} 的单条挂载(只取判定所需字段)。
type dockerMount struct {
	Type string `json:"Type"`
	Name string `json:"Name"`
}

// anonymousVolumesOf 返回某容器当前挂载的匿名卷名(空 = 没有匿名卷)。
//
// Mounts 中 Type=volume 的卷,满足其一即视为匿名卷:
//   - 卷名是 Docker 自动生成的 64 位十六进制 ID;或
//   - docker volume inspect 显示带 com.docker.volume.anonymous 标签(Engine 23.0+ 创建时写入)。
//
// docker rm -v 的真实判据是「挂载时未指定源」,标签只是它的可观测代理,且 23.0 之前创建的匿名卷
// 没有标签 —— 只认标签会漏报:卷被 rm -v 实际删除,回执却写「未发现匿名卷」。
// 误判方向是安全的:用户手工起的 64 位十六进制卷名会被列出,但 rm -v 不会删它,复核后如实标为未删除。
// 显式命名卷(非该形态且无标签)与宿主目录绑定都不会入选。
func (s *Service) anonymousVolumesOf(ctx context.Context, serverID, container string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, containerExecTimeout)
	defer cancel()
	out, err := s.exec(ctx, serverID, []string{"docker", "inspect", "--format", "{{json .Mounts}}", container})
	if err != nil {
		return nil, err
	}
	var mounts []dockerMount
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &mounts); err != nil {
		return nil, fmt.Errorf("解析容器挂载失败: %v", err)
	}
	names := []string{}
	seen := map[string]bool{}
	for _, m := range mounts {
		if m.Type != "volume" || m.Name == "" || seen[m.Name] {
			continue
		}
		if !volumeNameRe.MatchString(m.Name) {
			return nil, fmt.Errorf("匿名卷名不合法")
		}
		seen[m.Name] = true
		names = append(names, m.Name)
	}
	if len(names) == 0 {
		return nil, nil
	}

	anonymous := []string{}
	named := []string{} // 不是自动生成 ID 形态的卷,再查标签确认
	for _, name := range names {
		if anonymousVolumeIDRe.MatchString(name) {
			anonymous = append(anonymous, name)
			continue
		}
		named = append(named, name)
	}
	if len(named) == 0 {
		return anonymous, nil
	}

	// 多个卷一次 inspect;--format 每个对象输出一行 JSON,顺序与参数一致。
	args := []string{"docker", "volume", "inspect", "--format", "{{json .Labels}}"}
	args = append(args, named...)
	labelsOut, err := s.exec(ctx, serverID, args)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(labelsOut), "\n")
	if len(lines) != len(named) {
		return nil, fmt.Errorf("docker volume inspect 返回 %d 行,期望 %d 行", len(lines), len(named))
	}
	for i, line := range lines {
		var labels map[string]string
		if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &labels); err != nil {
			return nil, fmt.Errorf("解析卷标签失败: %v", err)
		}
		if _, ok := labels[anonymousVolumeLabel]; ok {
			anonymous = append(anonymous, named[i])
		}
	}
	return anonymous, nil
}

// verifyAnonymousVolumes 按目标机批量复核匿名卷是否已删除;返回逐卷结果与告警。
// 复核失败不阻断项目删除(容器已删除,无法重来),但每个卷按 Removed=false 如实回报并附告警。
func (s *Service) verifyAnonymousVolumes(ctx context.Context, refs []anonymousVolumeRef) ([]AnonymousVolumeResult, []string) {
	out := make([]AnonymousVolumeResult, 0, len(refs))
	warnings := []string{}
	if len(refs) == 0 {
		return out, warnings
	}
	byServer := map[string][]anonymousVolumeRef{}
	serverOrder := []string{}
	for _, r := range refs {
		if _, ok := byServer[r.ServerID]; !ok {
			serverOrder = append(serverOrder, r.ServerID)
		}
		byServer[r.ServerID] = append(byServer[r.ServerID], r)
	}
	for _, serverID := range serverOrder {
		list := byServer[serverID]
		names := make([]string, 0, len(list))
		for _, r := range list {
			names = append(names, r.Volume)
		}
		existing, err := s.existingVolumes(ctx, serverID, names)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("目标机 %s 上的匿名卷删除结果无法确认:%v", list[0].ServerName, err))
			for _, r := range list {
				out = append(out, AnonymousVolumeResult{
					ServerID: r.ServerID, ServerName: r.ServerName, Container: r.Container,
					Volume: r.Volume, Removed: false,
				})
			}
			continue
		}
		for _, r := range list {
			out = append(out, AnonymousVolumeResult{
				ServerID: r.ServerID, ServerName: r.ServerName, Container: r.Container,
				Volume: r.Volume, Removed: !existing[r.Volume],
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ServerID != out[j].ServerID {
			return out[i].ServerID < out[j].ServerID
		}
		if out[i].Container != out[j].Container {
			return out[i].Container < out[j].Container
		}
		return out[i].Volume < out[j].Volume
	})
	return out, warnings
}

// existingVolumes 用 docker volume ls 按名字精确过滤,返回仍存在的卷名集合。
func (s *Service) existingVolumes(ctx context.Context, serverID string, names []string) (map[string]bool, error) {
	existing := map[string]bool{}
	if len(names) == 0 {
		return existing, nil
	}
	ctx, cancel := context.WithTimeout(ctx, containerExecTimeout)
	defer cancel()
	quoted := make([]string, 0, len(names))
	for _, n := range names {
		if !volumeNameRe.MatchString(n) {
			return nil, fmt.Errorf("匿名卷名不合法")
		}
		quoted = append(quoted, regexp.QuoteMeta(n))
	}
	filter := "name=^(?:" + strings.Join(quoted, "|") + ")$"
	out, err := s.exec(ctx, serverID, []string{"docker", "volume", "ls", "-q", "--filter", filter})
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(out, "\n") {
		if name := strings.TrimSpace(line); name != "" {
			existing[name] = true
		}
	}
	return existing, nil
}

// containerExists 按精确容器名判断目标机上是否存在(container id 非空即存在)。
// docker 的 name filter 是正则匹配:容器名里的 "." 等元字符必须转义,否则形近容器
// (appXv1 vs app.v1)会让 ps 误判存在,rm 精确名又报 No such container,破坏幂等。
func (s *Service) containerExists(ctx context.Context, serverID, container string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, containerExecTimeout)
	defer cancel()
	ids, err := s.exec(ctx, serverID, []string{"docker", "ps", "-aq", "--filter", "name=^" + regexp.QuoteMeta(container) + "$"})
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(ids) != "", nil
}

// removeExistingContainer 删除一个阶段一确认仍存在的容器(调用方负责幂等:已不存在的不传进来)。
// 命令一律 array 化经 target.Exec(不拼 shell);容器名已过白名单。
// removeAnonymousVolumes=true 时带 -v:只清理容器关联的匿名卷,具名卷与宿主目录绑定不会被删。
func (s *Service) removeExistingContainer(ctx context.Context, serverID, container string, removeAnonymousVolumes bool) error {
	ctx, cancel := context.WithTimeout(ctx, containerExecTimeout)
	defer cancel()
	rmCmd := []string{"docker", "rm", "-f"}
	if removeAnonymousVolumes {
		rmCmd = append(rmCmd, "-v")
	}
	rmCmd = append(rmCmd, container)
	_, err := s.exec(ctx, serverID, rmCmd)
	return err
}

// exec 执行一条 array 化命令;非零退出码视为失败(摘要取 stderr,截断防撑爆响应)。
func (s *Service) exec(ctx context.Context, serverID string, cmd []string) (string, error) {
	res, err := s.deps.Targets.Exec(ctx, serverID, cmd)
	if err != nil {
		return "", err
	}
	if res == nil {
		return "", fmt.Errorf("目标机无响应")
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = "命令以非零状态退出"
		}
		if len(msg) > 512 {
			msg = strings.ToValidUTF8(msg[:512], "") // 截断可能切断多字节字符,清洗尾部
		}
		return "", fmt.Errorf("%s", msg)
	}
	return res.Stdout, nil
}

// ensureNoActiveRuns 前置校验:有 queued/running 运行则拒绝(与 project.Delete 同语义)。
func (s *Service) ensureNoActiveRuns(ctx context.Context, projectID string) error {
	var active int
	if err := s.deps.DB.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM pipeline_runs WHERE project_id = ? AND status IN ('queued','running')`,
		projectID,
	).Scan(&active); err != nil {
		return fmt.Errorf("projectpurge: check active runs: %w", err)
	}
	if active > 0 {
		return project.ErrProjectHasActiveRuns
	}
	return nil
}

// deleteProjectNotifications 删除项目级通知路由与模板;返回各自删除行数与逐条回执明细。
// projectID 为空直接报错 —— 绝不允许退化成「删全部」(全局行 project_id IS NULL 必须保留)。
func (s *Service) deleteProjectNotifications(ctx context.Context, projectID string) (int, int, []NotificationItem, error) {
	if strings.TrimSpace(projectID) == "" {
		return 0, 0, nil, fmt.Errorf("projectpurge: empty project id")
	}
	items, err := s.listProjectNotifications(ctx, projectID)
	if err != nil {
		return 0, 0, nil, err
	}
	routes, err := s.deps.DB.ExecContext(ctx, `DELETE FROM notification_routes WHERE project_id = ?`, projectID)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("projectpurge: delete notification routes: %w", err)
	}
	templates, err := s.deps.DB.ExecContext(ctx, `DELETE FROM notification_templates WHERE project_id = ?`, projectID)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("projectpurge: delete notification templates: %w", err)
	}
	rn, _ := routes.RowsAffected()
	tn, _ := templates.RowsAffected()
	return int(rn), int(tn), items, nil
}

// listProjectNotifications 采集将被删除的项目级通知配置(回执明细)。
// 只取 ID / 事件 / 渠道 ID 与渠道名,不读取模板正文(避免正文进入日志或审计)。
func (s *Service) listProjectNotifications(ctx context.Context, projectID string) ([]NotificationItem, error) {
	items := []NotificationItem{}
	for _, q := range []struct {
		kind string
		sql  string
	}{
		{
			kind: "route",
			sql: `SELECT r.id, r.event, COALESCE(r.channel_id, ''), COALESCE(c.name, '')
			      FROM notification_routes r
			      LEFT JOIN notification_channels c ON c.id = r.channel_id
			      WHERE r.project_id = ? ORDER BY r.created_at, r.id`,
		},
		{
			kind: "template",
			sql: `SELECT t.id, t.event, COALESCE(t.channel_id, ''), COALESCE(c.name, '')
			      FROM notification_templates t
			      LEFT JOIN notification_channels c ON c.id = t.channel_id
			      WHERE t.project_id = ? ORDER BY t.created_at, t.id`,
		},
	} {
		rows, err := s.deps.DB.QueryContext(ctx, q.sql, projectID)
		if err != nil {
			return nil, fmt.Errorf("projectpurge: list project notifications: %w", err)
		}
		for rows.Next() {
			var it NotificationItem
			it.Kind = q.kind
			if serr := rows.Scan(&it.ID, &it.Event, &it.ChannelID, &it.ChannelName); serr != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("projectpurge: scan project notification: %w", serr)
			}
			items = append(items, it)
		}
		if rerr := rows.Err(); rerr != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("projectpurge: iterate project notifications: %w", rerr)
		}
		if cerr := rows.Close(); cerr != nil {
			return nil, fmt.Errorf("projectpurge: close project notifications: %w", cerr)
		}
	}
	return items, nil
}

// serviceExists 报告某服务是否仍在注册表里(用于区分「行删失败」与「仅网关收敛失败」)。
func (s *Service) serviceExists(ctx context.Context, id string) (bool, error) {
	all, err := s.deps.Registry.ListServices(ctx)
	if err != nil {
		return false, err
	}
	return findService(all, id) != nil, nil
}

// serverName 取目标机展示名(取不到时回落 id;仅展示用,不参与任何命令)。
func (s *Service) serverName(ctx context.Context, serverID string) string {
	if s.deps.Targets == nil {
		return serverID
	}
	srv, err := s.deps.Targets.Get(ctx, serverID)
	if err != nil || srv == nil || srv.Name == "" {
		return serverID
	}
	return srv.Name
}

// projectNames 返回全部项目 id → 名称(共用判定结果里展示引用方项目名)。
func (s *Service) projectNames(ctx context.Context) (map[string]string, error) {
	rows, err := s.deps.DB.QueryContext(ctx, `SELECT id, name FROM projects`)
	if err != nil {
		return nil, fmt.Errorf("projectpurge: list projects: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var id, name string
		if serr := rows.Scan(&id, &name); serr != nil {
			return nil, fmt.Errorf("projectpurge: scan project: %w", serr)
		}
		out[id] = name
	}
	return out, rows.Err()
}

// resolveServiceIDs 把引用列表解析成服务 ID(去重、保持顺序):先按 ID 精确匹配,再按服务名兜底
// (legacy gatewayService 按名绑定);悬空引用(服务已删除)静默跳过。语义同 httpapi.matchProjectServiceRegs。
func resolveServiceIDs(refs []string, all []servicereg.ServiceWithDomain) []string {
	out := make([]string, 0, len(refs))
	seen := map[string]struct{}{}
	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			continue
		}
		hit := findService(all, ref)
		if hit == nil {
			for i := range all {
				if all[i].Name == ref {
					hit = &all[i]
					break
				}
			}
		}
		if hit == nil {
			continue
		}
		if _, dup := seen[hit.ID]; dup {
			continue
		}
		seen[hit.ID] = struct{}{}
		out = append(out, hit.ID)
	}
	return out
}

// findService 按 ID 精确查服务;无 → nil。
func findService(all []servicereg.ServiceWithDomain, id string) *servicereg.ServiceWithDomain {
	for i := range all {
		if all[i].ID == id {
			return &all[i]
		}
	}
	return nil
}
