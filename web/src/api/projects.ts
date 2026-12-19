/**
 * Projects API — aligns to frozen 2.1 contract.
 *
 * GET    /api/projects                  → Project[]
 * POST   /api/projects                  → Project   (needs CSRF)
 * POST   /api/projects/test-clone       → TestCloneResult (needs CSRF)
 * PATCH  /api/projects/{id}             → Project   (needs CSRF)
 * DELETE /api/projects/{id}             → 204       (needs CSRF;无请求体 = 仅删平台数据)
 * DELETE /api/projects/{id} + {"purge":{...}} → 200 PurgeResult (逐项勾选额外清理)
 * GET    /api/projects/{id}/purge-preview → PurgePreview (只读;删除前影响预览)
 *
 * credentialName is read-only display; credentialId is the reference.
 * lastRunStatus is the project's most recent run status (same vocabulary as
 * /api/runs) or null when the project has no runs yet.
 * serviceRegs lists the project's registered services (card display subset), resolved
 * server-side from the pipeline's deploy-node bindings (regServiceId / legacy
 * gatewayService by name); [] when nothing is bound.
 * The API never returns credential plaintext — only credentialName (masked display).
 */

import { http } from './http'

export type RunStatus =
  | 'queued'
  | 'running'
  | 'waiting_approval'
  | 'success'
  | 'failed'
  | 'rejected'
  | 'partial_failed'
  | 'rolled_back'

/** A service the project has registered in the service-registry gateway (card display subset). */
export interface ProjectServiceReg {
  id: string
  name: string
  /** HTTP service access domain (e.g. shop.example.com); meaningless for tcp. */
  fqdn: string
  protocol: 'http' | 'tcp'
  /** Gateway listen port for tcp services (always 0 for http). */
  tcpListenPort: number
}

export interface Project {
  id: string
  name: string
  repoUrl: string
  /** Source kind: 'git' (default) | 'pushed' (cluster-pushed artifacts/images; auto-created on first push, no repo). Optional: older fixtures/tests may omit. */
  sourceType?: 'git' | 'pushed'
  /** Pushed-source provenance: originating cluster node id + its project id (empty for git projects). */
  originNodeId?: string
  originProjectRef?: string
  defaultBranch: string
  credentialId: string
  /** Masked display name from the vault — never plaintext. */
  credentialName: string
  /**
   * Pipeline-as-code (GitOps) toggle. When true, each run reads `.pipewright.yml`
   * from the run's branch in the repo and uses it to drive the run (falling back
   * to the stored UI pipeline if the file is missing or invalid). FR-8-12.
   */
  pacEnabled: boolean
  /**
   * Pipeline-as-code file path (empty = default `.pipewright.yml`). Runtime,
   * preview and AI-ops all read this repo-relative path instead of the hardcoded
   * default. Validated server-side (relative path, no `..` segments).
   */
  pacFile?: string
  /**
   * PR status checks toggle (Story 8-9 / FR-8-9). When true, on a run reaching a
   * terminal status Pipewright detects the repo platform (GitHub/Gitee) and writes
   * back the commit status (PR check) using the project credential. Best-effort.
   */
  prStatusEnabled: boolean
  /** null until the project has a run. */
  lastRunStatus: RunStatus | null
  /** RFC3339 created_at of the most recent run; null until the project has a run. */
  lastRunAt: string | null
  /** Trigger branch of the most recent run; null until the project has a run. Optional: older fixtures/tests may omit. */
  lastRunBranch?: string | null
  /**
   * Whether the run branch's HEAD differs from the last run's commit (card "new commits"
   * badge, including force-push/reset). true = changed; false = same; null/undefined =
   * unknown (no runs / pushed source / probe pending or failed / code management disabled).
   * Probed asynchronously server-side — never blocks the list. Optional: older fixtures may omit.
   */
  hasNewCommits?: boolean | null
  /**
   * Services registered in the service-registry gateway, resolved from the pipeline's
   * deploy-node bindings (regServiceId; legacy gatewayService by service name).
   * Empty until a deploy node binds a service — the project card lists every entry.
   */
  serviceRegs: ProjectServiceReg[]
  createdAt: string
  updatedAt: string
}

export interface CreateProjectInput {
  name: string
  repoUrl: string
  credentialId: string
  /** Optional — server auto-detects from ls-remote HEAD if omitted. */
  defaultBranch?: string
}

export interface UpdateProjectInput {
  name?: string
  defaultBranch?: string
  credentialId?: string
  /** Toggle pipeline-as-code (GitOps) for this project. */
  pacEnabled?: boolean
  /** Set the pipeline-as-code file path (empty string resets to the default file). */
  pacFile?: string
  /** Toggle PR status checks (commit status writeback) for this project. */
  prStatusEnabled?: boolean
}

export interface TestCloneResult {
  ok: true
  defaultBranch: string
}

export interface TestCloneInput {
  repoUrl: string
  credentialId: string
}

export async function listProjects(): Promise<Project[]> {
  return http.get<Project[]>('/api/projects')
}

export async function createProject(input: CreateProjectInput): Promise<Project> {
  return http.post<Project>('/api/projects', input)
}

export async function testClone(input: TestCloneInput): Promise<TestCloneResult> {
  return http.post<TestCloneResult>('/api/projects/test-clone', input)
}

export async function updateProject(id: string, input: UpdateProjectInput): Promise<Project> {
  return http.patch<Project>(`/api/projects/${id}`, input)
}

/**
 * 删除项目时的额外清理项(逐项独立勾选)。
 * 平台数据库数据(项目 / 流水线 / 运行历史 / 日志 / 部署记录)恒会清理,不可取消。
 */
export interface PurgeOptions {
  /** 回收平台本地 git 仓库镜像(无其它项目共用同一 repo_url 时才真正删除)。 */
  repoMirror?: boolean
  /** 删除本项目独占的已注册服务(级联删实例 + 网关配置收敛);被其它项目引用的服务跳过。 */
  services?: boolean
  /** 删除目标机上由这些服务注册出的容器(docker rm -f);必须同时勾选 services。 */
  containers?: boolean
  /** 删除容器时一并清理关联的匿名卷(docker rm -f -v);必须同时勾选 containers。具名卷与宿主目录保留。 */
  anonymousVolumes?: boolean
  /** 删除项目级通知路由与模板(全局路由 / 模板不动)。 */
  notifications?: boolean
  /** 触发一轮制品库孤儿回收(内容寻址跨项目去重,24h 宽限,不会立刻删完)。 */
  artifacts?: boolean
}

/** 引用某资源的另一个项目(共用判定结果)。 */
export interface PurgeProjectRef {
  id: string
  name: string
}

/** 一个与本项目绑定的已注册服务及其影响面。 */
export interface PurgeServiceImpact {
  id: string
  name: string
  fqdn: string
  /** true = 仅本项目引用,可安全删除;false = 被其它项目引用,清理时会跳过。 */
  exclusive: boolean
  referencedBy: PurgeProjectRef[]
  instanceCount: number
  containerCount: number
}

/** 目标机上一个可定位的容器(来自服务注册实例表)。 */
export interface PurgeContainerImpact {
  serverId: string
  serverName: string
  container: string
  serviceId: string
  serviceName: string
}

/** GET /api/projects/{id}/purge-preview 的响应:删除该项目将影响到的资源(只读)。 */
export interface PurgePreview {
  projectId: string
  projectName: string
  /** 必清的平台数据规模(仅展示)。 */
  platform: {
    pipelineConfigs: number
    runs: number
    deployTargets: number
    runLogs: number
    artifacts: number
    routes: number
    templates: number
  }
  repoMirror: { shared: boolean; sharedWith: PurgeProjectRef[] }
  services: PurgeServiceImpact[]
  containers: PurgeContainerImpact[]
  /** 无法定位 / 不在清理范围的告警(如未绑定服务注册的部署容器需手工清理)。 */
  warnings: string[]
}

/** 清理掉的一条项目级通知配置(回执核对用)。 */
export interface PurgeNotificationItem {
  kind: 'route' | 'template'
  id: string
  event: string
  channelId?: string
  channelName?: string
}

/** 删除后返回的完整清理回执(200)。 */
export interface PurgeResult {
  cleaned: {
    containers: Array<{ serverId: string; serverName: string; container: string; removed: boolean }>
    services: string[]
    routes: number
    templates: number
    notificationItems: PurgeNotificationItem[]
    pipelineConfigs: number
    runs: number
    deployTargets: number
    runLogs: number
    artifacts: number
    mirrorRemoved: boolean
    gcRemoved: number
    /** 本次是否勾选了匿名卷清理(用于在没有匿名卷时明确回报)。 */
    anonymousVolumesRequested: boolean
    /** 逐个匿名卷及删除结果(删除后经 docker volume ls 复核)。 */
    anonymousVolumes: Array<{
      serverId: string
      serverName: string
      container: string
      volume: string
      removed: boolean
    }>
    anonymousVolumesCleaned: boolean
  }
  skipped: Array<{
    kind: 'service' | 'container'
    id: string
    name: string
    reason: string
    referencedBy?: PurgeProjectRef[]
  }>
  warnings: string[]
}

/** 预览删除该项目将影响到的资源(只读)。 */
export async function previewProjectPurge(id: string): Promise<PurgePreview> {
  return http.get<PurgePreview>(`/api/projects/${id}/purge-preview`)
}

/**
 * 删除项目并始终请求清理回执(receipt=true):后端按「容器 → 服务 → 通知 → 平台数据」
 * 顺序执行并返回完整明细(200);未勾选额外清理项时仅删除平台数据,回执中的平台计数仍完整。
 * 若后端未装配清理服务而退回 204,则返回 undefined。
 */
export async function deleteProject(id: string, purge?: PurgeOptions): Promise<PurgeResult | void> {
  return http.delete<PurgeResult>(`/api/projects/${id}`, { purge: purge ?? {}, receipt: true })
}

/** One stage's summary from a previewed `.pipewright.yml` (no secrets). */
export interface PacStageSummary {
  name: string
  kind: string
  jobCount: number
}

/** One variable declared in the repo YAML top-level `variables:` block (metadata only, never a value). */
export interface PacVarDefSummary {
  name: string
  description: string
  required: boolean
  secret: boolean
  default: string
}

/**
 * Result of previewing/validating the repo's pipeline file at a chosen ref.
 * - found=false: the file does not exist at that ref (or repo unreadable) — runs fall back to the UI pipeline.
 * - found=true, valid=false: the file exists but failed to parse/validate; `error` carries the
 *   server's human-readable, secret-free message; `stages` is empty.
 * - found=true, valid=true: `stages`/`stageCount` summarize what the runtime would use, and
 *   `variables` lists the YAML's variable declarations (also synced into pipeline settings).
 * - `file` is the effective file: the `file` query param override, else the project's pacFile, else the default.
 */
export interface PacPreviewResult {
  found: boolean
  valid: boolean
  ref: string
  file: string
  error: string
  stageCount: number
  stages: PacStageSummary[]
  variables: PacVarDefSummary[]
}

/**
 * Fetch & validate the repo's pipeline file at `ref` (defaults to the project's default
 * branch when omitted) and `file` (defaults to the project's pacFile, then `.pipewright.yml`).
 * Read-only; never returns secrets or the repo URL credentials. On success the declared
 * variables are synced into the project's pipeline settings (「变量与缓存」).
 */
export async function previewPacConfig(id: string, ref?: string, file?: string): Promise<PacPreviewResult> {
  const params: string[] = []
  if (ref?.trim()) params.push(`ref=${encodeURIComponent(ref.trim())}`)
  if (file?.trim()) params.push(`file=${encodeURIComponent(file.trim())}`)
  const qs = params.length ? `?${params.join('&')}` : ''
  return http.get<PacPreviewResult>(`/api/projects/${id}/pac/preview${qs}`)
}
