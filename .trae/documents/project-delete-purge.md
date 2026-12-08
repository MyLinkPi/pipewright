# 删除项目完整清理（每个清理项独立勾选，可全不选）

## Context

当前删除项目只做两件事：删 `projects` 行（靠外键 CASCADE 清流水线配置/运行历史）+ best-effort 回收平台本地 git 镜像（`internal/httpapi/projects.go:392-425`、`internal/project/project.go:530-552`）。存在两个问题：

1. **已部署/已注册的东西不清理**：目标机上的容器继续运行，已注册服务与网关路由继续指向它们，项目级通知路由/模板留下孤儿行。
2. **有部署历史的项目根本删不掉**：`deploy_targets` 对 `pipeline_runs` 的外键无 `ON DELETE CASCADE`（`internal/store/migrations/{sqlite,mysql}/0017_deploy_targets.sql`），`run_logs` 无外键；级联删 run 时触发 `FOREIGN KEY constraint failed (787)`（已实测）。

目标：删除项目时提供**完整清理**，每个清理项独立勾选、默认不勾（仅平台数据必清），用户可以全不选；删除前可预览将被清理的资源。

## 清理项与默认策略

| 清理项 | key | 默认 | 说明 |
|---|---|---|---|
| 平台数据（项目/流水线/运行/步骤/产物行/审批/日志/部署记录/成员/上下游链） | 必清，不可取消 | 恒清 | 含修复 `deploy_targets` + `run_logs` 阻塞 |
| 本地 git 仓库镜像 | `repoMirror` | 不勾 | 复用既有 `projectMirrorCleaner`（无其它项目共用 `repo_url` 才删） |
| 已注册服务（网关路由） | `services` | 不勾 | 仅删**本项目独占**的服务；被其它项目引用的**跳过并在结果中说明** |
| 目标机容器 | `containers` | 不勾 | 依赖 `services`（必须同时勾，否则网关 upstream 指向已删容器 → 400） |
| 项目级通知路由与模板 | `notifications` | 不勾 | 无 FK 的孤儿表；全局行（`project_id IS NULL`）绝不动 |
| 制品存储回收 | `artifacts` | 不勾 | 触发一次 `retention.GCOrphans`（24h 宽限，不会立刻删完） |

**不纳入**：目标机发布目录 `<releaseBase>/releases` 与 `current` 软链（用户明确不删）；`preview_envs`/`preview_configs` 已在 `0076_drop_environment_feature.sql` DROP，无需处理；凭据只解除引用不删除。

## 后端改动

### 1. `internal/project/project.go` — 修复删除阻塞（必做，独立价值）
`Delete` 改为单事务（手法复用 `internal/retention/retention.go:184-227`）：

```
BEGIN
DELETE FROM run_logs       WHERE run_id IN (SELECT id FROM pipeline_runs WHERE project_id = ?)
DELETE FROM deploy_targets WHERE run_id IN (SELECT id FROM pipeline_runs WHERE project_id = ?)
DELETE FROM projects WHERE id = ?      -- RowsAffected=0 → ErrNotFound
COMMIT
```

保留既有「有 queued/running 运行拒绝删除」（`ErrProjectHasActiveRuns`）与 `ErrNotFound` 语义。

### 2. `internal/pipeline/pipeline.go` — 批量取绑定（避免 N+1）
接口与实现新增：

```go
// RegServiceRefsByProject 返回每个项目流水线绑定的服务注册引用(项目 id → refs);一条 SQL 扫全表。
RegServiceRefsByProject(ctx context.Context) (map[string][]string, error)
```

实现：`SELECT project_id, spec_json FROM pipeline_configs` + 复用既有 `collectRegServiceRefs`（`pipeline.go:302`）。

### 3. 新建 `internal/projectpurge/purge.go` — 清理编排
窄接口注入（`project` 不 import `servicereg`/`target`，无环）：

```go
type Options struct{ RepoMirror, Services, Containers, Notifications, Artifacts bool }

type Deps struct {
    DB        *sql.DB            // 通知表删除 + 计数
    Projects  ProjectDeleter     // Get(ctx,id) + Delete(ctx,id)
    Pipelines RegRefReader       // RegServiceRefs + RegServiceRefsByProject
    Registry  ServiceRegistry    // ListServices / ListInstances / DeleteService
    Targets   TargetExec         // Get(ctx,id) / Exec(ctx,serverID,cmd []string)
    Mirror    func(ctx context.Context, repoURL string) // 既有 projectMirrorCleaner
    GC        func(ctx context.Context) (int, error)    // retention.GCOrphans(可选)
}

func New(d Deps) *Service
func (s *Service) Preview(ctx context.Context, projectID string) (*Preview, error)
func (s *Service) Execute(ctx context.Context, projectID string, opt Options) (*Result, error)
```

- `Preview`：`ProjectID/ProjectName`、必清项计数（runs/deployTargets/logs）、`RepoMirror{Shared, SharedWith}`、`Services[]{ID,Name,FQDN,Exclusive,ReferencedBy[]ProjectRef,InstanceCount,ContainerCount}`、`Containers[]{ServerID,ServerName,Container,ServiceID,ServiceName}`、通知路由/模板数、制品数、`Warnings[]`。
- `Result`：`Cleaned{Containers[]ContainerResult, Services[]string, Routes, Templates, Runs, DeployTargets, MirrorRemoved, GCRemoved}`、`Skipped[]{Kind,ID,Name,Reason,ReferencedBy}`、`Warnings[]`。
- 错误：`ErrInvalidOptions`（勾 `containers` 未勾 `services`）、`ErrContainerCleanupFailed`（携带失败机器/容器明细）。

**定位规则**
- 服务归属：项目 refs（`regServiceId` 优先、`gatewayService` 按名兜底，与 `matchProjectServiceRegs` 同语义）解析成服务 ID；再用 `RegServiceRefsByProject` 求**其它项目**是否引用同一服务 → `Exclusive`。
- 容器：以**服务注册实例表**为准（`servicereg.Instance{ServerID, Container}`，`internal/servicereg/instance.go:25-41`），仅取 `Container != "" && ServerID != ""` 的行。`deploy_targets` 无容器列、spec 的 `containerName` 只是基础名（滚动升级会改名），不可靠。`ServerID == ""`（存量遗留行）无法定位 → 记 warning 跳过。
- 未绑定服务注册的部署容器无法定位 → 预览与文案明确提示「需手工清理」。

**执行顺序与失败语义**（关键：先做不可逆的远端动作，全部成功才删平台数据）
1. 校验项目存在、无活跃运行、选项合法；快照 refs/实例/服务器名/`repo_url`。
2. **容器**（勾选时；仅独占服务的实例）：逐台 `docker ps -aq --filter name=^<c>$` 判存在（不存在视为已清理，幂等）→ `docker rm -f <c>`；容器名过白名单 `^[A-Za-z0-9][A-Za-z0-9._-]*$`；命令 array 化经 `Targets.Exec`（不拼 shell，同 `internal/httpapi/apps.go:1204-1339`）；单机 30s 超时。**任一失败 → 立即返回 `ErrContainerCleanupFailed`，什么都不删**（删掉实例/服务行后就再也定位不到容器）。目标机已注销（`target.ErrNotFound`）→ warning 跳过。
3. **服务**（勾选时；仅独占）：`Registry.DeleteService`（删服务行 + 级联实例 + `applyBestEffort` 网关收敛）。行删失败阻断；apply 失败仅 warning（配置由下次 apply 自愈）。
4. **通知**（勾选时）：`DELETE FROM notification_routes WHERE project_id = ?`、`DELETE FROM notification_templates WHERE project_id = ?`（`projectID` 为空直接报错，绝不碰全局行）。失败阻断。
5. **平台数据**：`Projects.Delete`（含第 1 节的 deploy_targets/run_logs 清理）。失败阻断。
6. **best-effort**：镜像回收、制品 GC。

### 4. `internal/httpapi/router.go` + `projects.go`
- `options` 新增 `projectPurge *projectpurge.Service` + `WithProjectPurge(s)`；在 `router.go:842` 附近新增 `ar.Get("/projects/{id}/purge-preview", makeProjectPurgePreviewHandler(...))`（只读；`memberGate` 未白名单该路径 → 与删除同为管理员专属，符合预期）。
- `makeDeleteProjectHandler(svc, aud, mirrorCleaner, purge)`：`http.MaxBytesReader(1<<16)` 解码可选 body `{"purge":{...}}`；**空体/`io.EOF` → 保持旧行为 204**；有 body → `purge.Execute` 后 **200 + Result**。
- `writeProjectError` 增映射：`invalid_purge_options` 400、`purge_failed` 409（message 含失败机器/容器，不含敏感信息）。
- 审计：恒记 `project_delete`；有任一勾选项时追加 `ActionProjectPurge`（detail 只含服务名/机器名/容器名/计数/跳过原因）。

### 5. `internal/audit/audit.go`
const 块新增 `ActionProjectPurge = "project_purge"`（只增不改）。

### 6. `cmd/pipewright/main.go`
装配 `projectpurge.New(...)`（`st.DB` + `projectSvc` + `pipelineSvc` + `serviceRegSvc` + `targetSvc` + 既有 `projectMirrorCleaner` + `retentionSvc.GCOrphans`），并传 `httpapi.WithProjectPurge(...)`（在既有长 `httpapi.New(...)` 选项串中追加）。

## 前端改动

1. `web/src/api/http.ts`：`delete<T>(url: string, data?: unknown, options?: RequestInit)`，`data === undefined` 时不带 body（已核实现有调用方均未传第二参；`http.ts:96` 对 204 返回 `undefined`，兼容）。
2. `web/src/api/projects.ts`：新增 `PurgeOptions` / `PurgePreview` / `PurgeResult` 类型、`previewProjectPurge(id)`、`deleteProject(id, purge?)`；更新文件头契约注释。
3. 新建 `web/src/views/projects.helpers.ts`：纯函数 `buildPurgeItems(preview)` → `[{key, labelKey, count, checked, disabled, hint}]`（平台项 `checked+disabled`；其余 `checked=false`；`containers` 在未勾 `services` 时 `disabled`；空项不返回），便于单测。
4. `web/src/views/Projects.vue`：`openDeleteModal` 时拉预览（loading；失败降级为「仅平台数据」仍可删）；弹窗（现 L1691-1763）内渲染勾选项；`confirmDelete`（现 L558-583）带 body 提交，成功后展示「已清理 / 已跳过（含引用它的项目）/ 警告」结果视图再关闭。

## i18n

`web/src/i18n/locales/{zh-CN,zh-HK,en,ja,ko,fr,es,de}/projects.ts` 同步新增（zh-CN 为真源，`web/src/i18n/keyParity.test.ts` 强制键一致）：`purgeLoading`、`purgeErrLoad`、`purgeItemPlatform`、`purgeItemRepoMirror`、`purgeItemServices`、`purgeItemContainers`、`purgeItemNotifications`、`purgeItemArtifacts`、`purgeSharedSkip`、`purgeUnlocatable`、`purgeResultTitle`、`purgeCleaned`、`purgeSkipped`、`purgeWarnings`、`purgeInvalidOptions`；并把现有 `deleteConfirmPost` 文案改为「平台数据将一并清理，其余清理项可按需勾选」。

## 测试

后端：
- `internal/project`：`TestDeleteCleansDeployTargetsAndRunLogs`（种 run + deploy_targets + run_logs → 删除成功且子行清空）、保留既有 `TestDeleteRejectedWithActiveRuns`。
- `internal/pipeline`：`TestRegServiceRefsByProject`（多项目、legacy `gatewayService` 兜底、去重）。
- `internal/projectpurge`：默认全不选只删平台数据；勾 `services` 后服务被删且触发收敛；共用服务被跳过且 `Skipped` 列出引用项目；容器清理失败 → `ErrContainerCleanupFailed` 且项目/服务/实例仍在；`ServerID==""`/`Container==""` 记 warning；勾 `containers` 未勾 `services` → `ErrInvalidOptions`；通知删除不动全局行。
- `internal/httpapi`：预览数量正确；带 body 删除返回 200 + 明细；容器失败返回 409 且项目仍存在；**空 body 仍 204（保留 `projects_test.go:338-348`）**；`purge-preview` 非管理员被拦。

前端：
- `web/src/api/http.test.ts`：补 delete 带 body / 不带 body 两例。
- `web/src/views/projects.helpers.test.ts`（或既有测试目录约定）：`buildPurgeItems` 默认不勾选、平台项不可取消、containers 依赖 services、空项不返回。

## 文档

- 新增 `docs/project-purge.md`：清理项清单、默认策略、执行顺序与失败语义、共用服务跳过规则、已知限制（未绑定服务注册的容器无法定位；制品 GC 有 24h 宽限）。
- 更新 `internal/httpapi/projects.go` handler 注释、`web/src/api/projects.ts` 头部契约注释。

## 验证方式

1. `go build ./... && go test ./internal/project/... ./internal/pipeline/... ./internal/projectpurge/... ./internal/httpapi/... ./internal/notify/...`
2. `go vet ./...`；前端 `npm --prefix web run test`（或项目既有 vitest 命令）+ `npm --prefix web run build`。
3. 手工端到端：建项目 → 流水线 deploy_container 节点绑服务并部署一次 → 打开删除弹窗应看到服务/容器计数 → 全不勾删除：项目与运行历史消失、目标机容器仍在 → 重新建同名项目复现后勾选「服务 + 容器」删除：目标机 `docker ps` 无该容器、`/api/servicereg/services` 无该服务、网关 apply 成功；再建第二个项目引用同一服务，删除第一个项目时应看到「已跳过（被项目 X 引用）」。

## 风险与限制

- 容器定位依赖服务注册实例表：**未绑定服务注册的部署容器无法清理**（预览与文案提示）。
- 容器清理失败即中止删除（保守，避免删掉平台数据后无法定位容器）。
- 制品 blob 为内容寻址跨项目去重，`artifactstore.Store` 无按引用删除 API，只能交给 `retention.GCOrphans`（24h 宽限）。
- MySQL 下 `DELETE ... WHERE run_id IN (SELECT ... FROM pipeline_runs WHERE project_id = ?)` 需实测确认可用。
- DELETE 带 body 在个别反向代理下可能被丢弃；如需兜底可同时支持 `?purge=services,containers,...` 查询参数（本次默认只做 body）。
