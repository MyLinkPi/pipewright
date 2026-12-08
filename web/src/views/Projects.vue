<script setup lang="ts">
import { ref, computed, onMounted, onUnmounted, watch } from 'vue'
import { useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { useDirtyGuard } from '../composables/useDirtyGuard'
import {
  listProjects,
  createProject,
  updateProject,
  deleteProject,
  previewProjectPurge,
  testClone,
  type Project,
  type RunStatus,
  type CreateProjectInput,
  type UpdateProjectInput,
  type PurgePreview,
  type PurgeResult,
} from '../api/projects'
import { listCredentials, createCredential, type Credential, type CredentialType } from '../api/credentials'
import { listPushedRevisions, type PushedRevision } from '../api/mesh'
import { triggerManual, type RunDetail, type TriggerManualInput } from '../api/runs'
import { listRefs, listCommits, type GitRef, type GitCommit } from '../api/refs'
import RunParamsEditor from '../components/RunParamsEditor.vue'
import TypedRunParams from '../components/TypedRunParams.vue'
import CredentialSelect from '../components/projects/CredentialSelect.vue'
import { getParameters, validateParamValues, type ParamDef } from '../api/parameters'
import { HttpError } from '../api/http'
import { repoHost, classifyCredentialReject, buildPurgeItems, purgeOptionsFrom, type PurgeItem, type PurgeItemKey } from './projects.helpers'
import ContainerAiPanel from '../components/ops/ContainerAiPanel.vue'

// ─── i18n ─────────────────────────────────────────────────────────────────────

const { t } = useI18n()
const { confirmDiscard } = useDirtyGuard()

// Backend run-status vocabulary — labels come from the shared `runStatus.*` i18n keys.
function runStatusLabel(s: RunStatus): string {
  return t(`runStatus.${s}`)
}

// ─── router ───────────────────────────────────────────────────────────────────

const router = useRouter()

function goToPipeline(projectId: string): void {
  void router.push({ name: 'project-pipeline', params: { id: projectId } })
}

// Story 7-4: read-only code browsing (FR-4)
function goToCode(projectId: string): void {
  void router.push({ name: 'project-code', params: { id: projectId } })
}

// ─── load state ──────────────────────────────────────────────────────────────

type LoadState = 'idle' | 'loading' | 'error'

const loadState = ref<LoadState>('idle')
const loadError = ref('')
const projects = ref<Project[]>([])

// ─── search + filter ─────────────────────────────────────────────────────────

const searchQuery = ref('')
const statusFilter = ref<RunStatus | 'all'>('all')

const STATUS_OPTIONS = computed<Array<{ value: RunStatus | 'all'; label: string }>>(() => [
  { value: 'all',              label: t('projects.statusAll') },
  { value: 'success',          label: runStatusLabel('success') },
  { value: 'failed',           label: runStatusLabel('failed') },
  { value: 'running',          label: runStatusLabel('running') },
  { value: 'partial_failed',   label: runStatusLabel('partial_failed') },
  { value: 'rolled_back',      label: runStatusLabel('rolled_back') },
  { value: 'queued',           label: runStatusLabel('queued') },
])

const filteredProjects = computed(() => {
  let list = projects.value
  const q = searchQuery.value.trim().toLowerCase()
  if (q) {
    list = list.filter(
      (p) =>
        p.name.toLowerCase().includes(q) ||
        p.repoUrl.toLowerCase().includes(q) ||
        p.defaultBranch.toLowerCase().includes(q) ||
        p.serviceRegs.some((r) => r.fqdn.toLowerCase().includes(q)),
    )
  }
  if (statusFilter.value !== 'all') {
    list = list.filter((p) => p.lastRunStatus === statusFilter.value)
  }
  return list
})

// ─── credentials for dropdown ─────────────────────────────────────────────────

const credentials = ref<Credential[]>([])
const credentialsLoading = ref(false)

const gitCredentials = computed(() =>
  credentials.value.filter((c) => c.type === 'git_token' || c.type === 'git_http' || c.type === 'ssh_key'),
)

// 下拉选项里的类型小标签(区分 Git 令牌 / HTTPS / SSH 私钥;ssh_password 仅用于部署服务器,不入列)
const credentialTypeLabels = computed<Record<string, string>>(() => ({
  git_token: t('settingsVault.typeGitToken'),
  git_http: t('settingsVault.typeGitHttp'),
  ssh_key: t('settingsVault.typeSshKey'),
}))

// 内联创建:类型说明(随选中类型切换,复用保险库页词条)
const inlineCredentialTypeDescriptions = computed<Record<string, string>>(() => ({
  git_token: t('settingsVault.descGitToken'),
  git_http: t('settingsVault.descGitHttp'),
  ssh_key: t('settingsVault.descSshKey'),
}))

async function loadCredentials(): Promise<void> {
  credentialsLoading.value = true
  try {
    credentials.value = await listCredentials()
  } catch {
    // non-fatal; user will see empty dropdown with helper text
  } finally {
    credentialsLoading.value = false
  }
}

// ─── data loading ──────────────────────────────────────────────────────────────

async function loadProjects(): Promise<void> {
  const revision = ++headProbeRevision
  loadState.value = 'loading'
  loadError.value = ''
  headProbePolls = 0
  window.clearTimeout(headProbeTimer)
  try {
    const loaded = await listProjects()
    if (headProbeDisposed || revision !== headProbeRevision) return
    projects.value = loaded
    loadState.value = 'idle'
    scheduleHeadProbePoll()
  } catch (err) {
    if (headProbeDisposed || revision !== headProbeRevision) return
    if (err instanceof HttpError) {
      if (err.status === 0) {
        loadError.value = t('projects.errLoadNetwork')
      } else {
        loadError.value = err.apiError?.message ?? t('projects.errLoadStatus', { status: err.status })
      }
    } else {
      loadError.value = t('projects.errLoadRetry')
    }
    loadState.value = 'error'
  }
}

onMounted(async () => {
  await Promise.all([loadProjects(), loadCredentials()])
})

// ─── 「有新提交」静默轮询 ──────────────────────────────────────────────────────
// HEAD 探测在后端异步进行(列表请求路径零网络 I/O):首屏列表里部分项目的 hasNewCommits
// 可能还是 null(探测在飞)。此处短间隔静默重拉直至全部落定 —— 不置 loading、不出骨架屏,
// 卡片首屏渲染速度不受影响;全部落定即停,至多 120 秒(覆盖后端 90 秒探测窗口;
// 代码管理区关闭等恒 null 场景不空转)。

const HEAD_PROBE_POLL_MS = 3000
const HEAD_PROBE_MAX_POLLS = 40
let headProbeTimer: number | undefined
let headProbePolls = 0
// revision 在手动刷新或本地增删改时递增,使已在飞的旧轮询响应不能覆盖新状态。
let headProbeRevision = 0
let headProbeDisposed = false

function hasPendingHeadProbe(): boolean {
  return projects.value.some(
    (p) => !!p.repoUrl && !!p.lastRunStatus && p.hasNewCommits == null,
  )
}

function scheduleHeadProbePoll(): void {
  window.clearTimeout(headProbeTimer)
  if (headProbeDisposed || !hasPendingHeadProbe() || headProbePolls >= HEAD_PROBE_MAX_POLLS) return
  headProbeTimer = window.setTimeout(() => {
    headProbePolls += 1
    void refreshProjectsForHeadProbe()
  }, HEAD_PROBE_POLL_MS)
}

async function refreshProjectsForHeadProbe(): Promise<void> {
  const revision = headProbeRevision
  try {
    const loaded = await listProjects()
    if (!headProbeDisposed && revision === headProbeRevision) {
      projects.value = loaded
    }
  } catch {
    // 静默轮询失败不致命:保留当前卡片,等下一轮或手动刷新。
  }
  if (!headProbeDisposed) scheduleHeadProbePoll()
}

onUnmounted(() => {
  headProbeDisposed = true
  headProbeRevision += 1
  window.clearTimeout(headProbeTimer)
})

// ─── new project modal ────────────────────────────────────────────────────────

const createModalOpen = ref(false)

// 项目维度 AI 运维助手抽屉。
const showAi = ref(false)

const createForm = ref({
  name: '',
  repoUrl: '',
  credentialId: '',
  defaultBranch: '',
})

const createErrors = ref({
  name: '',
  repoUrl: '',
  credentialId: '',
})

const inlineCredentialOpen = ref(false)
const inlineCredentialForm = ref<{ name: string; type: CredentialType; username: string; secret: string }>({ name: '', type: 'git_http', username: '', secret: '' })
const inlineCredentialErrors = ref({ name: '', username: '', secret: '' })
const inlineCredentialBanner = ref('')
const inlineCredentialSubmitting = ref(false)

const createBanner = ref('')
const createSubmitting = ref(false)

const createSnapshot = ref('')
function createEditJson(): string {
  return JSON.stringify({ form: createForm.value, credOpen: inlineCredentialOpen.value, cred: inlineCredentialForm.value })
}
async function requestCreateClose(): Promise<void> {
  if (createEditJson() !== createSnapshot.value && !(await confirmDiscard())) return
  closeCreateModal()
}

// test-clone sub-state
type TestState = 'idle' | 'testing' | 'ok' | 'error'
const testState = ref<TestState>('idle')
const testError = ref('')
const testDetectedBranch = ref('')

function openCreateModal(): void {
  createForm.value = { name: '', repoUrl: '', credentialId: '', defaultBranch: '' }
  clearCreateErrors()
  createBanner.value = ''
  testState.value = 'idle'
  testError.value = ''
  testDetectedBranch.value = ''
  inlineCredentialOpen.value = false
  inlineCredentialForm.value = { name: '', type: 'git_http', username: '', secret: '' }
  inlineCredentialErrors.value = { name: '', username: '', secret: '' }
  inlineCredentialBanner.value = ''
  createModalOpen.value = true
  createSnapshot.value = createEditJson()
}

function closeCreateModal(): void {
  if (createSubmitting.value) return
  createModalOpen.value = false
}

function clearCreateErrors(): void {
  createErrors.value = { name: '', repoUrl: '', credentialId: '' }
}

function clearInlineCredentialErrors(): void {
  inlineCredentialErrors.value = { name: '', username: '', secret: '' }
  inlineCredentialBanner.value = ''
}

async function handleInlineCredentialSubmit(): Promise<void> {
  clearInlineCredentialErrors()
  let valid = true
  if (!inlineCredentialForm.value.name.trim()) {
    inlineCredentialErrors.value.name = t('projects.inlineCredNameRequired')
    valid = false
  }
  if (inlineCredentialForm.value.type === 'git_http' && !inlineCredentialForm.value.username.trim()) {
    inlineCredentialErrors.value.username = t('projects.inlineCredUsernameRequired')
    valid = false
  }
  if (!inlineCredentialForm.value.secret) {
    inlineCredentialErrors.value.secret = t('projects.inlineCredSecretRequired')
    valid = false
  }
  if (!valid) return

  inlineCredentialSubmitting.value = true
  try {
    const credential = await createCredential({
      name: inlineCredentialForm.value.name.trim(),
      type: inlineCredentialForm.value.type,
      scope: '',
      username: inlineCredentialForm.value.username.trim(),
      secret: inlineCredentialForm.value.secret,
    })
    credentials.value = [credential, ...credentials.value]
    createForm.value.credentialId = credential.id
    inlineCredentialOpen.value = false
    inlineCredentialForm.value.secret = ''
    testState.value = 'idle'
  } catch (err) {
    if (err instanceof HttpError) {
      inlineCredentialBanner.value = err.apiError?.message ?? t('projects.inlineCredCreateStatus', { status: err.status })
    } else {
      inlineCredentialBanner.value = t('projects.inlineCredCreateRetry')
    }
  } finally {
    inlineCredentialSubmitting.value = false
  }
}

/** 内联凭据类型切换:切到 ssh_key 时清空用户名(SSH 用户名由仓库地址决定,不收集)。 */
function onInlineTypeChange(type: CredentialType): void {
  inlineCredentialForm.value.type = type
  if (type === 'ssh_key') {
    inlineCredentialForm.value.username = ''
    inlineCredentialErrors.value.username = ''
  }
}

/**
 * credential_error 的可行动提示:按「仓库地址协议 × 凭据类型」分类组装(判定逻辑见
 * projects.helpers.ts,与后端 gitauth.ParseRepoURL 同语义)。协议错配必须单独提示——
 * 后端把 ErrSchemeMismatch 也映射为 credential_error,此时「轮换令牌」是错方向。
 * 分类不出(host 解析失败)时回退后端消息/通用文案。
 */
function credentialRejectedMessage(err: HttpError): string {
  const host = repoHost(createForm.value.repoUrl)
  const cred = credentials.value.find((c) => c.id === createForm.value.credentialId)
  switch (classifyCredentialReject(createForm.value.repoUrl, cred?.type)) {
    case 'mismatchSshUrl':
      return t('projects.credRejectedMismatchSsh', { host })
    case 'mismatchHttpsUrl':
      return t('projects.credRejectedMismatchHttps', { host })
    case 'ssh':
      return t('projects.credRejectedSsh', { host })
    case 'token':
      return t('projects.credRejectedToken', { host })
    default:
      return err.apiError?.message ?? t('projects.testErrCredential')
  }
}

function validateCreateForm(): boolean {
  clearCreateErrors()
  let ok = true
  if (!createForm.value.name.trim()) {
    createErrors.value.name = t('projects.errNameRequired')
    ok = false
  }
  if (!createForm.value.repoUrl.trim()) {
    createErrors.value.repoUrl = t('projects.errRepoRequired')
    ok = false
  } else if (
    !createForm.value.repoUrl.trim().startsWith('http') &&
    !createForm.value.repoUrl.trim().startsWith('ssh://') &&
    !createForm.value.repoUrl.trim().startsWith('git@')
  ) {
    createErrors.value.repoUrl = t('projects.errRepoFormat')
    ok = false
  }
  if (!createForm.value.credentialId) {
    createErrors.value.credentialId = t('projects.errCredRequired')
    ok = false
  }
  return ok
}

async function handleTestClone(): Promise<void> {
  // Validate url + credential only
  let ok = true
  if (!createForm.value.repoUrl.trim()) {
    createErrors.value.repoUrl = t('projects.errRepoFirst')
    ok = false
  }
  if (!createForm.value.credentialId) {
    createErrors.value.credentialId = t('projects.errCredFirst')
    ok = false
  }
  if (!ok) return

  testState.value = 'testing'
  testError.value = ''
  testDetectedBranch.value = ''

  try {
    const result = await testClone({
      repoUrl: createForm.value.repoUrl.trim(),
      credentialId: createForm.value.credentialId,
    })
    testState.value = 'ok'
    testDetectedBranch.value = result.defaultBranch
    // Auto-fill default branch if user hasn't typed one
    if (!createForm.value.defaultBranch) {
      createForm.value.defaultBranch = result.defaultBranch
    }
  } catch (err) {
    testState.value = 'error'
    if (err instanceof HttpError) {
      const code = err.apiError?.code
      if (code === 'credential_error') {
        testError.value = credentialRejectedMessage(err)
      } else if (code === 'credential_invalid') {
        testError.value = t('projects.testErrCredInvalid')
      } else if (code === 'repo_unreachable') {
        testError.value = t('projects.testErrUnreachable')
      } else if (code === 'vault_unconfigured') {
        testError.value = t('projects.testErrVault')
      } else if (err.status === 0) {
        testError.value = t('projects.errNetwork')
      } else {
        testError.value = err.apiError?.message ?? t('projects.testErrStatus', { status: err.status })
      }
    } else {
      testError.value = t('projects.testErrRetry')
    }
  }
}

async function handleCreateSubmit(): Promise<void> {
  if (!validateCreateForm()) return
  createSubmitting.value = true
  createBanner.value = ''

  const input: CreateProjectInput = {
    name: createForm.value.name.trim(),
    repoUrl: createForm.value.repoUrl.trim(),
    credentialId: createForm.value.credentialId,
  }
  if (createForm.value.defaultBranch.trim()) {
    input.defaultBranch = createForm.value.defaultBranch.trim()
  }

  try {
    const created = await createProject(input)
    headProbeRevision += 1
    projects.value = [created, ...projects.value]
    createModalOpen.value = false
  } catch (err) {
    if (err instanceof HttpError) {
      const code = err.apiError?.code
      if (code === 'credential_error') {
        createErrors.value.credentialId = t('projects.createErrCredField')
        createBanner.value = credentialRejectedMessage(err)
      } else if (code === 'credential_invalid') {
        createErrors.value.credentialId = t('projects.testErrCredInvalid')
        createBanner.value = t('projects.testErrCredInvalid')
      } else if (code === 'repo_unreachable') {
        createErrors.value.repoUrl = t('projects.createErrRepoField')
        createBanner.value = t('projects.createErrRepoBanner')
      } else if (code === 'vault_unconfigured') {
        createBanner.value = t('projects.createErrVault')
      } else if (err.status === 0) {
        createBanner.value = t('projects.errNetwork')
      } else {
        createBanner.value = err.apiError?.message ?? t('projects.createErrStatus', { status: err.status })
      }
    } else {
      createBanner.value = t('projects.createErrRetry')
    }
  } finally {
    createSubmitting.value = false
  }
}

// ─── rename modal ──────────────────────────────────────────────────────────────

const renameModalOpen = ref(false)
const renamingProject = ref<Project | null>(null)
const renameValue = ref('')
const renameError = ref('')
const renameBanner = ref('')
const renameSubmitting = ref(false)

const renameSnapshot = ref('')
async function requestRenameClose(): Promise<void> {
  if (renameValue.value !== renameSnapshot.value && !(await confirmDiscard())) return
  closeRenameModal()
}

function openRenameModal(p: Project): void {
  renamingProject.value = p
  renameValue.value = p.name
  renameError.value = ''
  renameBanner.value = ''
  renameModalOpen.value = true
  renameSnapshot.value = renameValue.value
}

function closeRenameModal(): void {
  if (renameSubmitting.value) return
  renameModalOpen.value = false
  renamingProject.value = null
}

async function handleRenameSubmit(): Promise<void> {
  if (!renameValue.value.trim()) {
    renameError.value = t('projects.errNameEmpty')
    return
  }
  if (!renamingProject.value) return
  renameSubmitting.value = true
  renameBanner.value = ''

  const input: UpdateProjectInput = { name: renameValue.value.trim() }

  try {
    const updated = await updateProject(renamingProject.value.id, input)
    headProbeRevision += 1
    projects.value = projects.value.map((p) => (p.id === updated.id ? updated : p))
    renameModalOpen.value = false
    renamingProject.value = null
  } catch (err) {
    if (err instanceof HttpError) {
      if (err.status === 0) {
        renameBanner.value = t('projects.errNetworkRetry')
      } else {
        renameBanner.value = err.apiError?.message ?? t('projects.renameErrStatus', { status: err.status })
      }
    } else {
      renameBanner.value = t('projects.renameErrRetry')
    }
  } finally {
    renameSubmitting.value = false
  }
}

// ─── delete confirm modal ─────────────────────────────────────────────────────

const deleteModalOpen = ref(false)
const deletingProject = ref<Project | null>(null)
const deleteSubmitting = ref(false)
const deleteBanner = ref('')

// 完整清理:删除前拉「影响预览」,逐项独立勾选(默认全不勾;平台数据必清)。
const purgePreview = ref<PurgePreview | null>(null)
const purgeLoading = ref(false)
const purgeLoadFailed = ref(false)
const purgeChecked = ref<Partial<Record<PurgeItemKey, boolean>>>({})
const purgeResult = ref<PurgeResult | null>(null)

const purgeItems = computed<PurgeItem[]>(() => buildPurgeItems(purgePreview.value))

/** 必清项锁定;依赖项(如容器依赖服务)未勾选时禁用。 */
function purgeItemDisabled(item: PurgeItem): boolean {
  if (item.locked) return true
  if (item.requires) return !purgeChecked.value[item.requires]
  return false
}

function togglePurgeItem(key: PurgeItemKey, checked: boolean): void {
  if (key === 'platform') return
  const next = { ...purgeChecked.value, [key]: checked }
  // 取消「已注册服务」时连带取消「目标机容器」(网关不能指向已删端点)。
  if (key === 'services' && !checked) next.containers = false
  purgeChecked.value = next
}

// 预览请求序号:快速切换删除弹窗(A→B)时,丢弃 A 的晚到响应,避免覆盖 B 的预览。
let purgePreviewSeq = 0

async function loadPurgePreview(id: string): Promise<void> {
  const seq = ++purgePreviewSeq
  purgeLoading.value = true
  purgeLoadFailed.value = false
  purgePreview.value = null
  try {
    const pv = await previewProjectPurge(id)
    if (seq !== purgePreviewSeq) return
    purgePreview.value = pv
  } catch {
    // 预览失败不阻断删除:降级为「仅清理平台数据」。
    if (seq !== purgePreviewSeq) return
    purgeLoadFailed.value = true
  } finally {
    if (seq === purgePreviewSeq) purgeLoading.value = false
  }
}

function openDeleteModal(p: Project): void {
  deletingProject.value = p
  deleteBanner.value = ''
  purgeResult.value = null
  purgeChecked.value = {}
  deleteModalOpen.value = true
  void loadPurgePreview(p.id)
}

/** 关闭并清空弹窗状态(提交中由 closeDeleteModal 拦住);在途预览请求一并作废。 */
function resetDeleteModal(): void {
  purgePreviewSeq += 1
  deleteModalOpen.value = false
  deletingProject.value = null
  purgePreview.value = null
  purgeResult.value = null
  purgeChecked.value = {}
}

function closeDeleteModal(): void {
  if (deleteSubmitting.value) return
  resetDeleteModal()
}

async function confirmDelete(): Promise<void> {
  if (!deletingProject.value) return
  deleteSubmitting.value = true
  deleteBanner.value = ''
  const id = deletingProject.value.id
  const opt = purgeOptionsFrom(purgeChecked.value)

  try {
    const res = await deleteProject(id, opt)
    headProbeRevision += 1
    projects.value = projects.value.filter((p) => p.id !== id)
    if (opt && res) {
      // 有勾选项:展示清理结果明细(已清理 / 已跳过 / 警告),用户确认后再关闭。
      purgeResult.value = res
    } else {
      resetDeleteModal()
    }
  } catch (err) {
    if (err instanceof HttpError) {
      if (err.status === 0) {
        deleteBanner.value = t('projects.errNetworkRetry')
      } else {
        deleteBanner.value = err.apiError?.message ?? t('projects.deleteErrStatus', { status: err.status })
      }
    } else {
      deleteBanner.value = t('projects.deleteErrRetry')
    }
  } finally {
    deleteSubmitting.value = false
  }
}

// ─── manual trigger modal ─────────────────────────────────────────────────────

const triggerModalOpen   = ref(false)
const triggerProject     = ref<Project | null>(null)
const triggerForm        = ref({ branch: '', commit: '' })
const triggerParams      = ref<Record<string, string>>({})
const triggerDefs        = ref<ParamDef[]>([])
const triggerPushed     = ref(false)          // 触发对象是被推送源项目 → 修订/条目选择
const triggerRevisions  = ref<PushedRevision[]>([])
const triggerRevision   = ref('')
const triggerItemSel    = ref<Record<string, boolean>>({})
const triggerBranchError = ref('')
const triggerBanner      = ref('')
const triggerSubmitting  = ref(false)

const triggerSnapshot = ref('')
function triggerEditJson(): string {
  return JSON.stringify({ form: triggerForm.value, params: triggerParams.value })
}
async function requestTriggerClose(): Promise<void> {
  if (triggerEditJson() !== triggerSnapshot.value && !(await confirmDiscard())) return
  closeTriggerModal()
}

function openTriggerModal(p: Project): void {
  triggerProject.value     = p
  triggerForm.value        = { branch: p.defaultBranch || '', commit: '' }
  triggerParams.value      = {}
  triggerDefs.value        = []
  triggerBranchError.value = ''
  triggerBanner.value      = ''
  triggerSubmitting.value  = false
  triggerModalOpen.value   = true
  triggerSnapshot.value    = triggerEditJson()
  const pushed = p.sourceType === 'pushed'
  triggerPushed.value    = pushed
  triggerRevisions.value = []
  triggerRevision.value  = ''
  triggerItemSel.value   = {}
  if (pushed) {
    listPushedRevisions(p.id)
      .then((res) => { triggerRevisions.value = res.items ?? [] })
      .catch(() => { triggerRevisions.value = [] })
  } else {
    void loadBranchOptions(p.id)
  }
  void loadTriggerDefs(p.id)
}

// 类型化运行参数定义(P0):有定义 → 弹窗渲染类型化控件;无 → 回退自由 KV。失败静默(降级)。
async function loadTriggerDefs(projectId: string): Promise<void> {
  try {
    triggerDefs.value = await getParameters(projectId)
  } catch {
    triggerDefs.value = []
  }
}

// 代码管理区(Story 8-18):拉取真实分支/commit 供下拉建议(datalist);未启用/失败 → 静默回退手填。
const branchOptions = ref<GitRef[]>([])
const commitOptions = ref<GitCommit[]>([])
async function loadBranchOptions(projectId: string): Promise<void> {
  branchOptions.value = []
  commitOptions.value = []
  try {
    const refs = await listRefs(projectId)
    branchOptions.value = [...refs.branches, ...refs.tags]
  } catch {
    // 代码管理区未启用(503)或仓库不可达:静默,保持纯文本输入(优雅降级)。
  }
  void loadCommitOptions(projectId, triggerForm.value.branch)
}

// 据当前分支拉最近 commit 供 commit 下拉(分支变化时刷新);失败静默。
let commitLoadSeq = 0
async function loadCommitOptions(projectId: string, ref: string): Promise<void> {
  const seq = ++commitLoadSeq
  try {
    const commits = await listCommits(projectId, ref, 30)
    if (seq === commitLoadSeq) commitOptions.value = commits
  } catch {
    if (seq === commitLoadSeq) commitOptions.value = []
  }
}

/** 当前所选修订(或最新修订)的条目名列表(条目多选候选)。 */
const revisionItems = computed<string[]>(() => {
  const revs = triggerRevisions.value
  if (!triggerRevision.value) return revs.length ? revs[0].items : []
  const hit = revs.find((r) => r.label === triggerRevision.value)
  return hit ? hit.items : []
})

watch(triggerRevision, () => { triggerItemSel.value = {} })

function onTriggerBranchInput(): void {
  triggerBranchError.value = ''
  if (triggerProject.value) void loadCommitOptions(triggerProject.value.id, triggerForm.value.branch)
}

function closeTriggerModal(): void {
  if (triggerSubmitting.value) return
  triggerModalOpen.value = false
  triggerProject.value   = null
}

async function handleTriggerSubmit(): Promise<void> {
  triggerBranchError.value = ''
  triggerBanner.value      = ''

  // 分支可选:留空时后端按项目默认分支解析(项目已知默认分支,不必逼用户填)。
  const branch = triggerForm.value.branch.trim()

  if (!triggerProject.value) return

  // 类型化参数:提交前客户端即时校验(后端仍会再校验一次 422)。
  if (triggerDefs.value.length) {
    const verr = validateParamValues(triggerDefs.value, triggerParams.value)
    if (verr) {
      triggerBanner.value = verr
      return
    }
  }

  triggerSubmitting.value = true

  try {
    const input: TriggerManualInput = {}
    if (branch) input.branch = branch
    const commit = triggerForm.value.commit.trim()
    if (commit) input.commit = commit
    if (Object.keys(triggerParams.value).length) input.params = triggerParams.value
    // 被推送源:部署时选择修订与条目(默认最新修订 / 全部条目)。
    if (triggerPushed.value) {
      if (triggerRevision.value) input.revision = triggerRevision.value
      const items = Object.entries(triggerItemSel.value).filter(([, on]) => on).map(([n]) => n)
      if (items.length) input.items = items
    }

    const run: RunDetail = await triggerManual(triggerProject.value.id, input)
    triggerModalOpen.value = false
    triggerProject.value   = null
    void router.push(`/runs/${run.id}`)
  } catch (err) {
    if (err instanceof HttpError) {
      if (err.status === 0) {
        triggerBanner.value = t('projects.errNetwork')
      } else if (err.status === 404) {
        triggerBanner.value = t('projects.triggerErrNotFound')
      } else {
        triggerBanner.value = err.apiError?.message ?? t('projects.triggerErrStatus', { status: err.status })
      }
    } else {
      triggerBanner.value = t('projects.triggerErrRetry')
    }
  } finally {
    triggerSubmitting.value = false
  }
}

// ─── helpers ──────────────────────────────────────────────────────────────────

function relativeTime(isoStr: string): string {
  const diff = Date.now() - new Date(isoStr).getTime()
  const s = Math.floor(diff / 1000)
  if (s < 60) return t('time.justNow')
  const m = Math.floor(s / 60)
  if (m < 60) return t('time.minAgo', { n: m })
  const h = Math.floor(m / 60)
  if (h < 24) return t('time.hourAgo', { n: h })
  const d = Math.floor(h / 24)
  return t('time.dayAgo', { n: d })
}

// Status pill config — keyed by the backend run-status vocabulary, no substitutes
type StatusConfig = { dot: string; bg: string; border: string; text: string; pulse: boolean }

const STATUS_CONFIG: Record<RunStatus, StatusConfig> = {
  success:          { dot: 'var(--color-green)',  bg: 'var(--color-green-soft)',  border: 'transparent',               text: 'var(--color-green)',  pulse: false },
  failed:           { dot: 'var(--color-red)',    bg: 'var(--color-red-soft)',    border: 'var(--color-red-line)',   text: 'var(--color-red)',    pulse: false },
  running:          { dot: 'var(--color-amber)',  bg: 'var(--color-amber-soft)',  border: 'transparent',               text: 'var(--color-amber)',  pulse: true  },
  waiting_approval: { dot: 'var(--color-amber)',  bg: 'var(--color-amber-soft)',  border: 'var(--color-amber-line)',  text: 'var(--color-amber)',  pulse: true  },
  partial_failed:   { dot: 'var(--color-red)',    bg: 'var(--color-red-soft)',    border: 'var(--color-red-line)',   text: 'var(--color-red)',    pulse: false },
  rejected:         { dot: 'var(--color-red)',    bg: 'var(--color-red-soft)',    border: 'var(--color-red-line)',   text: 'var(--color-red)',    pulse: false },
  rolled_back:      { dot: 'var(--color-amber)',  bg: 'var(--color-amber-soft)',  border: 'var(--color-amber-line)',  text: 'var(--color-amber)',  pulse: false },
  queued:           { dot: 'var(--color-faint)',  bg: 'var(--color-card-2)',      border: 'var(--color-border-strong)', text: 'var(--color-dim)', pulse: false },
}
</script>

<template>
  <div class="projects-root">
    <!-- ─── Page header ─────────────────────────────────────────────────── -->
    <header class="page-header">
      <div class="page-header-text">
        <h1 class="page-title">{{ t('projects.title') }}</h1>
        <p class="page-sub">{{ t('projects.subtitle') }}</p>
      </div>
      <div class="page-header-actions">
        <button class="btn-secondary" @click="showAi = true">
          {{ t('opsChat.projectAssistant') }}
        </button>
        <button
          class="btn-primary"
          :disabled="loadState === 'loading'"
          @click="openCreateModal"
        >
          <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" aria-hidden="true">
            <path d="M12 5v14M5 12h14"/>
          </svg>
          {{ t('projects.newProject') }}
        </button>
      </div>
    </header>

    <!-- ─── Load error banner ────────────────────────────────────────────── -->
    <div
      v-if="loadState === 'error'"
      class="banner banner--error"
      role="alert"
    >
      <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
        <circle cx="12" cy="12" r="9"/><path d="M12 8v4M12 16h.01"/>
      </svg>
      <span>{{ loadError }}</span>
      <button class="banner-retry" @click="loadProjects">↻ {{ t('projects.retry') }}</button>
    </div>

    <!-- ─── Search + Filter toolbar ─────────────────────────────────────── -->
    <div
      v-if="loadState === 'idle' && projects.length > 0"
      class="toolbar"
      role="search"
      :aria-label="t('projects.searchFilterAria')"
    >
      <!-- Search box -->
      <div class="search-wrap">
        <svg class="search-icon" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
          <circle cx="11" cy="11" r="7"/><path d="m21 21-4.35-4.35"/>
        </svg>
        <input
          v-model="searchQuery"
          type="search"
          class="search-input"
          :placeholder="t('projects.searchPlaceholder')"
          :aria-label="t('projects.searchAria')"
        />
      </div>

      <!-- Status filter -->
      <div class="filter-tabs" role="group" :aria-label="t('projects.statusFilterAria')">
        <button
          v-for="opt in STATUS_OPTIONS"
          :key="opt.value"
          type="button"
          class="filter-tab"
          :class="{ 'filter-tab--active': statusFilter === opt.value }"
          @click="statusFilter = opt.value"
        >
          {{ opt.label }}
        </button>
      </div>
    </div>

    <!-- ─── Loading skeleton ─────────────────────────────────────────────── -->
    <template v-if="loadState === 'loading'">
      <div class="project-grid" aria-busy="true" :aria-label="t('projects.loading')">
        <div
          v-for="i in 6"
          :key="i"
          class="skel-card"
          aria-hidden="true"
        >
          <div class="skel skel--name" />
          <div class="skel skel--url" />
          <div class="skel skel--tag" />
          <div class="skel skel--meta" />
        </div>
      </div>
    </template>

    <!-- ─── Empty state ──────────────────────────────────────────────────── -->
    <template v-else-if="loadState === 'idle' && projects.length === 0">
      <div class="empty-state" role="status">
        <div class="empty-icon" aria-hidden="true">
          <svg width="26" height="26" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6">
            <path d="M14.5 9.5 21 3M21 3h-5M21 3v5"/>
            <path d="M10 14a5 5 0 1 1-7 4.6"/>
          </svg>
        </div>
        <p class="empty-label">{{ t('projects.emptyTitle') }}</p>
        <p class="empty-hint">{{ t('projects.emptyHint') }}</p>
        <button class="btn-primary" @click="openCreateModal">
          <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" aria-hidden="true">
            <path d="M12 5v14M5 12h14"/>
          </svg>
          {{ t('projects.newProject') }}
        </button>
      </div>
    </template>

    <!-- ─── Empty search result ──────────────────────────────────────────── -->
    <template v-else-if="loadState === 'idle' && filteredProjects.length === 0">
      <div class="empty-state" role="status">
        <div class="empty-icon" aria-hidden="true">
          <svg width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6">
            <circle cx="11" cy="11" r="7"/><path d="m21 21-4.35-4.35"/>
          </svg>
        </div>
        <p class="empty-label">{{ t('projects.noMatchTitle') }}</p>
        <p class="empty-hint">{{ t('projects.noMatchHint') }}</p>
        <button
          class="btn-secondary"
          @click="searchQuery = ''; statusFilter = 'all'"
        >{{ t('projects.clearFilter') }}</button>
      </div>
    </template>

    <!-- ─── Project grid ─────────────────────────────────────────────────── -->
    <template v-else-if="loadState === 'idle'">
      <p class="result-count" aria-live="polite">
        {{ t('projects.resultCount', { n: filteredProjects.length }) }}
        <template v-if="searchQuery || statusFilter !== 'all'">
          {{ t('projects.resultCountTotal', { total: projects.length }) }}
        </template>
      </p>

      <ul class="project-grid" role="list">
        <li
          v-for="project in filteredProjects"
          :key="project.id"
          class="project-card"
        >
          <!-- Card header: name + status badge -->
          <div class="card-header">
            <div class="project-icon" aria-hidden="true">
              <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9">
                <path d="M14.5 9.5 21 3M21 3h-5M21 3v5"/>
                <path d="M10 14a5 5 0 1 1-7 4.6"/>
              </svg>
            </div>
            <h2 class="project-name" :title="project.name">{{ project.name }}</h2>

            <!-- 被推送源徽标:集群对端推送自动创建的项目(无 git 仓库) -->
            <span
              v-if="project.sourceType === 'pushed'"
              class="pushed-badge"
              :title="t('projects.pushedBadgeHint')"
            >{{ t('projects.pushedBadge') }}</span>

            <!-- 「有新提交」徽标:运行分支 HEAD 与上次运行的 commit 不同(后端异步探测,仅 true 显示) -->
            <span
              v-if="project.hasNewCommits"
              class="new-commits-badge"
              :title="t('projects.newCommitsHint', { branch: project.lastRunBranch || project.defaultBranch })"
            >{{ t('projects.newCommitsBadge') }}</span>

            <!-- Status badge: only if we have a run status -->
            <div
              v-if="project.lastRunStatus"
              class="status-pill"
              :style="{
                background: STATUS_CONFIG[project.lastRunStatus].bg,
                border: `1px solid ${STATUS_CONFIG[project.lastRunStatus].border}`,
                color: STATUS_CONFIG[project.lastRunStatus].text,
              }"
              :aria-label="t('projects.runStatusAria', { status: runStatusLabel(project.lastRunStatus) })"
            >
              <span
                class="status-dot"
                :class="{ 'status-dot--pulse': STATUS_CONFIG[project.lastRunStatus].pulse }"
                :style="{ background: STATUS_CONFIG[project.lastRunStatus].dot }"
                aria-hidden="true"
              />
              {{ runStatusLabel(project.lastRunStatus) }}
            </div>
          </div>

          <!-- Registered services: every binding is listed (FQDN for http, gateway port for tcp) -->
          <div class="card-services">
            <template v-if="project.serviceRegs && project.serviceRegs.length > 0">
              <div
                v-for="reg in project.serviceRegs"
                :key="reg.id"
                class="service-reg-row"
              >
                <svg width="11" height="11" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
                  <circle cx="12" cy="12" r="10"/>
                  <line x1="2" y1="12" x2="22" y2="12"/>
                  <path d="M12 2a15.3 15.3 0 0 1 4 10 15.3 15.3 0 0 1-4 10 15.3 15.3 0 0 1-4-10 15.3 15.3 0 0 1 4-10z"/>
                </svg>
                <a
                  v-if="reg.protocol === 'http'"
                  class="service-reg-url mono"
                  :href="`https://${reg.fqdn}`"
                  target="_blank"
                  rel="noopener noreferrer"
                  :title="reg.fqdn"
                >{{ reg.fqdn }}</a>
                <span
                  v-else
                  class="service-reg-url mono"
                  :title="reg.name"
                >:{{ reg.tcpListenPort }}</span>
              </div>
            </template>
            <div v-else class="service-reg-row">
              <svg width="11" height="11" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
                <circle cx="12" cy="12" r="10"/>
                <line x1="2" y1="12" x2="22" y2="12"/>
                <path d="M12 2a15.3 15.3 0 0 1 4 10 15.3 15.3 0 0 1-4 10 15.3 15.3 0 0 1-4-10 15.3 15.3 0 0 1 4-10z"/>
              </svg>
              <span class="meta-empty">{{ t('projects.noServiceReg') }}</span>
            </div>
          </div>

          <!-- Divider -->
          <div class="card-divider" aria-hidden="true" />

          <!-- Last run: empty placeholder or status + time -->
          <div class="card-meta-row">
            <span class="meta-label">{{ t('projects.lastRun') }}</span>
            <span
              v-if="!project.lastRunStatus"
              class="meta-empty"
            >{{ t('projects.noRun') }}</span>
            <span
              v-else
              class="meta-value"
              :title="project.lastRunAt || undefined"
              :style="{ color: STATUS_CONFIG[project.lastRunStatus].text }"
            >{{ runStatusLabel(project.lastRunStatus) }}<template v-if="project.lastRunAt"> · {{ relativeTime(project.lastRunAt) }}</template></span>
          </div>

          <!-- Credential reference: display name + masked, never plaintext -->
          <div class="card-meta-row">
            <span class="meta-label">{{ t('projects.credential') }}</span>
            <span class="meta-value meta-value--mono" :title="t('projects.credentialRefTitle')">
              {{ project.credentialName || '—' }}
            </span>
          </div>

          <!-- Card footer: updatedAt + actions -->
          <div class="card-footer">
            <span class="card-time" :title="project.updatedAt">
              {{ t('projects.updatedAt', { time: relativeTime(project.updatedAt) }) }}
            </span>

            <div class="card-actions">
              <!-- Manual trigger / Run -->
              <button
                class="action-btn action-btn--run"
                :title="t('projects.actionRunTitle', { name: project.name })"
                :aria-label="t('projects.actionRunAria', { name: project.name })"
                @click.stop="openTriggerModal(project)"
              >
                <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
                  <polygon points="5 3 19 12 5 21 5 3" fill="currentColor" stroke="none"/>
                </svg>
              </button>

              <!-- Rename -->
              <button
                class="action-btn"
                :title="t('projects.actionRenameTitle', { name: project.name })"
                :aria-label="t('projects.actionRenameAria', { name: project.name })"
                @click="openRenameModal(project)"
              >
                <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9">
                  <path d="M11 4H4a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2v-7"/>
                  <path d="M18.5 2.5a2.121 2.121 0 0 1 3 3L12 15l-4 1 1-4 9.5-9.5z"/>
                </svg>
              </button>

              <!-- Code browse (Story 7-4: read-only source viewer, FR-4) -->
              <button
                class="action-btn"
                :title="t('projects.actionCodeTitle', { name: project.name })"
                :aria-label="t('projects.actionCodeAria', { name: project.name })"
                @click="goToCode(project.id)"
              >
                <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                  <polyline points="16 18 22 12 16 6"/>
                  <polyline points="8 6 2 12 8 18"/>
                </svg>
              </button>

              <!-- Configure → triggers page (Story 2.3; will be extended to 4-tab editor in 2-2) -->
              <button
                class="action-btn"
                :title="t('projects.actionPipelineTitle', { name: project.name })"
                :aria-label="t('projects.actionPipelineAria', { name: project.name })"
                @click="goToPipeline(project.id)"
              >
                <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9">
                  <circle cx="12" cy="12" r="3"/>
                  <path d="M19.07 4.93a10 10 0 1 1-14.14 0"/>
                  <path d="M12 2v4M12 18v4M4.93 4.93 7.76 7.76M16.24 16.24l2.83 2.83"/>
                </svg>
              </button>

              <!-- Delete -->
              <button
                class="action-btn action-btn--danger"
                :title="t('projects.actionDeleteTitle', { name: project.name })"
                :aria-label="t('projects.actionDeleteAria', { name: project.name })"
                @click="openDeleteModal(project)"
              >
                <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9">
                  <path d="M3 6h18M19 6l-1 14a2 2 0 0 1-2 2H8a2 2 0 0 1-2-2L5 6"/>
                  <path d="M8 6V4a1 1 0 0 1 1-1h6a1 1 0 0 1 1 1v2"/>
                </svg>
              </button>
            </div>
          </div>
        </li>
      </ul>
    </template>
  </div>

  <!-- ═══════════════════════════════════════════════════════════════════════
       Manual trigger modal
  ════════════════════════════════════════════════════════════════════════ -->
  <Teleport to="body">
    <div
      v-if="triggerModalOpen && triggerProject"
      class="modal-scrim"
      role="dialog"
      :aria-label="t('projects.triggerDialogAria', { name: triggerProject.name })"
      aria-modal="true"
      @keydown.esc="requestTriggerClose"
    >
      <div class="modal modal--sm">
        <!-- Header -->
        <div class="modal-head">
          <div class="modal-icon modal-icon--run" aria-hidden="true">
            <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7">
              <polygon points="5 3 19 12 5 21 5 3" fill="currentColor" stroke="none"/>
            </svg>
          </div>
          <div>
            <h3 class="modal-title">{{ t('projects.triggerTitle') }}</h3>
            <p class="modal-sub">{{ t('projects.triggerSub', { name: triggerProject.name }) }}</p>
          </div>
          <button
            class="modal-close"
            :aria-label="t('projects.closeDialog')"
            :disabled="triggerSubmitting"
            @click="requestTriggerClose"
          >
            <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
              <path d="M18 6 6 18M6 6l12 12"/>
            </svg>
          </button>
        </div>

        <!-- Error banner -->
        <div
          v-if="triggerBanner"
          class="banner banner--error modal-banner"
          role="alert"
        >
          <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
            <circle cx="12" cy="12" r="9"/><path d="M12 8v4M12 16h.01"/>
          </svg>
          {{ triggerBanner }}
        </div>

        <form
          class="modal-form"
          novalidate
          @submit.prevent="handleTriggerSubmit"
        >
          <!-- Branch(仅 git 项目;被推送源项目无分支) -->
          <div v-if="!triggerPushed" class="field">
            <label class="field-label" for="trigger-branch">
              {{ t('projects.branch') }}
              <span class="field-hint-inline">{{ t('projects.branchHint') }}</span>
            </label>
            <input
              id="trigger-branch"
              v-model="triggerForm.branch"
              class="field-input field-input--mono"
              :class="{ 'field-input--error': triggerBranchError }"
              type="text"
              placeholder="master"
              autocomplete="off"
              list="trigger-branch-options"
              :disabled="triggerSubmitting"
              :aria-invalid="triggerBranchError ? 'true' : undefined"
              :aria-describedby="triggerBranchError ? 'trigger-branch-err' : undefined"
              @input="onTriggerBranchInput"
            />
            <!-- 代码管理区:真实分支/tag 下拉建议(空则纯文本输入,优雅降级) -->
            <datalist id="trigger-branch-options">
              <option v-for="r in branchOptions" :key="r.name" :value="r.name" />
            </datalist>
            <span
              v-if="triggerBranchError"
              id="trigger-branch-err"
              class="field-error"
              role="alert"
            >{{ triggerBranchError }}</span>
          </div>

          <!-- Commit (optional; 仅 git 项目) -->
          <div v-if="!triggerPushed" class="field">
            <label class="field-label" for="trigger-commit">
              {{ t('projects.commit') }}
              <span class="field-hint-inline">{{ t('projects.commitHint') }}</span>
            </label>
            <input
              id="trigger-commit"
              v-model="triggerForm.commit"
              class="field-input field-input--mono"
              type="text"
              :placeholder="t('projects.commitPlaceholder')"
              autocomplete="off"
              list="trigger-commit-options"
              :disabled="triggerSubmitting"
            />
            <!-- 代码管理区:当前分支最近 commit 下拉建议(短 sha — 首行说明) -->
            <datalist id="trigger-commit-options">
              <option v-for="c in commitOptions" :key="c.sha" :value="c.short">{{ c.subject }}</option>
            </datalist>
          </div>

          <!-- Pushed source · 部署时选择修订与条目(空 = 最新修订 / 全部条目) -->
          <div v-if="triggerPushed" class="field">
            <label class="field-label" for="trigger-revision">
              {{ t('projects.pushedRevision') }}
              <span class="field-hint-inline">{{ t('projects.pushedRevisionHint') }}</span>
            </label>
            <select
              id="trigger-revision"
              v-model="triggerRevision"
              class="field-input"
              :disabled="triggerSubmitting"
            >
              <option value="">{{ t('projects.pushedRevisionLatest') }}</option>
              <option v-for="r in triggerRevisions" :key="r.id" :value="r.label">
                {{ r.label }} · {{ r.items.length }} {{ t('projects.pushedItemsUnit') }}
              </option>
            </select>
          </div>
          <div v-if="triggerPushed && revisionItems.length" class="field">
            <label class="field-label">{{ t('projects.pushedItems') }}
              <span class="field-hint-inline">{{ t('projects.pushedItemsHint') }}</span>
            </label>
            <div class="pushed-items">
              <label v-for="name in revisionItems" :key="name" class="pushed-item">
                <input v-model="triggerItemSel[name]" type="checkbox" :disabled="triggerSubmitting" />
                <span class="field-input--mono">{{ name }}</span>
              </label>
            </div>
          </div>

          <!-- Parameters · 有类型化定义(P0)→ 渲染类型化控件;无 → 自由 KV(Story 8-11) -->
          <div class="field">
            <label class="field-label">
              {{ t('projects.params') }}
              <span class="field-hint-inline">{{ triggerDefs.length ? t('projects.paramsHintTyped') : t('projects.paramsHintFree') }}</span>
            </label>
            <TypedRunParams
              v-if="triggerDefs.length"
              :key="`typed-${triggerProject.id}`"
              :defs="triggerDefs"
              v-model="triggerParams"
            />
            <RunParamsEditor
              v-else
              :key="triggerProject.id"
              v-model="triggerParams"
              :disabled="triggerSubmitting"
            />
          </div>

          <!-- Footer -->
          <div class="modal-footer">
            <button
              type="button"
              class="btn-secondary"
              :disabled="triggerSubmitting"
              @click="requestTriggerClose"
            >{{ t('projects.cancel') }}</button>
            <button
              type="submit"
              class="btn-run"
              :disabled="triggerSubmitting"
              :aria-busy="triggerSubmitting"
            >
              <span v-if="triggerSubmitting" class="spinner" aria-hidden="true" />
              <svg v-else width="13" height="13" viewBox="0 0 24 24" fill="none" aria-hidden="true">
                <polygon points="5 3 19 12 5 21 5 3" fill="currentColor"/>
              </svg>
              {{ triggerSubmitting ? t('projects.triggering') : t('projects.runNow') }}
            </button>
          </div>
        </form>
      </div>
    </div>
  </Teleport>

  <!-- ═══════════════════════════════════════════════════════════════════════
       New project modal
  ════════════════════════════════════════════════════════════════════════ -->
  <Teleport to="body">
    <div
      v-if="createModalOpen"
      class="modal-scrim"
      role="dialog"
      :aria-label="t('projects.newProject')"
      aria-modal="true"
      @keydown.esc="requestCreateClose"
    >
      <div class="modal">
        <!-- Header -->
        <div class="modal-head">
          <div class="modal-icon" aria-hidden="true">
            <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7">
              <path d="M14.5 9.5 21 3M21 3h-5M21 3v5"/>
              <path d="M10 14a5 5 0 1 1-7 4.6"/>
            </svg>
          </div>
          <div>
            <h3 class="modal-title">{{ t('projects.newProject') }}</h3>
            <p class="modal-sub">{{ t('projects.createSub') }}</p>
          </div>
          <button
            class="modal-close"
            :aria-label="t('projects.closeDialog')"
            :disabled="createSubmitting"
            @click="requestCreateClose"
          >
            <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
              <path d="M18 6 6 18M6 6l12 12"/>
            </svg>
          </button>
        </div>

        <!-- Error banner -->
        <div
          v-if="createBanner"
          class="banner banner--error modal-banner"
          role="alert"
        >
          <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
            <circle cx="12" cy="12" r="9"/><path d="M12 8v4M12 16h.01"/>
          </svg>
          {{ createBanner }}
        </div>

        <form
          class="modal-form"
          novalidate
          @submit.prevent="handleCreateSubmit"
        >
          <!-- Project name -->
          <div class="field">
            <label class="field-label" for="proj-name">{{ t('projects.fieldName') }}</label>
            <input
              id="proj-name"
              v-model="createForm.name"
              class="field-input"
              :class="{ 'field-input--error': createErrors.name }"
              type="text"
              :placeholder="t('projects.fieldNamePlaceholder')"
              autocomplete="off"
              :disabled="createSubmitting"
              :aria-invalid="createErrors.name ? 'true' : undefined"
              :aria-describedby="createErrors.name ? 'proj-name-err' : undefined"
              @input="createErrors.name = ''"
            />
            <span v-if="createErrors.name" id="proj-name-err" class="field-error" role="alert">{{ createErrors.name }}</span>
          </div>

          <!-- Repo URL -->
          <div class="field">
            <label class="field-label" for="proj-repo">{{ t('projects.fieldRepo') }}</label>
            <input
              id="proj-repo"
              v-model="createForm.repoUrl"
              class="field-input field-input--mono"
              :class="{ 'field-input--error': createErrors.repoUrl }"
              type="url"
              placeholder="https://gitee.com/your-org/repo.git"
              autocomplete="off"
              :disabled="createSubmitting"
              :aria-invalid="createErrors.repoUrl ? 'true' : undefined"
              :aria-describedby="createErrors.repoUrl ? 'proj-repo-err' : undefined"
              @input="createErrors.repoUrl = ''; testState = 'idle'"
            />
            <span v-if="createErrors.repoUrl" id="proj-repo-err" class="field-error" role="alert">{{ createErrors.repoUrl }}</span>
          </div>

          <!-- Credential dropdown — Git credentials supported by project clone, masked display -->
          <div class="field">
            <label class="field-label" for="proj-cred">
              {{ t('projects.credential') }}
              <span class="field-hint-inline">{{ t('projects.fieldCredHint') }}</span>
            </label>
            <CredentialSelect
              input-id="proj-cred"
              v-model="createForm.credentialId"
              :credentials="gitCredentials"
              :loading="credentialsLoading"
              :disabled="createSubmitting"
              :has-error="Boolean(createErrors.credentialId)"
              :placeholder="t('projects.credSelect')"
              :loading-label="t('projects.credLoading')"
              :empty-label="t('projects.credSelect')"
              :type-labels="credentialTypeLabels"
              @change="createErrors.credentialId = ''; testState = 'idle'"
            />
            <button
              type="button"
              class="btn-ghost credential-create-toggle"
              :disabled="createSubmitting || inlineCredentialSubmitting"
              @click="inlineCredentialOpen = !inlineCredentialOpen; clearInlineCredentialErrors()"
            >
              {{ inlineCredentialOpen ? t('projects.inlineCredCancel') : t('projects.inlineCredNew') }}
            </button>
            <span v-if="createErrors.credentialId" id="proj-cred-err" class="field-error" role="alert">{{ createErrors.credentialId }}</span>
            <span
              v-if="!credentialsLoading && gitCredentials.length === 0"
              class="field-hint"
            >
              {{ t('projects.credEmptyPre') }}
              <a href="/settings/vault" class="link">{{ t('projects.credVaultLink') }}</a>
              {{ t('projects.credEmptyPost') }}
            </span>
          </div>

          <div v-if="inlineCredentialOpen" class="inline-credential-panel">
            <div class="inline-credential-title">{{ t('projects.inlineCredTitle') }}</div>
            <div v-if="inlineCredentialBanner" class="field-error" role="alert">{{ inlineCredentialBanner }}</div>
            <div class="field">
              <span class="field-label">{{ t('settingsVault.fieldType') }}</span>
              <div class="inline-credential-types" role="group" :aria-label="t('settingsVault.credentialTypeAria')">
                <button
                  v-for="type in (['git_token', 'git_http', 'ssh_key'] as CredentialType[])"
                  :key="type"
                  type="button"
                  class="inline-credential-type"
                  :class="{ 'inline-credential-type--active': inlineCredentialForm.type === type }"
                  :disabled="inlineCredentialSubmitting"
                  @click="onInlineTypeChange(type)"
                >{{ credentialTypeLabels[type] }}</button>
              </div>
              <span class="field-hint">{{ inlineCredentialTypeDescriptions[inlineCredentialForm.type] }}</span>
            </div>
            <div class="field">
              <label class="field-label" for="inline-cred-name">{{ t('projects.inlineCredName') }}</label>
              <input
                id="inline-cred-name"
                v-model="inlineCredentialForm.name"
                class="field-input"
                :class="{ 'field-input--error': inlineCredentialErrors.name }"
                type="text"
                :placeholder="t('projects.inlineCredNamePlaceholder')"
                :disabled="inlineCredentialSubmitting"
                @input="inlineCredentialErrors.name = ''"
              />
              <span v-if="inlineCredentialErrors.name" class="field-error" role="alert">{{ inlineCredentialErrors.name }}</span>
            </div>
            <div v-if="inlineCredentialForm.type !== 'ssh_key'" class="field">
              <label class="field-label" for="inline-cred-username">
                {{ t('projects.inlineCredUsername') }}
                <span class="field-optional">{{ inlineCredentialForm.type === 'git_http' ? '' : t('settingsVault.optional') }}</span>
              </label>
              <input
                id="inline-cred-username"
                v-model="inlineCredentialForm.username"
                class="field-input"
                :class="{ 'field-input--error': inlineCredentialErrors.username }"
                type="text"
                :placeholder="t('projects.inlineCredUsernamePlaceholder')"
                :disabled="inlineCredentialSubmitting"
                autocomplete="username"
                @input="inlineCredentialErrors.username = ''"
              />
              <span v-if="inlineCredentialErrors.username" class="field-error" role="alert">{{ inlineCredentialErrors.username }}</span>
            </div>
            <!-- SSH 私钥:认证用户名由仓库地址决定(git@host:path 中的 git),不收集用户名,
                 避免误填平台账号名导致服务端拒绝(Codeup/Gitee 等 SSH 登录用户固定为 git)。 -->
            <div v-else class="field">
              <span class="field-hint">{{ t('projects.inlineCredUsernameSshHint') }}</span>
            </div>
            <div class="field">
              <label class="field-label" for="inline-cred-secret">{{ t('projects.inlineCredSecret') }}</label>
              <!-- SSH 私钥是多行 PEM/OpenSSH 文本:必须用 textarea,单行 <input> 会按 HTML 规范清除换行
                   → 私钥结构破坏、解析失败。令牌/密码仍用 password input(掩码输入)。 -->
              <textarea
                v-if="inlineCredentialForm.type === 'ssh_key'"
                id="inline-cred-secret"
                v-model="inlineCredentialForm.secret"
                class="field-input field-input--mono"
                :class="{ 'field-input--error': inlineCredentialErrors.secret }"
                rows="6"
                :placeholder="t('settingsVault.secretPlaceholderSshKey')"
                :disabled="inlineCredentialSubmitting"
                :aria-invalid="inlineCredentialErrors.secret ? 'true' : undefined"
                @input="inlineCredentialErrors.secret = ''"
              />
              <input
                v-else
                id="inline-cred-secret"
                v-model="inlineCredentialForm.secret"
                class="field-input"
                :class="{ 'field-input--error': inlineCredentialErrors.secret }"
                type="password"
                :placeholder="t('projects.inlineCredSecretPlaceholder')"
                :disabled="inlineCredentialSubmitting"
                autocomplete="new-password"
                @input="inlineCredentialErrors.secret = ''"
              />
              <span class="field-hint">{{ t('projects.inlineCredSecretHint') }}</span>
              <span v-if="inlineCredentialErrors.secret" class="field-error" role="alert">{{ inlineCredentialErrors.secret }}</span>
            </div>
            <button
              type="button"
              class="btn-secondary inline-credential-submit"
              :disabled="inlineCredentialSubmitting"
              @click="handleInlineCredentialSubmit"
            >{{ inlineCredentialSubmitting ? t('projects.inlineCredCreating') : t('projects.inlineCredCreate') }}</button>
          </div>

          <!-- Default branch (optional) -->
          <div class="field">
            <label class="field-label" for="proj-branch">
              {{ t('projects.fieldDefaultBranch') }}
              <span class="field-hint-inline">{{ t('projects.fieldDefaultBranchHint') }}</span>
            </label>
            <input
              id="proj-branch"
              v-model="createForm.defaultBranch"
              class="field-input field-input--mono"
              type="text"
              placeholder="master"
              autocomplete="off"
              :disabled="createSubmitting"
            />
          </div>

          <!-- Test clone — left-bottom, separated from primary actions -->
          <div class="test-clone-row">
            <button
              type="button"
              class="btn-ghost"
              :disabled="createSubmitting || testState === 'testing'"
              :aria-busy="testState === 'testing'"
              @click="handleTestClone"
            >
              <span v-if="testState === 'testing'" class="spinner spinner--dim" aria-hidden="true" />
              <svg v-else width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
                <path d="M5 12.55a11 11 0 0 1 14.08 0"/>
                <path d="M1.42 9a16 16 0 0 1 21.16 0"/>
                <path d="M8.53 16.11a6 6 0 0 1 6.95 0"/>
                <circle cx="12" cy="20" r="1" fill="currentColor"/>
              </svg>
              {{ testState === 'testing' ? t('projects.testing') : t('projects.testConnection') }}
            </button>

            <!-- Test result inline -->
            <div
              v-if="testState === 'ok'"
              class="test-result test-result--ok"
              role="status"
              aria-live="polite"
            >
              <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" aria-hidden="true">
                <path d="M20 6 9 17l-5-5"/>
              </svg>
              {{ t('projects.testOk') }}
              <span v-if="testDetectedBranch" class="test-branch mono">{{ t('projects.testDetectedBranch', { branch: testDetectedBranch }) }}</span>
            </div>

            <div
              v-else-if="testState === 'error'"
              class="test-result test-result--error"
              role="alert"
              aria-live="assertive"
            >
              <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
                <circle cx="12" cy="12" r="9"/><path d="M12 8v4M12 16h.01"/>
              </svg>
              {{ testError }}
            </div>
          </div>

          <!-- Modal footer -->
          <div class="modal-footer">
            <button
              type="button"
              class="btn-secondary"
              :disabled="createSubmitting"
              @click="requestCreateClose"
            >{{ t('projects.cancel') }}</button>
            <button
              type="submit"
              class="btn-primary"
              :disabled="createSubmitting"
              :aria-busy="createSubmitting"
            >
              <span v-if="createSubmitting" class="spinner" aria-hidden="true" />
              {{ createSubmitting ? t('projects.creating') : t('projects.createSubmit') }}
            </button>
          </div>
        </form>
      </div>
    </div>
  </Teleport>

  <!-- ═══════════════════════════════════════════════════════════════════════
       Rename modal
  ════════════════════════════════════════════════════════════════════════ -->
  <Teleport to="body">
    <div
      v-if="renameModalOpen && renamingProject"
      class="modal-scrim"
      role="dialog"
      :aria-label="t('projects.renameTitle')"
      aria-modal="true"
      @keydown.esc="requestRenameClose"
    >
      <div class="modal modal--sm">
        <div class="modal-head">
          <div class="modal-icon" aria-hidden="true">
            <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7">
              <path d="M11 4H4a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2v-7"/>
              <path d="M18.5 2.5a2.121 2.121 0 0 1 3 3L12 15l-4 1 1-4 9.5-9.5z"/>
            </svg>
          </div>
          <div>
            <h3 class="modal-title">{{ t('projects.renameTitle') }}</h3>
            <p class="modal-sub">{{ t('projects.renameSub') }}</p>
          </div>
          <button
            class="modal-close"
            :aria-label="t('projects.closeDialog')"
            :disabled="renameSubmitting"
            @click="requestRenameClose"
          >
            <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
              <path d="M18 6 6 18M6 6l12 12"/>
            </svg>
          </button>
        </div>

        <div
          v-if="renameBanner"
          class="banner banner--error modal-banner"
          role="alert"
        >
          <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
            <circle cx="12" cy="12" r="9"/><path d="M12 8v4M12 16h.01"/>
          </svg>
          {{ renameBanner }}
        </div>

        <form
          class="modal-form"
          novalidate
          @submit.prevent="handleRenameSubmit"
        >
          <div class="field">
            <label class="field-label" for="rename-input">{{ t('projects.fieldName') }}</label>
            <input
              id="rename-input"
              v-model="renameValue"
              class="field-input"
              :class="{ 'field-input--error': renameError }"
              type="text"
              autocomplete="off"
              :disabled="renameSubmitting"
              :aria-invalid="renameError ? 'true' : undefined"
              :aria-describedby="renameError ? 'rename-err' : undefined"
              @input="renameError = ''"
            />
            <span v-if="renameError" id="rename-err" class="field-error" role="alert">{{ renameError }}</span>
          </div>

          <div class="modal-footer">
            <button
              type="button"
              class="btn-secondary"
              :disabled="renameSubmitting"
              @click="requestRenameClose"
            >{{ t('projects.cancel') }}</button>
            <button
              type="submit"
              class="btn-primary"
              :disabled="renameSubmitting"
              :aria-busy="renameSubmitting"
            >
              <span v-if="renameSubmitting" class="spinner" aria-hidden="true" />
              {{ renameSubmitting ? t('projects.saving') : t('projects.save') }}
            </button>
          </div>
        </form>
      </div>
    </div>
  </Teleport>

  <!-- ═══════════════════════════════════════════════════════════════════════
       Delete confirm modal
  ════════════════════════════════════════════════════════════════════════ -->
  <Teleport to="body">
    <div
      v-if="deleteModalOpen && deletingProject"
      class="modal-scrim"
      role="dialog"
      :aria-label="t('projects.deleteDialogAria')"
      aria-modal="true"
      @keydown.esc="closeDeleteModal"
    >
      <div class="modal modal--sm">
        <div class="modal-head">
          <div class="modal-icon modal-icon--danger" aria-hidden="true">
            <svg width="17" height="17" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7">
              <path d="M3 6h18M19 6l-1 14a2 2 0 0 1-2 2H8a2 2 0 0 1-2-2L5 6"/>
              <path d="M8 6V4a1 1 0 0 1 1-1h6a1 1 0 0 1 1 1v2"/>
            </svg>
          </div>
          <div>
            <h3 class="modal-title">{{ t('projects.deleteTitle') }}</h3>
            <p class="modal-sub">{{ t('projects.deleteSub') }}</p>
          </div>
          <button
            class="modal-close"
            :aria-label="t('projects.closeDialog')"
            :disabled="deleteSubmitting"
            @click="closeDeleteModal"
          >
            <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
              <path d="M18 6 6 18M6 6l12 12"/>
            </svg>
          </button>
        </div>

        <div class="modal-body">
          <p class="delete-confirm-text">
            {{ t('projects.deleteConfirmPre') }}
            <strong class="delete-name">{{ deletingProject.name }}</strong>
            {{ t('projects.deleteConfirmPost') }}
          </p>

          <!-- 结果视图:勾选了额外清理项时展示已清理 / 已跳过 / 警告 -->
          <div v-if="purgeResult" class="purge-result">
            <p class="purge-result-title">{{ t('projects.purgeResultTitle') }}</p>
            <ul class="purge-result-list">
              <li v-for="(name, i) in purgeResult.cleaned.services" :key="`svc-${i}`">
                {{ t('projects.purgeCleanedService', { name }) }}
              </li>
              <li v-for="(c, i) in purgeResult.cleaned.containers" :key="`ctn-${i}`">
                {{ t('projects.purgeCleanedContainer', { container: c.container, server: c.serverName }) }}
              </li>
              <li v-if="purgeResult.cleaned.routes + purgeResult.cleaned.templates > 0">
                {{ t('projects.purgeCleanedNotifications', { count: purgeResult.cleaned.routes + purgeResult.cleaned.templates }) }}
              </li>
              <li v-if="purgeResult.cleaned.mirrorRemoved">{{ t('projects.purgeCleanedMirror') }}</li>
              <li v-if="purgeResult.cleaned.gcRemoved > 0">
                {{ t('projects.purgeCleanedArtifacts', { count: purgeResult.cleaned.gcRemoved }) }}
              </li>
            </ul>
            <template v-if="purgeResult.skipped.length">
              <p class="purge-result-sub">{{ t('projects.purgeSkipped') }}</p>
              <ul class="purge-result-list">
                <li v-for="(sk, i) in purgeResult.skipped" :key="`sk-${i}`">
                  {{ sk.name }}
                  <span v-if="sk.referencedBy?.length" class="purge-hint">
                    {{ t('projects.purgeSharedBy', { projects: sk.referencedBy.map((r) => r.name).join('、') }) }}
                  </span>
                  <span v-else-if="sk.reason === 'server_not_found'" class="purge-hint">{{ t('projects.purgeSkipServerGone') }}</span>
                  <span v-else-if="sk.reason === 'invalid_container_name'" class="purge-hint">{{ t('projects.purgeSkipInvalidName') }}</span>
                </li>
              </ul>
            </template>
            <ul v-if="purgeResult.warnings.length" class="purge-result-list purge-result-list--warn">
              <li v-for="(w, i) in purgeResult.warnings" :key="`warn-${i}`">{{ w }}</li>
            </ul>
          </div>

          <!-- 勾选视图:每项独立勾选,默认全不勾(平台数据必清) -->
          <template v-else>
            <p v-if="purgeLoading" class="purge-loading">{{ t('projects.purgeLoading') }}</p>
            <div v-else class="purge-list" role="group" :aria-label="t('projects.purgeGroupAria')">
              <label
                v-for="item in purgeItems"
                :key="item.key"
                class="purge-item"
                :class="{ 'purge-item--disabled': purgeItemDisabled(item) }"
              >
                <input
                  type="checkbox"
                  class="purge-item-box"
                  :checked="item.locked || !!purgeChecked[item.key]"
                  :disabled="purgeItemDisabled(item)"
                  @change="togglePurgeItem(item.key, ($event.target as HTMLInputElement).checked)"
                />
                <span class="purge-item-label">{{ t(item.labelKey) }}</span>
                <span class="purge-item-count">{{ item.count }}</span>
                <span v-if="item.hintKey" class="purge-hint">{{ t(item.hintKey) }}</span>
              </label>
            </div>
            <p v-if="purgeLoadFailed" class="purge-hint purge-hint--warn">{{ t('projects.purgeErrLoad') }}</p>
            <ul v-if="purgePreview?.warnings?.length" class="purge-warnings">
              <li v-for="(w, i) in purgePreview.warnings" :key="`pw-${i}`">{{ w }}</li>
            </ul>
          </template>

          <div
            v-if="deleteBanner"
            class="banner banner--error modal-banner-body"
            role="alert"
          >
            <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
              <circle cx="12" cy="12" r="9"/><path d="M12 8v4M12 16h.01"/>
            </svg>
            {{ deleteBanner }}
          </div>
        </div>

        <div class="modal-footer modal-footer--body">
          <template v-if="purgeResult">
            <button type="button" class="btn-primary" @click="resetDeleteModal">
              {{ t('projects.purgeDone') }}
            </button>
          </template>
          <template v-else>
            <button
              type="button"
              class="btn-secondary"
              :disabled="deleteSubmitting"
              @click="closeDeleteModal"
            >{{ t('projects.cancel') }}</button>
            <button
              type="button"
              class="btn-danger"
              :disabled="deleteSubmitting"
              :aria-busy="deleteSubmitting"
              @click="confirmDelete"
            >
              <span v-if="deleteSubmitting" class="spinner spinner--red" aria-hidden="true" />
              {{ deleteSubmitting ? t('projects.deleting') : t('projects.confirmDelete') }}
            </button>
          </template>
        </div>
      </div>
    </div>
  </Teleport>
  <ContainerAiPanel
    v-if="showAi"
    dimension="project"
    context="projects"
    @close="showAi = false"
  />
</template>

<style scoped>
/* ─── root layout ──────────────────────────────────────────────────────────── */
.projects-root {
  display: flex;
  flex-direction: column;
  gap: var(--card-gap);
}

/* ─── page header ──────────────────────────────────────────────────────────── */
.page-header {
  display: flex;
  align-items: flex-start;
  gap: 16px;
}

.page-header-actions {
  display: flex;
  align-items: center;
  gap: 8px;
  flex: none;
}

.page-header-text {
  flex: 1;
}

.page-title {
  font-size: 1.5rem;
  font-weight: 700;
  letter-spacing: -0.02em;
  color: var(--color-text);
  line-height: 1.2;
}

.page-sub {
  font-size: 0.82rem;
  color: var(--color-faint);
  margin-top: 5px;
  line-height: 1.5;
}

/* ─── toolbar (search + filter) ────────────────────────────────────────────── */
.toolbar {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
}

.search-wrap {
  position: relative;
  flex: 1;
  min-width: 200px;
  max-width: 380px;
}

.search-icon {
  position: absolute;
  left: 12px;
  top: 50%;
  transform: translateY(-50%);
  color: var(--color-faint);
  pointer-events: none;
}

.search-input {
  width: 100%;
  height: 36px;
  background: var(--color-inset);
  border: 1px solid var(--color-border);
  border-radius: var(--rounded);
  padding: 0 12px 0 34px;
  color: var(--color-text);
  font-family: var(--font-sans);
  font-size: 0.83rem;
  transition: border-color var(--duration-fast), box-shadow var(--duration-fast);
}

.search-input::placeholder {
  color: var(--color-faint);
}

.search-input:focus {
  outline: none;
  border-color: var(--color-primary);
  box-shadow: 0 0 0 3px var(--color-primary-soft);
}

/* Clear the native "x" button on search inputs */
.search-input::-webkit-search-cancel-button {
  -webkit-appearance: none;
}

.filter-tabs {
  display: flex;
  gap: 4px;
  background: var(--color-inset);
  border-radius: var(--rounded);
  padding: 3px;
}

.filter-tab {
  height: 30px;
  padding: 0 11px;
  border: none;
  background: transparent;
  color: var(--color-dim);
  font-family: var(--font-sans);
  font-size: 0.78rem;
  font-weight: 500;
  border-radius: var(--rounded-md);
  cursor: pointer;
  white-space: nowrap;
  transition: color var(--duration-fast), background-color var(--duration-fast), box-shadow var(--duration-fast);
}

.filter-tab:hover {
  color: var(--color-text);
  background: oklch(100% 0 0 / 0.04);
}

.filter-tab--active {
  background: var(--color-card);
  color: var(--color-text);
  box-shadow: var(--shadow);
}

.filter-tab:focus-visible {
  outline: 2px solid var(--color-primary);
  outline-offset: 1px;
}

/* ─── result count ─────────────────────────────────────────────────────────── */
.result-count {
  font-size: 0.78rem;
  color: var(--color-faint);
  margin-top: -4px;
}

/* ─── project grid ──────────────────────────────────────────────────────────── */
.project-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(320px, 1fr));
  gap: var(--card-gap);
  list-style: none;
}

/* ─── project card ──────────────────────────────────────────────────────────── */
.project-card {
  background: var(--color-card);
  border: 1px solid var(--color-border);
  border-radius: var(--rounded-card);
  box-shadow: var(--shadow);
  padding: 18px 20px 16px;
  display: flex;
  flex-direction: column;
  gap: 0;
  animation: card-in 0.4s var(--ease-out-expo) both;
  transition: border-color var(--duration-fast), box-shadow var(--duration-fast), transform var(--duration-fast);
}

.project-card:hover {
  border-color: var(--color-border-strong);
  transform: translateY(-2px);
  box-shadow: var(--shadow), 0 0 0 1px var(--color-border-strong);
}

@keyframes card-in {
  from { opacity: 0; transform: translateY(13px); }
  to   { opacity: 1; transform: none; }
}

@media (prefers-reduced-motion: reduce) {
  .project-card {
    animation: none;
  }
  .project-card:hover {
    transform: none;
  }
}

/* card header: icon + name + status badge */
.card-header {
  display: flex;
  align-items: center;
  gap: 10px;
  margin-bottom: 14px;
}

.project-icon {
  width: 30px;
  height: 30px;
  border-radius: var(--rounded);
  background: var(--color-primary-soft);
  color: var(--color-primary);
  display: grid;
  place-items: center;
  flex-shrink: 0;
}

.project-name {
  flex: 1;
  font-size: 0.95rem;
  font-weight: 600;
  color: var(--color-text);
  letter-spacing: -0.01em;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  line-height: 1.3;
}

/* status pill */
.status-pill {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  padding: 2px 8px;
  border-radius: var(--rounded-md);
  font-size: var(--text-micro);
  font-weight: 600;
  white-space: nowrap;
  flex-shrink: 0;
}

.status-dot {
  width: 6px;
  height: 6px;
  border-radius: var(--rounded-full);
  flex-shrink: 0;
}

.status-dot--pulse {
  animation: dot-pulse 1.1s ease-in-out infinite;
}

@keyframes dot-pulse {
  0%, 100% { opacity: 1; transform: scale(1); }
  50%       { opacity: 0.5; transform: scale(0.8); }
}

@media (prefers-reduced-motion: reduce) {
  .status-dot--pulse {
    animation: none;
  }
}

/* registered services (one row per binding) */
.card-services {
  display: flex;
  flex-direction: column;
  gap: 6px;
  margin-bottom: 14px;
}

.service-reg-row {
  display: flex;
  align-items: center;
  gap: 6px;
  color: var(--color-faint);
}

.service-reg-url {
  font-size: 0.74rem;
  color: var(--color-dim);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  text-decoration: none;
  flex: 1;
  min-width: 0;
}

.service-reg-url:hover {
  color: var(--color-primary);
  text-decoration: underline;
  text-underline-offset: 2px;
}

.service-reg-url:focus-visible {
  outline: 2px solid var(--color-primary);
  outline-offset: 2px;
  border-radius: 2px;
}

.mono {
  font-family: var(--font-mono);
}

/* divider */
.card-divider {
  height: 1px;
  background: var(--color-border);
  margin-bottom: 12px;
}

/* meta rows */
.card-meta-row {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 7px;
  min-height: 20px;
}

.card-meta-row:last-of-type {
  margin-bottom: 14px;
}

.meta-label {
  font-size: 0.71rem;
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.04em;
  color: var(--color-faint);
  flex-shrink: 0;
}

.meta-empty {
  font-size: 0.78rem;
  color: var(--color-faint);
  font-style: italic;
}

.meta-value {
  font-size: 0.78rem;
  color: var(--color-dim);
  text-align: right;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  max-width: 60%;
}

.meta-value--mono {
  font-family: var(--font-mono);
  font-size: 0.72rem;
  letter-spacing: 0.02em;
  user-select: none;
}

/* card footer */
.card-footer {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  margin-top: auto;
  padding-top: 10px;
  border-top: 1px solid var(--color-border);
}

.card-time {
  font-size: 0.72rem;
  color: var(--color-faint);
}

.card-actions {
  display: flex;
  gap: 5px;
}

.action-btn {
  width: 28px;
  height: 26px;
  border: 1px solid var(--color-border);
  background: transparent;
  color: var(--color-faint);
  border-radius: var(--rounded-md);
  cursor: pointer;
  display: grid;
  place-items: center;
  transition:
    color var(--duration-fast),
    border-color var(--duration-fast),
    background-color var(--duration-fast);
}

.action-btn:hover {
  color: var(--color-text);
  border-color: var(--color-faint);
}

.action-btn:focus-visible {
  outline: 2px solid var(--color-primary);
  outline-offset: 2px;
}

.action-btn:disabled {
  opacity: 0.35;
  cursor: not-allowed;
}

.action-btn--danger:hover {
  color: var(--color-red);
  border-color: var(--color-red-line);
  background: var(--color-red-soft);
}

.action-btn--run:hover {
  color: var(--color-primary);
  border-color: var(--color-primary);
  background: var(--color-primary-soft);
}

/* ─── skeleton ──────────────────────────────────────────────────────────────── */
.skel-card {
  background: var(--color-card);
  border: 1px solid var(--color-border);
  border-radius: var(--rounded-card);
  padding: 18px 20px;
  display: flex;
  flex-direction: column;
  gap: 12px;
  min-height: 200px;
}

.skel {
  display: block;
  background: linear-gradient(
    90deg,
    var(--color-inset) 0%,
    oklch(100% 0 0 / 0.06) 50%,
    var(--color-inset) 100%
  );
  background-size: 200% 100%;
  border-radius: var(--rounded-md);
  animation: shimmer 1.4s ease-in-out infinite;
}

@keyframes shimmer {
  0%   { background-position: 200% center; }
  100% { background-position: -200% center; }
}

@media (prefers-reduced-motion: reduce) {
  .skel { animation: none; background: var(--color-inset); }
}

.skel--name { height: 18px; width: 55%; }
.skel--url  { height: 12px; width: 80%; }
.skel--tag  { height: 12px; width: 40%; }
.skel--meta { height: 12px; width: 65%; }

/* ─── empty state ───────────────────────────────────────────────────────────── */
.empty-state {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 10px;
  padding: 72px 32px;
  text-align: center;
  background: var(--color-card);
  border: 1.5px dashed var(--color-border-strong);
  border-radius: var(--rounded-card);
}

.empty-icon {
  width: 56px;
  height: 56px;
  border-radius: var(--rounded-xl);
  background: var(--color-inset);
  border: 1.5px dashed var(--color-border-strong);
  display: grid;
  place-items: center;
  color: var(--color-dim);
  margin-bottom: 4px;
}

.empty-label {
  font-size: 1rem;
  font-weight: 600;
  color: var(--color-text);
}

.empty-hint {
  font-size: 0.82rem;
  color: var(--color-faint);
  max-width: 44ch;
  line-height: 1.6;
  margin-bottom: 6px;
}

/* ─── error banner ──────────────────────────────────────────────────────────── */
.banner {
  display: flex;
  align-items: flex-start;
  gap: 9px;
  padding: 11px 14px;
  border-radius: var(--rounded);
  font-size: 0.83rem;
  line-height: 1.5;
}

.banner--error {
  background: var(--color-red-soft);
  border: 1px solid var(--color-red-line);
  color: var(--color-red);
}

.banner-retry {
  margin-left: auto;
  flex-shrink: 0;
  background: none;
  border: none;
  color: var(--color-red);
  font-size: 0.83rem;
  font-weight: 600;
  cursor: pointer;
  padding: 0;
  text-decoration: underline;
  text-underline-offset: 2px;
}

.banner-retry:hover {
  opacity: 0.8;
}

/* ─── buttons ───────────────────────────────────────────────────────────────── */
.btn-primary {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 34px;
  padding: 0 15px;
  border: none;
  background: var(--color-primary);
  color: #fff;
  font-family: var(--font-sans);
  font-size: 0.83rem;
  font-weight: 600;
  border-radius: var(--rounded);
  cursor: pointer;
  box-shadow: 0 5px 16px var(--color-primary-soft);
  transition: background-color var(--duration-fast), transform var(--duration-fast), box-shadow var(--duration-fast);
  white-space: nowrap;
  flex-shrink: 0;
}

.btn-primary:hover:not(:disabled) {
  background: var(--color-primary-press);
  transform: translateY(-1px);
}

.btn-primary:focus-visible {
  outline: 2px solid var(--color-primary);
  outline-offset: 3px;
}

.btn-primary:disabled {
  opacity: 0.45;
  cursor: not-allowed;
  transform: none;
  box-shadow: none;
}

.btn-secondary {
  display: inline-flex;
  align-items: center;
  height: 34px;
  padding: 0 15px;
  background: var(--color-card-2);
  color: var(--color-text);
  border: 1px solid var(--color-border-strong);
  font-family: var(--font-sans);
  font-size: 0.83rem;
  font-weight: 500;
  border-radius: var(--rounded);
  cursor: pointer;
  transition: border-color var(--duration-fast), background-color var(--duration-fast);
}

.btn-secondary:hover:not(:disabled) {
  border-color: var(--color-faint);
}

.btn-secondary:focus-visible {
  outline: 2px solid var(--color-primary);
  outline-offset: 2px;
}

.btn-secondary:disabled {
  opacity: 0.45;
  cursor: not-allowed;
}

.btn-ghost {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 32px;
  padding: 0 12px;
  background: transparent;
  color: var(--color-dim);
  border: 1px solid var(--color-border-strong);
  font-family: var(--font-sans);
  font-size: 0.8rem;
  font-weight: 500;
  border-radius: var(--rounded);
  cursor: pointer;
  transition: color var(--duration-fast), border-color var(--duration-fast), background-color var(--duration-fast);
}

.btn-ghost:hover:not(:disabled) {
  color: var(--color-text);
  border-color: var(--color-faint);
  background: var(--color-inset);
}

.btn-ghost:focus-visible {
  outline: 2px solid var(--color-primary);
  outline-offset: 2px;
}

.btn-ghost:disabled {
  opacity: 0.45;
  cursor: not-allowed;
}

.btn-danger {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 34px;
  padding: 0 15px;
  background: var(--color-red-soft);
  color: var(--color-red);
  border: 1px solid var(--color-red-line);
  font-family: var(--font-sans);
  font-size: 0.83rem;
  font-weight: 600;
  border-radius: var(--rounded);
  cursor: pointer;
  transition: background-color var(--duration-fast), transform var(--duration-fast);
}

.btn-danger:hover:not(:disabled) {
  background: oklch(62% 0.18 22 / 0.25);
  transform: translateY(-1px);
}

.btn-danger:focus-visible {
  outline: 2px solid var(--color-red);
  outline-offset: 2px;
}

.btn-danger:disabled {
  opacity: 0.5;
  cursor: not-allowed;
  transform: none;
}

.btn-run {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 34px;
  padding: 0 15px;
  border: none;
  background: var(--color-primary);
  color: #fff;
  font-family: var(--font-sans);
  font-size: 0.83rem;
  font-weight: 600;
  border-radius: var(--rounded);
  cursor: pointer;
  box-shadow: 0 5px 16px var(--color-primary-soft);
  transition: background-color var(--duration-fast), transform var(--duration-fast), box-shadow var(--duration-fast);
  white-space: nowrap;
}

.btn-run:hover:not(:disabled) {
  background: var(--color-primary-press);
  transform: translateY(-1px);
}

.btn-run:focus-visible {
  outline: 2px solid var(--color-primary);
  outline-offset: 3px;
}

.btn-run:disabled {
  opacity: 0.45;
  cursor: not-allowed;
  transform: none;
  box-shadow: none;
}

/* ─── modal ─────────────────────────────────────────────────────────────────── */
.modal-scrim {
  position: fixed;
  inset: 0;
  background: oklch(0% 0 0 / 0.62);
  display: grid;
  place-items: center;
  z-index: 100;
  padding: 24px;
  animation: scrim-in var(--duration-fast) ease both;
}

@keyframes scrim-in {
  from { opacity: 0; }
  to   { opacity: 1; }
}

.modal {
  width: 100%;
  max-width: 680px;
  max-height: calc(100dvh - 48px);
  background: var(--color-card);
  border: 1px solid var(--color-border-strong);
  border-radius: var(--rounded-xl);
  box-shadow: var(--shadow-modal);
  overflow: hidden;
  display: flex;
  flex-direction: column;
  animation: modal-in 0.35s var(--ease-out-expo) both;
}

.modal--sm {
  max-width: 520px;
}

@keyframes modal-in {
  from { opacity: 0; transform: translateY(14px) scale(0.98); }
  to   { opacity: 1; transform: none; }
}

@media (prefers-reduced-motion: reduce) {
  .modal-scrim { animation: none; }
  .modal       { animation: none; }
}

.modal-head {
  display: flex;
  align-items: flex-start;
  gap: 12px;
  padding: 20px 20px 16px;
  border-bottom: 1px solid var(--color-border);
}

.modal-icon {
  width: 36px;
  height: 36px;
  border-radius: var(--rounded-lg);
  background: var(--color-primary-soft);
  color: var(--color-primary);
  display: grid;
  place-items: center;
  flex-shrink: 0;
}

.modal-icon--danger {
  background: var(--color-red-soft);
  color: var(--color-red);
}

.modal-icon--run {
  background: var(--color-primary-soft);
  color: var(--color-primary);
}

.modal-title {
  font-size: 1rem;
  font-weight: 600;
  color: var(--color-text);
  margin-top: 2px;
  letter-spacing: -0.01em;
}

.modal-sub {
  font-size: 0.78rem;
  color: var(--color-faint);
  margin-top: 3px;
  line-height: 1.4;
}

.modal-close {
  margin-left: auto;
  flex-shrink: 0;
  width: 30px;
  height: 30px;
  border-radius: var(--rounded-md);
  border: none;
  background: transparent;
  color: var(--color-faint);
  cursor: pointer;
  display: grid;
  place-items: center;
  transition: color var(--duration-fast), background-color var(--duration-fast);
}

.modal-close:hover {
  color: var(--color-text);
  background: var(--color-inset);
}

.modal-close:focus-visible {
  outline: 2px solid var(--color-primary);
  outline-offset: 2px;
}

.modal-close:disabled {
  opacity: 0.4;
  cursor: not-allowed;
}

.modal-banner {
  margin: 16px 20px 0;
  border-radius: var(--rounded);
}

.modal-form {
  padding: 20px;
  display: flex;
  flex-direction: column;
  gap: 16px;
  min-height: 0;
  overflow-y: auto;
}

.modal-body {
  padding: 20px;
}

.modal-banner-body {
  margin-top: 14px;
  border-radius: var(--rounded);
}

.modal-footer {
  display: flex;
  justify-content: flex-end;
  gap: 8px;
  padding-top: 4px;
}

/* footer 在滚动表单内:钉在滚动区底部,参数再多取消/运行也始终可见可点。 */
.modal-form > .modal-footer {
  position: sticky;
  bottom: 0;
  padding-top: 12px;
  background: var(--color-card);
  border-top: 1px solid var(--color-border);
}

.modal-footer--body {
  padding: 0 20px 20px;
  padding-top: 0;
}

/* ─── form fields ────────────────────────────────────────────────────────────── */
.field {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.field-label {
  font-size: 0.78rem;
  font-weight: 500;
  color: var(--color-dim);
}

.field-hint-inline {
  font-weight: 400;
  color: var(--color-faint);
}

.field-input {
  width: 100%;
  height: 38px;
  background: var(--color-inset);
  border: 1px solid var(--color-border);
  border-radius: var(--rounded);
  padding: 0 12px;
  color: var(--color-text);
  font-family: var(--font-sans);
  font-size: 0.86rem;
  transition: border-color var(--duration-fast), box-shadow var(--duration-fast);
}

.field-input::placeholder {
  color: var(--color-faint);
}

.field-input:focus {
  outline: none;
  border-color: var(--color-primary);
  box-shadow: 0 0 0 3px var(--color-primary-soft);
}

.field-input--error {
  border-color: var(--color-red);
}

.field-input--error:focus {
  border-color: var(--color-red);
  box-shadow: 0 0 0 3px var(--color-red-soft);
}

.field-input:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}

.field-input--mono {
  font-family: var(--font-mono);
  font-size: 0.8rem;
}

/* Select / dropdown */
.select-wrap {
  position: relative;
}

.field-select {
  width: 100%;
  height: 38px;
  background: var(--color-inset);
  border: 1px solid var(--color-border);
  border-radius: var(--rounded);
  padding: 0 36px 0 12px;
  color: var(--color-text);
  font-family: var(--font-sans);
  font-size: 0.86rem;
  appearance: none;
  cursor: pointer;
  transition: border-color var(--duration-fast), box-shadow var(--duration-fast);
}

.field-select:focus {
  outline: none;
  border-color: var(--color-primary);
  box-shadow: 0 0 0 3px var(--color-primary-soft);
}

.field-select.field-input--error {
  border-color: var(--color-red);
}

.field-select.field-input--error:focus {
  box-shadow: 0 0 0 3px var(--color-red-soft);
}

.field-select:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}

/* Style select options for dark background */
.field-select option {
  background: var(--color-card-2);
  color: var(--color-text);
}

.select-arrow {
  position: absolute;
  right: 11px;
  top: 50%;
  transform: translateY(-50%);
  color: var(--color-faint);
  pointer-events: none;
}

.field-error {
  font-size: 0.76rem;
  color: var(--color-red);
  line-height: 1.4;
}

.field-hint {
  font-size: 0.74rem;
  color: var(--color-faint);
  line-height: 1.4;
}

.link {
  color: var(--color-primary);
  text-decoration: underline;
  text-underline-offset: 2px;
}

.link:focus-visible {
  outline: 2px solid var(--color-primary);
  outline-offset: 2px;
  border-radius: 2px;
}

/* ─── test clone row ─────────────────────────────────────────────────────────── */
.test-clone-row {
  display: flex;
  align-items: flex-start;
  gap: 12px;
  flex-wrap: wrap;
  margin-top: -4px;
}

.credential-create-toggle {
  margin-top: 8px;
}

.inline-credential-panel {
  display: grid;
  gap: 10px;
  margin-top: -2px;
  padding: 14px;
  border: 1px solid var(--color-border-strong);
  border-radius: var(--rounded);
  background: var(--color-inset);
}

.inline-credential-title {
  font-size: 0.82rem;
  font-weight: 650;
  color: var(--color-text);
}

.inline-credential-types {
  display: inline-flex;
  width: fit-content;
  max-width: 100%;
  padding: 3px;
  gap: 2px;
  border: 1px solid var(--color-border);
  border-radius: var(--rounded);
  background: var(--color-card-2);
}

.inline-credential-type {
  min-height: 30px;
  padding: 5px 10px;
  border: 0;
  border-radius: calc(var(--rounded) - 2px);
  background: transparent;
  color: var(--color-dim);
  font: inherit;
  font-size: 0.76rem;
  cursor: pointer;
}

.inline-credential-type:hover:not(:disabled) {
  color: var(--color-text);
}

.inline-credential-type--active {
  background: var(--color-primary-soft);
  color: var(--color-primary);
  font-weight: 650;
}

.inline-credential-type:disabled {
  opacity: 0.5;
  cursor: not-allowed;
}

.inline-credential-submit {
  justify-self: start;
}

.test-result {
  display: flex;
  align-items: flex-start;
  gap: 6px;
  font-size: 0.8rem;
  line-height: 1.4;
  flex: 1;
  padding-top: 6px;
}

.test-result--ok {
  color: var(--color-green);
}

.test-result--error {
  color: var(--color-red);
}

.test-branch {
  color: var(--color-dim);
  font-size: 0.76rem;
}

/* ─── delete confirm ─────────────────────────────────────────────────────────── */
.delete-confirm-text {
  font-size: 0.86rem;
  color: var(--color-dim);
  line-height: 1.6;
}

.delete-name {
  color: var(--color-text);
  font-weight: 600;
}

/* ─── 删除项目的清理项勾选 ────────────────────────────────────────────────────── */
.purge-loading {
  margin-top: 12px;
  font-size: 0.8rem;
  color: var(--color-dim);
}

.purge-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
  margin-top: 14px;
}

.purge-item {
  display: grid;
  grid-template-columns: auto 1fr auto;
  align-items: center;
  gap: 8px;
  padding: 7px 10px;
  border: 1px solid var(--color-line);
  border-radius: var(--rounded-md, 8px);
  font-size: 0.82rem;
  color: var(--color-text);
  cursor: pointer;
}

.purge-item--disabled {
  opacity: 0.55;
  cursor: not-allowed;
}

.purge-item-box {
  width: 14px;
  height: 14px;
  accent-color: var(--color-red);
}

.purge-item-label {
  min-width: 0;
  overflow-wrap: anywhere;
}

.purge-item-count {
  font-variant-numeric: tabular-nums;
  color: var(--color-dim);
}

.purge-hint {
  grid-column: 2 / -1;
  font-size: 0.74rem;
  color: var(--color-dim);
  line-height: 1.5;
}

.purge-hint--warn {
  margin-top: 10px;
  color: var(--color-amber, #d9a441);
}

.purge-warnings {
  margin: 10px 0 0;
  padding-left: 18px;
  font-size: 0.74rem;
  color: var(--color-dim);
  line-height: 1.6;
}

.purge-result {
  margin-top: 14px;
}

.purge-result-title {
  font-size: 0.84rem;
  font-weight: 600;
  color: var(--color-text);
}

.purge-result-sub {
  margin-top: 10px;
  font-size: 0.78rem;
  font-weight: 600;
  color: var(--color-dim);
}

.purge-result-list {
  margin: 6px 0 0;
  padding-left: 18px;
  font-size: 0.78rem;
  color: var(--color-dim);
  line-height: 1.7;
  overflow-wrap: anywhere;
}

.purge-result-list--warn {
  color: var(--color-amber, #d9a441);
}

/* ─── spinner ────────────────────────────────────────────────────────────────── */
.spinner {
  display: inline-block;
  width: 13px;
  height: 13px;
  border: 2px solid rgba(255, 255, 255, 0.35);
  border-top-color: #fff;
  border-radius: var(--rounded-full);
  animation: spin 0.7s linear infinite;
  flex-shrink: 0;
}

.spinner--dim {
  border-color: oklch(72% 0.008 270 / 0.3);
  border-top-color: var(--color-dim);
}

.spinner--red {
  border-color: oklch(69% 0.17 22 / 0.3);
  border-top-color: var(--color-red);
}

@keyframes spin {
  to { transform: rotate(360deg); }
}

@media (prefers-reduced-motion: reduce) {
  .spinner { animation: none; border-top-color: currentColor; }
}
.pushed-items { display: flex; flex-wrap: wrap; gap: 8px; }
.pushed-badge { flex-shrink: 0; align-self: center; font-size: 11px; padding: 1px 8px; border-radius: 999px; border: 1px solid var(--color-primary); color: var(--color-primary); background: var(--color-primary-soft); }
.new-commits-badge { flex-shrink: 0; align-self: center; font-size: 11px; padding: 1px 8px; border-radius: 999px; border: 1px solid var(--color-amber-line); color: var(--color-amber); background: var(--color-amber-soft); }
.pushed-item { display: inline-flex; align-items: center; gap: 6px; border: 1px solid var(--color-border); border-radius: 8px; padding: 4px 10px; font-size: 12px; cursor: pointer; }
</style>
