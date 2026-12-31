package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/huangchengsir/pipewright/internal/audit"
	"github.com/huangchengsir/pipewright/internal/identity"
	"github.com/huangchengsir/pipewright/internal/project"
	"github.com/huangchengsir/pipewright/internal/projectpurge"
	"github.com/huangchengsir/pipewright/internal/run"
	"github.com/huangchengsir/pipewright/internal/servicereg"
)

// projectServiceRegDTO 是项目卡片展示用的服务注册条目(仅展示子集;无上游/证书等敏感字段)。
// http 服务的访问地址 = fqdn;tcp 服务经网关监听端口(tcpListenPort)访问。
type projectServiceRegDTO struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	FQDN          string `json:"fqdn"`
	Protocol      string `json:"protocol"`
	TCPListenPort int    `json:"tcpListenPort"`
}

// projectRegRefReader 读取项目流水线绑定的服务注册引用(窄接口:只取 pipeline.Service 的
// 只读一面,便于测试替身;实现不触发惰性默认生成、无写库副作用)。
type projectRegRefReader interface {
	RegServiceRefs(ctx context.Context, projectID string) ([]string, error)
}

// serviceRegLister 全量列出注册服务(窄接口:servicereg.Service 的只读一面)。
type serviceRegLister interface {
	ListServices(ctx context.Context) ([]servicereg.ServiceWithDomain, error)
}

// projectLastRunReader 批量读取项目最近一次运行摘要(窄接口:run.Service 的只读一面)。
type projectLastRunReader interface {
	LatestByProject(ctx context.Context, projectIDs []string) (map[string]run.LatestRun, error)
}

// projectDTO 是项目对外响应体(冻结契约;camelCase;无明文/无密文)。
// lastRunStatus/lastRunAt 按最近一次运行实时回填(无运行 → null);状态词表与 /api/runs
// 一致(queued/running/waiting_approval/success/failed/rejected/partial_failed/rolled_back)。
// serviceRegs 为项目已绑定的「服务注册」条目(卡片展示子集),按流水线部署节点 job.config
// 的 regServiceId(legacy gatewayService 按服务名兜底)实时解析;无绑定/无流水线 → []。
// hasNewCommits/lastRunBranch 为卡片「有新提交」徽标数据:HEAD 探测异步进行(见 project_heads.go),
// 请求路径零网络 I/O;未知 → null,绝不阻断列表。
type projectDTO struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	RepoURL        string `json:"repoUrl"`
	DefaultBranch  string `json:"defaultBranch"`
	CredentialID   string `json:"credentialId"`
	CredentialName string `json:"credentialName"`
	PacEnabled     bool   `json:"pacEnabled"`
	// PacFile 是「流水线即代码」文件路径(空 = 默认 .pipewright.yml)。
	PacFile         string  `json:"pacFile"`
	PRStatusEnabled bool    `json:"prStatusEnabled"`
	LastRunStatus   *string `json:"lastRunStatus"`
	LastRunAt       *string `json:"lastRunAt"`
	// LastRunBranch 是最近一次运行的触发分支(无运行/分支空 → null)。
	LastRunBranch *string `json:"lastRunBranch"`
	// HasNewCommits:运行分支 HEAD 是否与上次运行的 commit 不同(含 force-push/reset)。
	// true=已变化;false=一致;null=未知(无运行/pushed 源/探测未完成或失败/代码管理区未启用)。
	HasNewCommits *bool                  `json:"hasNewCommits"`
	ServiceRegs   []projectServiceRegDTO `json:"serviceRegs"`
	CreatedAt     string                 `json:"createdAt"`
	UpdatedAt     string                 `json:"updatedAt"`
}

// toProjectDTO 把领域 Project 转为契约 DTO(serviceRegs 默认空集合;
// 列表/更新响应用 withServiceRegs 覆盖为实时解析结果)。
func toProjectDTO(p *project.Project) projectDTO {
	return projectDTO{
		ID:              p.ID,
		Name:            p.Name,
		RepoURL:         p.RepoURL,
		DefaultBranch:   p.DefaultBranch,
		CredentialID:    p.CredentialID,
		CredentialName:  p.CredentialName,
		PacEnabled:      p.PacEnabled,
		PacFile:         p.PacFile,
		PRStatusEnabled: p.PRStatusEnabled,
		ServiceRegs:     []projectServiceRegDTO{}, // 默认空;由调用方按绑定实时覆盖
		CreatedAt:       p.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:       p.UpdatedAt.UTC().Format(time.RFC3339),
	}
}

// withLastRun 把最近一次运行的摘要写入 DTO(空摘要 → nil,JSON 输出 null)。
func withLastRun(dto projectDTO, lr run.LatestRun) projectDTO {
	if lr.Status != "" {
		dto.LastRunStatus = &lr.Status
		at := lr.CreatedAt.UTC().Format(time.RFC3339)
		dto.LastRunAt = &at
		if lr.Branch != "" {
			dto.LastRunBranch = &lr.Branch
		}
	}
	return dto
}

// withServiceRegs 把实时解析的服务注册展示子集写入 DTO(nil → 空集合,JSON 恒为 [])。
func withServiceRegs(dto projectDTO, regs []projectServiceRegDTO) projectDTO {
	if regs == nil {
		regs = []projectServiceRegDTO{}
	}
	dto.ServiceRegs = regs
	return dto
}

// resolveProjectsServiceRegs 为一批项目解析卡片展示用的服务注册条目:全量服务列表只取一次
// (避免 N+1 全表查询),逐项目读取流水线绑定引用(至多一次单行查询)。服务注册属于卡片附加
// 展示:任一环节读取失败都降级为空集合,不阻断项目列表。
func resolveProjectsServiceRegs(
	ctx context.Context, pipe projectRegRefReader, sr serviceRegLister, projectIDs []string,
) map[string][]projectServiceRegDTO {
	out := make(map[string][]projectServiceRegDTO, len(projectIDs))
	var all []servicereg.ServiceWithDomain
	if sr != nil {
		if list, err := sr.ListServices(ctx); err == nil {
			all = list
		}
	}
	for _, id := range projectIDs {
		out[id] = []projectServiceRegDTO{}
		if pipe == nil || len(all) == 0 {
			continue
		}
		refs, err := pipe.RegServiceRefs(ctx, id)
		if err != nil || len(refs) == 0 {
			continue
		}
		out[id] = matchProjectServiceRegs(refs, all)
	}
	return out
}

// resolveProjectServiceRegs 是单项目版本(更新响应复用,保持与列表同一解析语义)。
func resolveProjectServiceRegs(
	ctx context.Context, pipe projectRegRefReader, sr serviceRegLister, projectID string,
) []projectServiceRegDTO {
	return resolveProjectsServiceRegs(ctx, pipe, sr, []string{projectID})[projectID]
}

// resolveProjectsLastRun 批量解析各项目最近一次运行摘要(状态+时间)。与 serviceRegs 同语义:
// 附加展示,读取失败时降级为「无状态」(不阻断项目列表)。
func resolveProjectsLastRun(
	ctx context.Context, runs projectLastRunReader, projectIDs []string,
) map[string]run.LatestRun {
	out := make(map[string]run.LatestRun, len(projectIDs))
	if runs == nil {
		return out
	}
	if m, err := runs.LatestByProject(ctx, projectIDs); err == nil {
		out = m
	}
	return out
}

// matchProjectServiceRegs 把项目绑定的引用解析为展示条目:先按服务 ID 精确匹配,再按服务名
// 兜底(legacy gatewayService 键按名绑定);悬空引用(服务已删除)静默跳过。
func matchProjectServiceRegs(refs []string, all []servicereg.ServiceWithDomain) []projectServiceRegDTO {
	out := make([]projectServiceRegDTO, 0, len(refs))
	for _, ref := range refs {
		var hit *servicereg.ServiceWithDomain
		for i := range all {
			if all[i].ID == ref {
				hit = &all[i]
				break
			}
		}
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
		out = append(out, projectServiceRegDTO{
			ID:            hit.ID,
			Name:          hit.Name,
			FQDN:          hit.FQDN(hit.BaseDomain),
			Protocol:      hit.Protocol,
			TCPListenPort: hit.TCPListenPort,
		})
	}
	return out
}

// writeProjectError 把领域错误映射为契约错误码/状态码;绝不回显明文/凭据/栈。
func writeProjectError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, project.ErrVaultUnconfigured):
		writeError(w, http.StatusUnprocessableEntity, "vault_unconfigured", "保险库未配置 master key,无法校验仓库连通")
	case errors.Is(err, project.ErrInvalidCredential):
		writeError(w, http.StatusUnprocessableEntity, "credential_invalid",
			withErrDetail("凭据内容无法解析", err, project.ErrInvalidCredential))
	case errors.Is(err, project.ErrCredentialError):
		writeError(w, http.StatusUnprocessableEntity, "credential_error",
			withErrDetail("凭据被远端拒绝:请确认令牌/密码有效且账号有该仓库权限;SSH 方式需确认公钥已登记到代码托管平台(SSH 用户名以仓库地址 git@ 段为准)",
				err, project.ErrCredentialError))
	case errors.Is(err, project.ErrCredentialNotFound):
		writeError(w, http.StatusUnprocessableEntity, "credential_error", "引用的仓库凭据不存在")
	case errors.Is(err, project.ErrRepoUnreachable):
		writeError(w, http.StatusUnprocessableEntity, "repo_unreachable", "仓库地址不可达,请检查地址")
	case errors.Is(err, project.ErrNotFound):
		writeError(w, http.StatusNotFound, "project_not_found", "项目不存在")
	case errors.Is(err, project.ErrProjectHasActiveRuns):
		writeError(w, http.StatusConflict, "project_has_active_runs", "该项目有进行中的运行,无法删除")
	case errors.Is(err, projectpurge.ErrInvalidOptions):
		writeError(w, http.StatusBadRequest, "invalid_purge_options", "清理选项组合不合法:勾选「目标机上的容器」需同时勾选「已注册服务」(否则网关会指向已删除的端点);勾选「容器匿名卷」需同时勾选「目标机上的容器」")
	case errors.Is(err, projectpurge.ErrContainerCleanupFailed):
		// 容器清理失败即中止:平台数据与服务均未改动,可重试。摘要只含容器@机器名与目标机报错。
		writeError(w, http.StatusConflict, "purge_failed", "目标机容器清理失败,已中止删除(平台数据未改动):"+err.Error())
	case errors.Is(err, project.ErrEmptyName):
		writeError(w, http.StatusBadRequest, "invalid_project", "项目名称不能为空")
	case errors.Is(err, project.ErrEmptyRepoURL):
		writeError(w, http.StatusBadRequest, "invalid_project", "仓库地址不能为空")
	case errors.Is(err, project.ErrEmptyCredentialID):
		writeError(w, http.StatusBadRequest, "invalid_project", "请选择仓库凭据")
	case errors.Is(err, project.ErrInvalidPacFile):
		writeError(w, http.StatusUnprocessableEntity, "invalid_pac_file", err.Error())
	default:
		// 内部错误:不泄漏细节。
		writeError(w, http.StatusInternalServerError, "internal", "服务器内部错误")
	}
}

// atoiDefault 解析十进制整数;空串/非法值返回 def。
func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return n
}

// makeListProjectsHandler 返回 GET /api/projects handler。
// pipe/sr 用于给每张卡片附带「服务注册地址」展示子集(按流水线绑定实时解析);
// 任一为 nil(未装配)时 serviceRegs 输出 []。runs 用于回填「上次运行」状态
// (nil 时 lastRunStatus 输出 null)。heads 用于回填「有新提交」(异步探测,请求路径
// 零网络 I/O;nil/未装配时 hasNewCommits 输出 null)。
func makeListProjectsHandler(svc project.Service, id identity.Service, pipe projectRegRefReader, sr serviceRegLister, runs projectLastRunReader, heads *projectHeadsResolver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "项目服务未初始化")
			return
		}
		// 可选分页参数(默认第 1 页);响应保持冻结契约:仍是 projectDTO 数组。
		page := atoiDefault(r.URL.Query().Get("page"), 1)
		pageSize := atoiDefault(r.URL.Query().Get("pageSize"), project.DefaultPageSize)
		// 普通用户仅可见自己加入的项目;管理员可见全部。
		var res *project.ListResult
		var err error
		if isMemberSession(r) {
			var ids []string
			if id != nil {
				sess, _ := sessionFromContext(r.Context())
				ids, err = id.ListUserProjectIDs(r.Context(), sess.UserID)
				if err != nil {
					writeError(w, http.StatusInternalServerError, "internal", "服务器内部错误")
					return
				}
			}
			res, err = svc.ListPagedByIDs(r.Context(), ids, page, pageSize)
		} else {
			res, err = svc.ListPaged(r.Context(), page, pageSize)
		}
		if err != nil {
			writeProjectError(w, err)
			return
		}
		ids := make([]string, 0, len(res.Items))
		for i := range res.Items {
			ids = append(ids, res.Items[i].ID)
		}
		regsByProject := resolveProjectsServiceRegs(r.Context(), pipe, sr, ids)
		lastRunByProject := resolveProjectsLastRun(r.Context(), runs, ids)
		newCommitsByProject := heads.resolve(res.Items, lastRunByProject)
		out := make([]projectDTO, 0, len(res.Items))
		for i := range res.Items {
			dto := withServiceRegs(toProjectDTO(&res.Items[i]), regsByProject[res.Items[i].ID])
			dto = withLastRun(dto, lastRunByProject[res.Items[i].ID])
			dto.HasNewCommits = newCommitsByProject[res.Items[i].ID]
			out = append(out, dto)
		}
		// 分页元信息经响应头暴露(不破坏数组契约;前端可选读取)。
		w.Header().Set("X-Total-Count", strconv.Itoa(res.Total))
		w.Header().Set("X-Page", strconv.Itoa(res.Page))
		w.Header().Set("X-Page-Size", strconv.Itoa(res.PageSize))
		writeJSON(w, http.StatusOK, out)
	}
}

// makeCreateProjectHandler 返回 POST /api/projects handler。
// 创建成功后追加 project_create 审计(detail 仅项目元数据)。
func makeCreateProjectHandler(svc project.Service, aud audit.Recorder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "项目服务未初始化")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
		var req struct {
			Name          string `json:"name"`
			RepoURL       string `json:"repoUrl"`
			CredentialID  string `json:"credentialId"`
			DefaultBranch string `json:"defaultBranch"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "请求体格式错误")
			return
		}
		p, err := svc.Create(r.Context(), project.CreateInput{
			Name:          req.Name,
			RepoURL:       req.RepoURL,
			CredentialID:  req.CredentialID,
			DefaultBranch: req.DefaultBranch,
		})
		if err != nil {
			writeProjectError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor:      auditActor,
			Action:     audit.ActionProjectCreate,
			TargetType: audit.TargetProject,
			TargetID:   p.ID,
			Detail:     map[string]any{"name": p.Name, "repoUrl": p.RepoURL, "defaultBranch": p.DefaultBranch},
			IP:         clientIP(r),
		})
		writeJSON(w, http.StatusCreated, toProjectDTO(p))
	}
}

// makeUpdateProjectHandler 返回 PATCH /api/projects/{id} handler。
// 更新成功后追加 project_update 审计。pipe/sr 用于回填 serviceRegs(与列表同一解析语义;
// 前端以更新响应替换卡片,缺省会让卡片上的服务注册地址消失)。runs/heads 同理回填「上次运行」
// 状态与「有新提交」徽标。
func makeUpdateProjectHandler(svc project.Service, aud audit.Recorder, pipe projectRegRefReader, sr serviceRegLister, runs projectLastRunReader, heads *projectHeadsResolver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "项目服务未初始化")
			return
		}
		id := chi.URLParam(r, "id")
		r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
		var req struct {
			Name            *string `json:"name"`
			DefaultBranch   *string `json:"defaultBranch"`
			CredentialID    *string `json:"credentialId"`
			PacEnabled      *bool   `json:"pacEnabled"`
			PacFile         *string `json:"pacFile"`
			PRStatusEnabled *bool   `json:"prStatusEnabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "请求体格式错误")
			return
		}
		p, err := svc.Update(r.Context(), id, project.UpdateInput{
			Name:            req.Name,
			DefaultBranch:   req.DefaultBranch,
			CredentialID:    req.CredentialID,
			PacEnabled:      req.PacEnabled,
			PacFile:         req.PacFile,
			PRStatusEnabled: req.PRStatusEnabled,
		})
		if err != nil {
			writeProjectError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor:      auditActor,
			Action:     audit.ActionProjectUpdate,
			TargetType: audit.TargetProject,
			TargetID:   p.ID,
			Detail:     map[string]any{"name": p.Name, "repoUrl": p.RepoURL, "defaultBranch": p.DefaultBranch},
			IP:         clientIP(r),
		})
		lastRun := resolveProjectsLastRun(r.Context(), runs, []string{p.ID})[p.ID]
		dto := withServiceRegs(toProjectDTO(p), resolveProjectServiceRegs(r.Context(), pipe, sr, p.ID))
		dto = withLastRun(dto, lastRun)
		dto.HasNewCommits = heads.resolve([]project.Project{*p}, map[string]run.LatestRun{p.ID: lastRun})[p.ID]
		writeJSON(w, http.StatusOK, dto)
	}
}

// makeDeleteProjectHandler 返回 DELETE /api/projects/{id} handler。
//
// 请求体可选:{"purge":{"repoMirror":bool,"services":bool,"containers":bool,
// "anonymousVolumes":bool,"notifications":bool,"artifacts":bool},"receipt":bool}
// —— 逐项勾选「删除项目时的额外清理」,receipt=true 时即使没有额外清理项也返回 200 回执。
//   - 空体 / 无 purge 字段 / 全 false 且未带 receipt → 旧行为:仅删平台数据 + 回收仓库镜像,204 No Content。
//   - 有任一勾选项,或 receipt=true → 走 projectpurge 编排(容器 → 服务 → 通知 → 平台数据 → 镜像/制品),
//     200 + 完整清理回执(cleaned / skipped / warnings)。
//
// 审计:恒记 project_delete;走编排时追加 project_purge(detail 只含名称与计数)。
// purge 为 nil(未装配)时即使带 body 也退回旧行为。
func makeDeleteProjectHandler(
	svc project.Service,
	aud audit.Recorder,
	mirrorCleaner func(ctx context.Context, repoURL string),
	purge *projectpurge.Service,
) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "项目服务未初始化")
			return
		}
		id := chi.URLParam(r, "id")

		// 可选请求体(空体 = io.EOF,不算错误)。
		var req struct {
			Purge   *projectpurge.Options `json:"purge"`
			Receipt bool                  `json:"receipt"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
		if derr := json.NewDecoder(r.Body).Decode(&req); derr != nil && !errors.Is(derr, io.EOF) {
			writeError(w, http.StatusBadRequest, "bad_request", "请求体格式错误")
			return
		}

		hasPurge := req.Purge != nil && req.Purge.Any()
		if purge != nil && (hasPurge || req.Receipt) {
			opt := projectpurge.Options{}
			if req.Purge != nil {
				opt = *req.Purge
			}
			res, err := purge.Execute(r.Context(), id, opt)
			if err != nil {
				writeProjectError(w, err)
				return
			}
			recordAudit(r.Context(), aud, audit.Entry{
				Actor:      auditActor,
				Action:     audit.ActionProjectDelete,
				TargetType: audit.TargetProject,
				TargetID:   id,
				IP:         clientIP(r),
			})
			recordAudit(r.Context(), aud, audit.Entry{
				Actor:      auditActor,
				Action:     audit.ActionProjectPurge,
				TargetType: audit.TargetProject,
				TargetID:   id,
				Detail:     purgeAuditDetail(opt, res),
				IP:         clientIP(r),
			})
			writeJSON(w, http.StatusOK, res)
			return
		}

		// 旧路径:删前取 repo_url(删后行就没了),供镜像回收回调。
		var repoURL string
		if mirrorCleaner != nil {
			if p, gerr := svc.Get(r.Context(), id); gerr == nil && p != nil {
				repoURL = p.RepoURL
			}
		}
		if err := svc.Delete(r.Context(), id); err != nil {
			writeProjectError(w, err)
			return
		}
		recordAudit(r.Context(), aud, audit.Entry{
			Actor:      auditActor,
			Action:     audit.ActionProjectDelete,
			TargetType: audit.TargetProject,
			TargetID:   id,
			IP:         clientIP(r),
		})
		if mirrorCleaner != nil {
			mirrorCleaner(context.WithoutCancel(r.Context()), repoURL)
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// makeProjectPurgePreviewHandler 返回 GET /api/projects/{id}/purge-preview handler(只读)。
// 列出删除该项目将影响到的资源:必清的平台数据规模、本地镜像是否被共用、已注册服务
// (独占/共用 + 引用方)、可定位的目标机容器、无法定位的实例告警。不做任何写操作。
func makeProjectPurgePreviewHandler(purge *projectpurge.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if purge == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "清理服务未初始化")
			return
		}
		pv, err := purge.Preview(r.Context(), chi.URLParam(r, "id"))
		if err != nil {
			writeProjectError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, pv)
	}
}

// purgeAuditDetail 把清理结果压成审计 detail:只含选项、名称、状态与计数,绝无凭据 / 命令输出。
// 容器条目带 removed(本次删除)/ absent(目标机上本就不存在);匿名卷条目带 removed(复核确认已消失)/
// unconfirmed(仍存在或复核失败),事后仅凭审计日志也能核对哪些是真的删掉了。
func purgeAuditDetail(opt projectpurge.Options, res *projectpurge.Result) map[string]any {
	services := make([]string, 0, len(res.Cleaned.Services))
	services = append(services, res.Cleaned.Services...)
	containers := make([]string, 0, len(res.Cleaned.Containers))
	for _, c := range res.Cleaned.Containers {
		status := "absent"
		if c.Removed {
			status = "removed"
		}
		containers = append(containers, c.Container+"@"+c.ServerName+":"+status)
	}
	volumes := make([]string, 0, len(res.Cleaned.AnonymousVolumes))
	for _, v := range res.Cleaned.AnonymousVolumes {
		status := "unconfirmed"
		if v.Removed {
			status = "removed"
		}
		volumes = append(volumes, v.Volume+"@"+v.ServerName+":"+v.Container+":"+status)
	}
	skipped := make([]string, 0, len(res.Skipped))
	for _, sk := range res.Skipped {
		skipped = append(skipped, sk.Kind+":"+sk.Name+":"+sk.Reason)
	}
	return map[string]any{
		"options": map[string]any{
			"repoMirror":       opt.RepoMirror,
			"services":         opt.Services,
			"containers":       opt.Containers,
			"anonymousVolumes": opt.AnonymousVolumes,
			"notifications":    opt.Notifications,
			"artifacts":        opt.Artifacts,
		},
		"services":                services,
		"containers":              containers,
		"pipelineConfigs":         res.Cleaned.PipelineConfigs,
		"runs":                    res.Cleaned.Runs,
		"deployTargets":           res.Cleaned.DeployTargets,
		"runLogs":                 res.Cleaned.RunLogs,
		"artifacts":               res.Cleaned.Artifacts,
		"routes":                  res.Cleaned.Routes,
		"templates":               res.Cleaned.Templates,
		"notifications":           len(res.Cleaned.NotificationItems),
		"mirror":                  res.Cleaned.MirrorRemoved,
		"gcRemoved":               res.Cleaned.GCRemoved,
		"anonymousVolumesCleaned": res.Cleaned.AnonymousVolumesCleaned,
		"anonymousVolumes":        volumes,
		"skipped":                 skipped,
		"warnings":                len(res.Warnings),
	}
}

// makeTestCloneHandler 返回 POST /api/projects/test-clone handler(不落库)。
func makeTestCloneHandler(svc project.Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc == nil {
			writeError(w, http.StatusServiceUnavailable, "internal", "项目服务未初始化")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
		var req struct {
			RepoURL      string `json:"repoUrl"`
			CredentialID string `json:"credentialId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "请求体格式错误")
			return
		}
		res, err := svc.TestClone(r.Context(), req.RepoURL, req.CredentialID)
		if err != nil {
			writeProjectError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":            true,
			"defaultBranch": res.DefaultBranch,
		})
	}
}
