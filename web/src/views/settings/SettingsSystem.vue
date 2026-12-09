<script setup lang="ts">
/**
 * SettingsSystem — 系统信息与一键检查更新。
 *
 * - 挂载时读 GET /api/version 显示当前构建版本与元数据(commit / 构建时间 / 平台 / Go 版本)。
 * - 「检查更新」按钮调 GET /api/version/check(查 GitHub 最新发布并比对):
 *     状态收敛到 hero 右上的状态药丸;仅当有新版时,下方展开强调升级卡(CTA + 可折叠更新说明)。
 * - 开发态(version=dev)永不误报更新,药丸显示「开发构建」。
 * - 升级任务跑在后端进程里(刷新页面不中断):挂载时查一次任务快照(GET /api/version/update/status),
 *   有进行中/待重启的任务就恢复升级进度区并接上轮询,避免刷新后进度区域消失、用户误以为升级停了。
 */

import { ref, computed, onMounted, onUnmounted } from 'vue'
import { useI18n } from 'vue-i18n'
import { getVersion, checkUpdate, applyUpdate, updateJobStatus } from '../../api/version'
import type { VersionInfo, UpdateInfo, UpdateJobStatus } from '../../api/version'
import { getRetentionConfig, setRetentionConfig, type RetentionConfig } from '../../api/retention'
import { runMaintenanceCleanup, type MaintenanceResult } from '../../api/maintenance'
import { getSystemConfig, saveSystemConfig, type SystemConfig } from '../../api/systemConfig'
import { HttpError } from '../../api/http'
import AppButton from '../../components/ui/AppButton.vue'
import AppSelect from '../../components/ui/AppSelect.vue'
import { SUPPORTED_LOCALES, setLocale, type LocaleCode } from '../../i18n'

const { t, locale } = useI18n()

// ─── 界面语言 ─────────────────────────────────────────────────────────────────
// 原先固定在页面右上角的全局语言切换器(低频操作)收进系统设置;选择后立即生效并持久化。
const langOptions = SUPPORTED_LOCALES.map((l) => ({ value: l.code, label: l.label }))

function onLangChange(code: string): void {
  setLocale(code as LocaleCode)
}

const version = ref<VersionInfo | null>(null)
const versionError = ref('')

type CheckState = 'idle' | 'checking' | 'done' | 'error'
const checkState = ref<CheckState>('idle')
const update = ref<UpdateInfo | null>(null)
const checkError = ref('')
const showNotes = ref(false)

// 一键自动更新状态机。
type UpdatePhase = 'idle' | 'applying' | 'restarting' | 'deferred' | 'manual' | 'error'
const updatePhase = ref<UpdatePhase>('idle')
const updateMsg = ref('')
const dockerCommand = ref('')
const copied = ref(false)

const isDev = computed(() => {
  const v = version.value?.version ?? ''
  return v === '' || v === 'dev' || !/^v?\d/.test(v)
})

// 源码部署(runtime=source):升级 = git pull → make build → install.sh,后台管线跑,
// 前端轮询 /api/version/update/status 展示步骤与日志;管线完成触发重启(服务重启 / re-exec),
// 版本号变化即整页刷新(复用 pollUntilRestarted)。
const isSource = computed(() => version.value?.runtime === 'source')

type SrcPhase = 'idle' | 'building' | 'restarting' | 'error'
const srcPhase = ref<SrcPhase>('idle')
const srcStep = ref('')
const srcMessage = ref('')
const srcLog = ref<string[]>([])
const showSrcLog = ref(false)
let srcTimer: number | null = null

const srcStepLabel = computed(() => {
  switch (srcStep.value) {
    case 'build': return t('settingsSystem.srcStepBuild')
    case 'install': return t('settingsSystem.srcStepInstall')
    case 'restart': return t('settingsSystem.srcStepRestart')
    default: return t('settingsSystem.srcStepPull')
  }
})

function stopSrcPoll(): void {
  if (srcTimer !== null) {
    window.clearInterval(srcTimer)
    srcTimer = null
  }
}

function srcFail(msg: string): void {
  stopSrcPoll()
  srcPhase.value = 'error'
  srcMessage.value = msg
}

function pollSourceJob(from: string): void {
  stopSrcPoll()
  let statusFails = 0
  srcTimer = window.setInterval(async () => {
    // 状态接口先查进度;连不上(服务重启窗口)时改看 /api/version 是否已切到新版本。
    try {
      const st: UpdateJobStatus = await updateJobStatus()
      statusFails = 0
      if (!st.supported) return srcFail(t('settingsSystem.srcUnsupported'))
      srcStep.value = st.step
      srcMessage.value = st.message ?? ''
      if (st.log) srcLog.value = st.log
      if (st.error) return srcFail(st.error)
      if (st.done || st.step === 'restart' || !st.running) {
        // done / step=restart 是显式完成态;而 running=false 且无 error 时,任务快照多半
        // 已随旧进程丢失(install.sh 的 systemctl restart / 裸跑 re-exec 都会换掉进程,
        // 内存任务态不跨进程)——在空快照上干等会永远卡住。一律转去轮询 /api/version,
        // 版本切到新版即整页刷新加载新前端。
        stopSrcPoll()
        srcPhase.value = 'restarting'
        pollUntilRestarted(from)
      }
      return
    } catch {
      statusFails++
    }
    if (statusFails >= 2) {
      try {
        const v = await getVersion()
        if (v.version && v.version !== from) {
          stopSrcPoll()
          window.location.reload()
        }
      } catch {
        // 服务仍不可达(重启窗口),继续轮询。
      }
    }
  }, 2000)
}

onUnmounted(stopSrcPoll)

const hasUpdate = computed(() => checkState.value === 'done' && !!update.value?.updateAvailable)

// 升级卡显示条件:有新版,或本会话/后端仍有升级进行态(刷新后 update 置空,靠后者保住进度区)。
const showUpgrade = computed(() => hasUpdate.value || srcPhase.value !== 'idle' || updatePhase.value === 'restarting')

/** hero 右上状态药丸:label + 色调(随检查状态变化)。 */
type Tone = 'neutral' | 'checking' | 'ok' | 'update' | 'dev' | 'err'
const pill = computed<{ label: string; tone: Tone }>(() => {
  if (checkState.value === 'checking') return { label: t('settingsSystem.pillChecking'), tone: 'checking' }
  if (checkState.value === 'error') return { label: t('settingsSystem.pillCheckFailed'), tone: 'err' }
  if (checkState.value === 'done') {
    if (hasUpdate.value) return { label: t('settingsSystem.pillUpdateAvailable'), tone: 'update' }
    if (isDev.value) return { label: t('settingsSystem.pillDevBuild'), tone: 'dev' }
    return { label: t('settingsSystem.pillUpToDate'), tone: 'ok' }
  }
  return { label: isDev.value ? t('settingsSystem.pillDevBuild') : t('settingsSystem.pillNotChecked'), tone: isDev.value ? 'dev' : 'neutral' }
})

const meta = computed(() => {
  const v = version.value
  if (!v) return []
  return [
    { label: t('settingsSystem.metaCommit'), value: v.commit, mono: true },
    { label: t('settingsSystem.metaBuildTime'), value: fmtDate(v.date) },
    { label: t('settingsSystem.metaPlatform'), value: v.platform, mono: true },
    { label: t('settingsSystem.metaGoVersion'), value: v.goVersion, mono: true },
  ].filter((m) => m.value && m.value !== 'none' && m.value !== 'unknown')
})

function fmtDate(s: string): string {
  if (!s || s === 'unknown') return s
  const d = new Date(s)
  if (Number.isNaN(d.getTime())) return s
  return d.toLocaleString('zh-CN', { year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit' })
}

async function loadVersion(): Promise<void> {
  try {
    version.value = await getVersion()
  } catch {
    versionError.value = t('settingsSystem.errReadVersion')
  }
}

async function runCheck(): Promise<void> {
  checkState.value = 'checking'
  checkError.value = ''
  update.value = null
  showNotes.value = false
  try {
    const info = await checkUpdate()
    if (info.checkError) {
      checkError.value = info.checkError
      checkState.value = 'error'
      return
    }
    update.value = info
    checkState.value = 'done'
  } catch (err) {
    checkError.value = err instanceof HttpError ? (err.apiError?.message ?? t('settingsSystem.errCheckStatus', { status: err.status })) : t('settingsSystem.errCheckRetry')
    checkState.value = 'error'
  }
}

// 一键自动更新:
//  - source 模式:后端启动 git pull → make build → install.sh 后台管线,返回 building/busy →
//    轮询进度;管线完成自动重启,版本变化即整页 reload 到新版。
//  - binary 模式:后端下载+替换二进制后自重启 → 前端进入"重启中"并轮询 /api/version,
//    版本变化即整页 reload 到新版。
//  - docker 模式:后端返回升级命令,前端展示 + 复制(容器不能自换镜像)。
async function runUpdate(force = false): Promise<void> {
  const wasDeferred = updatePhase.value === 'deferred'
  const from = update.value?.current ?? version.value?.version ?? ''
  updatePhase.value = 'applying'
  updateMsg.value = ''
  dockerCommand.value = ''
  try {
    const res = await applyUpdate(force || wasDeferred)
    if (res.mode === 'source') {
      updatePhase.value = 'idle'
      if (res.status === 'building' || res.status === 'busy') {
        srcPhase.value = 'building'
        srcLog.value = []
        showSrcLog.value = false
        pollSourceJob(from)
      } else {
        srcPhase.value = 'error'
        srcMessage.value = res.message || t('settingsSystem.updateFailed')
      }
      return
    }
    if (res.status === 'deferred') {
      updatePhase.value = 'deferred'
      updateMsg.value = res.message || t('settingsSystem.updateDeferred')
    } else if (res.status === 'restarting') {
      updatePhase.value = 'restarting'
      updateMsg.value = res.message || t('settingsSystem.restartingToNew')
      pollUntilRestarted(from)
    } else if (res.status === 'manual' && res.mode === 'docker') {
      updatePhase.value = 'manual'
      dockerCommand.value = res.command ?? ''
      updateMsg.value = res.message || ''
    } else if (res.status === 'manual') {
      updatePhase.value = 'manual'
      updateMsg.value = res.message || t('settingsSystem.manualUpgrade')
    } else if (res.status === 'uptodate') {
      updatePhase.value = 'idle'
      void runCheck()
    } else {
      updatePhase.value = 'error'
      updateMsg.value = res.message || t('settingsSystem.updateFailed')
    }
  } catch (err) {
    updatePhase.value = 'error'
    updateMsg.value =
      err instanceof HttpError ? (err.apiError?.message ?? t('settingsSystem.errUpdateStatus', { status: err.status })) : t('settingsSystem.errUpdateRetry')
  }
}

// 轮询 /api/version,直到版本号与旧版不同(新进程已起),然后整页刷新加载新版前端。
function pollUntilRestarted(from: string): void {
  let tries = 0
  const timer = window.setInterval(async () => {
    tries++
    try {
      const v = await getVersion()
      if (v.version && v.version !== from) {
        window.clearInterval(timer)
        window.location.reload()
        return
      }
    } catch {
      // 重启窗口内连接会短暂失败,忽略重试。
    }
    if (tries > 40) {
      // ~60s 仍未起来:停止轮询,提示手动刷新(更新已就位,可能需手动重启)。
      // source 模式的展示分支优先于 updatePhase,超时须同步落到 srcPhase 才能露出错误。
      window.clearInterval(timer)
      updatePhase.value = 'error'
      updateMsg.value = t('settingsSystem.restartTimeout')
      srcPhase.value = 'error'
      srcMessage.value = t('settingsSystem.restartTimeout')
    }
  }, 1500)
}

// 挂载时恢复升级进行态:任务快照在后端进程内存里,刷新页面不中断任务;查一次快照,
// 有进行中/待重启的任务就恢复进度区并接上轮询。from 取当前版本 —— 升级期间进程仍是旧版,
// 版本号变化即代表新进程已就位。
async function resumeUpgrade(): Promise<void> {
  const from = version.value?.version ?? ''
  if (!from) return // 版本未知时无法判定“版本已切换”,恢复没有意义
  let st: UpdateJobStatus
  try {
    st = await updateJobStatus()
  } catch {
    return // 非源码部署的旧后端 / 网络失败:静默,不阻断页面其余部分
  }
  if (!st || !st.supported) return
  if (st.error) {
    srcPhase.value = 'error'
    srcMessage.value = st.error
  } else if (st.done) {
    srcPhase.value = 'restarting'
    pollUntilRestarted(from)
  } else if (st.running) {
    if (isSource.value) {
      srcStep.value = st.step
      srcMessage.value = st.message ?? ''
      srcLog.value = st.log ?? []
      showSrcLog.value = false
      srcPhase.value = 'building'
      pollSourceJob(from)
    } else {
      // binary:下载/替换二进制期间 status 报 running → 恢复“重启中”并等版本切换整页刷新。
      updatePhase.value = 'restarting'
      updateMsg.value = st.message ?? ''
      pollUntilRestarted(from)
    }
  } else {
    return
  }
  // 顺带补一次检查,填回版本跳变(current → latest)与重试 CTA;失败不影响已恢复的进度区。
  void runCheck()
}

async function copyCommand(): Promise<void> {
  try {
    await navigator.clipboard.writeText(dockerCommand.value)
    copied.value = true
    window.setTimeout(() => (copied.value = false), 1800)
  } catch {
    // 剪贴板不可用(非 https / 权限):静默,用户可手动选中复制。
  }
}

// ─── 运行数据保留策略 ─────────────────────────────────────────────────────────
// cacheMaxGb / imageKeepTags 属磁盘治理项,独立于 enabled 开关(缓存/镜像不是审计数据,
// 默认即回收);keepPerProject / maxAgeDays 仍由 enabled 控制。
const rt = ref<RetentionConfig>({ enabled: false, keepPerProject: 0, maxAgeDays: 0, cacheMaxGb: 10, imageKeepTags: 10, imageRemoveAfterPush: true })
const rtLoading = ref(true)
const rtSaving = ref(false)
const rtSaved = ref(false)
const rtError = ref('')

async function loadRetention(): Promise<void> {
  rtLoading.value = true
  try {
    rt.value = await getRetentionConfig()
  } catch {
    // 读失败保持默认(关),不阻断页面
  } finally {
    rtLoading.value = false
  }
}

async function saveRetention(): Promise<void> {
  rtSaving.value = true
  rtSaved.value = false
  rtError.value = ''
  try {
    rt.value = await setRetentionConfig({
      enabled: rt.value.enabled,
      keepPerProject: Math.max(0, Math.floor(Number(rt.value.keepPerProject) || 0)),
      maxAgeDays: Math.max(0, Math.floor(Number(rt.value.maxAgeDays) || 0)),
      cacheMaxGb: Math.max(0, Math.floor(Number(rt.value.cacheMaxGb) || 0)),
      imageKeepTags: Math.max(0, Math.floor(Number(rt.value.imageKeepTags) || 0)),
      imageRemoveAfterPush: rt.value.imageRemoveAfterPush,
    })
    rtSaved.value = true
    setTimeout(() => { rtSaved.value = false }, 2000)
  } catch {
    rtError.value = t('settingsSystem.retentionSaveFailed')
  } finally {
    rtSaving.value = false
  }
}

// ─── 磁盘清理(手动触发;与后台定时任务同一套实现) ────────────────────────────
type CleanupState = { loading: boolean; ok: boolean; text: string; res?: MaintenanceResult }
const cleanupTargets = [
  { id: 'buildcache', labelKey: 'settingsSystem.mtBuildcache', hintKey: 'settingsSystem.mtBuildcacheHint' },
  { id: 'repocache', labelKey: 'settingsSystem.mtRepocache', hintKey: 'settingsSystem.mtRepocacheHint' },
  { id: 'images', labelKey: 'settingsSystem.mtImages', hintKey: 'settingsSystem.mtImagesHint' },
  { id: 'remote-workspaces', labelKey: 'settingsSystem.mtRemote', hintKey: 'settingsSystem.mtRemoteHint' },
  { id: 'local-temp', labelKey: 'settingsSystem.mtLocal', hintKey: 'settingsSystem.mtLocalHint' },
] as const
const mtState = ref<Record<string, CleanupState>>({})

function cleanupRes(id: string): MaintenanceResult | undefined {
  return mtState.value[id]?.res
}

function fmtBytes(n: number): string {
  if (n <= 0) return ''
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`
  if (n < 1024 * 1024 * 1024) return `${(n / 1024 / 1024).toFixed(1)} MB`
  return `${(n / 1024 / 1024 / 1024).toFixed(2)} GB`
}

async function runCleanup(target: 'buildcache' | 'repocache' | 'images' | 'remote-workspaces' | 'local-temp'): Promise<void> {
  if (mtState.value[target]?.loading) return
  mtState.value[target] = { loading: true, ok: false, text: '' }
  try {
    const res = await runMaintenanceCleanup(target)
    if (!res.ok) {
      mtState.value[target] = { loading: false, ok: false, text: res.detail || t('settingsSystem.mtFailed'), res }
      return
    }
    const bytes = fmtBytes(res.bytes)
    mtState.value[target] = {
      loading: false,
      ok: true,
      text: t('settingsSystem.mtDone', { n: res.items }) + (bytes ? `,${t('settingsSystem.mtReclaimed', { size: bytes })}` : '') + (res.detail && res.items === 0 ? `(${res.detail})` : ''),
      res,
    }
  } catch {
    mtState.value[target] = { loading: false, ok: false, text: t('settingsSystem.mtFailed') }
  }
}

// ─── Passkey / 两步验证 RP 配置 ────────────────────────────────────────────────
// webauthnRpId / webauthnOrigins 留空 = 自动推导(public_url → 请求 Host);
// passkeyLoginEnabled 是登录页通行密钥按钮的总开关。修改即时生效。
const pkEnabled = ref(true)
const pkRpId = ref('')
const pkOrigins = ref('')
const pkLoaded = ref(false)
const pkSaving = ref(false)
const pkSaved = ref(false)
const pkError = ref('')

async function loadPasskeyConfig(): Promise<void> {
  try {
    const c = await getSystemConfig()
    pkEnabled.value = c.passkeyLoginEnabled
    pkRpId.value = c.webauthnRpId
    pkOrigins.value = c.webauthnOrigins
    pkLoaded.value = true
  } catch {
    // 读失败保持未加载态,保存按钮禁用,避免误清已有配置。
  }
}

async function savePasskeyConfig(): Promise<void> {
  if (pkSaving.value) return
  pkSaving.value = true
  pkSaved.value = false
  pkError.value = ''
  try {
    const c = await saveSystemConfig({
      webauthnRpId: pkRpId.value.trim(),
      webauthnOrigins: pkOrigins.value.trim(),
      passkeyLoginEnabled: pkEnabled.value,
    })
    pkRpId.value = c.webauthnRpId
    pkOrigins.value = c.webauthnOrigins
    pkSaved.value = true
    setTimeout(() => { pkSaved.value = false }, 2000)
  } catch (err) {
    pkError.value =
      err instanceof HttpError ? (err.apiError?.message ?? t('settingsSystem.passkeySaveFailed')) : t('settingsSystem.passkeySaveFailed')
  } finally {
    pkSaving.value = false
  }
}

// ─── 升级源(自升级镜像) ───────────────────────────────────────────────────────
// 读失败时保持未加载态并禁用保存:此时后端 publicUrl 未知,补发它可能误清已有配置。
// effectiveSource 是后端解析后的实际生效源(库内配置 > 环境变量 > 默认 GitHub Releases),
// 界面如实展示具体 URL 与来源,不用"GitHub 官方源"这类含糊标签。
const umMirror = ref('')
const umLoaded = ref(false)
const umSaving = ref(false)
const umSaved = ref(false)
const umError = ref('')
const umEffective = ref<SystemConfig['effectiveSource'] | null>(null)

async function loadUpdateSource(): Promise<void> {
  try {
    const c = await getSystemConfig()
    umMirror.value = c.releaseMirror
    umEffective.value = c.effectiveSource ?? null
    umLoaded.value = true
  } catch {
    // 读失败:保持未加载态,保存按钮禁用。
  }
}

async function saveUpdateSource(): Promise<void> {
  umSaving.value = true
  umSaved.value = false
  umError.value = ''
  try {
    // 只发 releaseMirror(publicUrl 传 undefined = 后端不动该项)。
    const c = await saveSystemConfig({ releaseMirror: umMirror.value.trim() })
    umEffective.value = c.effectiveSource ?? null
    umSaved.value = true
    setTimeout(() => { umSaved.value = false }, 2000)
  } catch (err) {
    umError.value =
      err instanceof HttpError ? (err.apiError?.message ?? t('settingsSystem.updateSrcSaveFailed')) : t('settingsSystem.updateSrcSaveFailed')
  } finally {
    umSaving.value = false
  }
}

const umEffectiveUrl = computed(() => {
  const e = umEffective.value
  if (!e) return ''
  return e.apiBase === e.dlBase
    ? e.apiBase
    : `${t('settingsSystem.updateSrcCheck')} ${e.apiBase} · ${t('settingsSystem.updateSrcDownload')} ${e.dlBase}`
})

const umEffectiveOrigin = computed(() => {
  switch (umEffective.value?.origin) {
    case 'config': return t('settingsSystem.updateSrcFromConfig')
    case 'env': return t('settingsSystem.updateSrcFromEnv')
    default: return t('settingsSystem.updateSrcFromDefault')
  }
})

onMounted(() => {
  void (async () => {
    await loadVersion()
    // 版本就位后才能恢复升级态(resumeUpgrade 需要 from 版本与 runtime 形态)。
    await resumeUpgrade()
  })()
  void loadRetention()
  void loadUpdateSource()
  void loadPasskeyConfig()
})
</script>

<template>
  <section class="sys" aria-labelledby="sys-heading">
    <header class="sys-head">
      <h2 id="sys-heading" class="sys-title">{{ t('settingsSystem.title') }}</h2>
      <p class="sys-sub">{{ t('settingsSystem.subtitle') }}</p>
    </header>

    <!-- 版本面板 -->
    <article class="sys-panel">
      <span class="sys-accent" aria-hidden="true" />

      <!-- hero:品牌 + 状态药丸 -->
      <div class="sys-hero">
        <div class="sys-brand">
          <span class="sys-glyph mono" aria-hidden="true">p&gt;</span>
          <span class="sys-brand-text">
            <span class="sys-brand-name">Pipewright</span>
            <span class="sys-brand-tag">{{ t('settingsSystem.brandTag') }}</span>
          </span>
        </div>
        <span class="sys-pill" :class="`sys-pill--${pill.tone}`">
          <span class="sys-pill-dot" aria-hidden="true" />
          {{ pill.label }}
        </span>
      </div>

      <!-- 版本号 + 操作 -->
      <div class="sys-version-row">
        <div class="sys-version-block">
          <span class="sys-version-cap">{{ t('settingsSystem.currentVersion') }}</span>
          <strong class="sys-version-num" :class="{ 'is-dev': isDev }">{{ version?.version ?? '…' }}</strong>
        </div>
        <AppButton variant="primary" :loading="checkState === 'checking'" @click="runCheck">
          <svg v-if="checkState !== 'checking'" class="sys-btn-icon" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
            <path d="M1 4v6h6M23 20v-6h-6" /><path d="M3.51 9a9 9 0 0 1 14.85-3.36L23 10M1 14l4.64 4.36A9 9 0 0 0 20.49 15" />
          </svg>
          {{ checkState === 'checking' ? t('settingsSystem.pillChecking') : t('settingsSystem.checkUpdate') }}
        </AppButton>
      </div>

      <p v-if="versionError" class="sys-inline-err" role="alert">{{ versionError }}</p>
      <p v-else-if="checkState === 'error'" class="sys-inline-err" role="alert">{{ t('settingsSystem.checkFailedPrefix', { msg: checkError }) }}</p>

      <!-- 构建元数据 -->
      <dl v-if="meta.length" class="sys-meta">
        <div v-for="m in meta" :key="m.label" class="sys-meta-item">
          <dt>{{ m.label }}</dt>
          <dd :class="{ mono: m.mono }">{{ m.value }}</dd>
        </div>
      </dl>
    </article>

    <!-- 有新版或升级进行中:强调升级卡(刷新后 update 置空,升级进行态仍保住进度区) -->
    <transition name="sys-rise">
      <article v-if="showUpgrade" class="sys-upgrade">
        <div class="sys-upgrade-head">
          <span class="sys-upgrade-icon" aria-hidden="true">
            <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round"><path d="M12 19V5M5 12l7-7 7 7" /></svg>
          </span>
          <div class="sys-upgrade-meta">
            <h3 class="sys-upgrade-title">{{ t('settingsSystem.upgradeTitle') }}</h3>
            <div v-if="update" class="sys-vjump">
              <span class="sys-vtag sys-vtag--cur">{{ update.current }}</span>
              <span class="sys-varrow" aria-hidden="true">→</span>
              <span class="sys-vtag sys-vtag--new">{{ update.latest }}</span>
              <span v-if="update.publishedAt" class="sys-pubdate">{{ t('settingsSystem.publishedAt', { date: fmtDate(update.publishedAt) }) }}</span>
            </div>
          </div>
          <div v-if="update" class="sys-upgrade-actions">
            <AppButton
              variant="primary"
              :loading="updatePhase === 'applying' || updatePhase === 'restarting' || (isSource && srcPhase === 'building')"
              :disabled="updatePhase === 'restarting' || (isSource && (srcPhase === 'building' || srcPhase === 'restarting'))"
              @click="runUpdate()"
            >
              {{ updatePhase === 'applying' ? t('settingsSystem.preparing') : updatePhase === 'restarting' ? t('settingsSystem.restarting') : updatePhase === 'deferred' ? t('settingsSystem.updateForce') : t('settingsSystem.updateNow') }}
            </AppButton>
            <a v-if="update?.releaseUrl" class="sys-cta-ghost" :href="update.releaseUrl" target="_blank" rel="noopener noreferrer">
              {{ t('settingsSystem.viewRelease') }}
              <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M7 17L17 7M7 7h10v10" /></svg>
            </a>
          </div>
        </div>

        <!-- 自动更新进行态(source 模式优先:后台管线进度/日志;binary/docker 走既有状态) -->
        <transition name="sys-rise">
          <div v-if="isSource && srcPhase === 'building'" class="sys-update-state sys-update-state--busy" role="status">
            <span class="sys-spinner-dark" aria-hidden="true" />
            <span>{{ t('settingsSystem.srcBuilding') }} {{ srcStepLabel }}<template v-if="srcMessage"> · {{ srcMessage }}</template></span>
          </div>
          <div v-else-if="isSource && srcPhase === 'restarting'" class="sys-update-state sys-update-state--busy" role="status">
            <span class="sys-spinner-dark" aria-hidden="true" />
            <span>{{ t('settingsSystem.srcRestarting') }}</span>
          </div>
          <div v-else-if="isSource && srcPhase === 'error'" class="sys-update-state sys-update-state--err" role="alert">
            {{ t('settingsSystem.srcFailed') }}{{ srcMessage ? ':' + srcMessage : '' }}
          </div>
          <div v-else-if="updatePhase === 'restarting'" class="sys-update-state sys-update-state--busy" role="status">
            <span class="sys-spinner-dark" aria-hidden="true" />
            <span>{{ t('settingsSystem.reconnecting', { msg: updateMsg }) }}</span>
          </div>
          <div v-else-if="updatePhase === 'manual'" class="sys-update-state sys-update-state--manual">
            <p class="sys-update-state-msg">{{ updateMsg }}</p>
            <div v-if="dockerCommand" class="sys-cmd">
              <code>{{ dockerCommand }}</code>
              <button type="button" class="sys-cmd-copy" @click="copyCommand">{{ copied ? t('settingsSystem.copied') : t('settingsSystem.copy') }}</button>
            </div>
          </div>
          <div v-else-if="updatePhase === 'error'" class="sys-update-state sys-update-state--err" role="alert">
            {{ t('settingsSystem.updateFailedPrefix', { msg: updateMsg }) }}
          </div>
        </transition>

        <!-- 源码升级:后台管线日志(可折叠) -->
        <div v-if="isSource && srcLog.length" class="sys-notes-wrap">
          <button class="sys-notes-toggle" :aria-expanded="showSrcLog" @click="showSrcLog = !showSrcLog">
            <svg class="sys-chevron" :class="{ open: showSrcLog }" width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M9 18l6-6-6-6" /></svg>
            {{ showSrcLog ? t('settingsSystem.srcLogHide') : t('settingsSystem.srcLogShow') }}
          </button>
          <transition name="sys-rise">
            <pre v-if="showSrcLog" class="sys-notes">{{ srcLog.join('\n') }}</pre>
          </transition>
        </div>

        <div v-if="update?.notes" class="sys-notes-wrap">
          <button class="sys-notes-toggle" :aria-expanded="showNotes" @click="showNotes = !showNotes">
            <svg class="sys-chevron" :class="{ open: showNotes }" width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M9 18l6-6-6-6" /></svg>
            {{ showNotes ? t('settingsSystem.hideNotes') : t('settingsSystem.showNotes') }}
          </button>
          <transition name="sys-rise">
            <pre v-if="showNotes" class="sys-notes">{{ update.notes }}</pre>
          </transition>
        </div>
      </article>
    </transition>

    <!-- 升级源(自升级镜像;源码部署的升级来自 git 上游,不适用 → 隐藏) -->
    <article v-if="!isSource" class="sys-panel">
      <span class="sys-accent" aria-hidden="true" />
      <div class="rt-head">
        <div class="rt-head-text">
          <h3 class="rt-title">{{ t('settingsSystem.updateSrcTitle') }}</h3>
          <p class="rt-sub">{{ t('settingsSystem.updateSrcSub') }}</p>
        </div>
      </div>

      <!-- 当前实际生效的源(具体 URL + 来源),优先于任何占位提示 -->
      <div v-if="umEffective" class="um-effective">
        <span class="rt-label">{{ t('settingsSystem.updateSrcEffective') }}</span>
        <div class="um-effective-line">
          <code class="um-effective-url">{{ umEffectiveUrl }}</code>
          <span class="um-effective-origin">{{ umEffectiveOrigin }}</span>
        </div>
      </div>

      <div class="rt-fields">
        <label class="rt-field um-field">
          <span class="rt-label">{{ t('settingsSystem.updateSrcLabel') }}</span>
          <input
            v-model="umMirror"
            class="rt-input um-input mono"
            type="url"
            :placeholder="t('settingsSystem.updateSrcPlaceholder')"
            :disabled="umSaving"
            spellcheck="false"
          />
          <span class="rt-hint">{{ t('settingsSystem.updateSrcHint') }}</span>
        </label>
      </div>

      <div class="rt-actions">
        <span v-if="umSaved" class="rt-saved" role="status">{{ t('settingsSystem.updateSrcSaved') }}</span>
        <span v-if="umError" class="rt-err" role="alert">{{ umError }}</span>
        <AppButton variant="primary" :loading="umSaving" :disabled="!umLoaded" @click="saveUpdateSource">
          {{ t('settingsSystem.updateSrcSave') }}
        </AppButton>
      </div>
    </article>

    <!-- 运行数据保留 / 清理 -->
    <article class="sys-panel">
      <span class="sys-accent" aria-hidden="true" />
      <div class="rt-head">
        <div class="rt-head-text">
          <h3 class="rt-title">{{ t('settingsSystem.retentionTitle') }}</h3>
          <p class="rt-sub">{{ t('settingsSystem.retentionSub') }}</p>
        </div>
        <div class="rt-switch-wrap">
          <span class="rt-switch-text">{{ t('settingsSystem.retentionSwitchLabel') }}</span>
          <button
            type="button"
            class="rt-switch"
            :class="{ 'rt-switch--on': rt.enabled }"
            role="switch"
            :aria-checked="rt.enabled"
            :aria-label="t('settingsSystem.retentionSwitchLabel')"
            :disabled="rtLoading"
            @click="rt.enabled = !rt.enabled"
          >
            <span class="rt-switch-knob" aria-hidden="true" />
          </button>
        </div>
      </div>

      <div class="rt-fields" :class="{ 'rt-fields--off': !rt.enabled }">
        <label class="rt-field">
          <span class="rt-label">{{ t('settingsSystem.retentionKeep') }}</span>
          <input class="rt-input mono" type="number" min="0" step="1" v-model.number="rt.keepPerProject" :disabled="!rt.enabled || rtLoading" />
          <span class="rt-hint">{{ t('settingsSystem.retentionKeepHint') }}</span>
        </label>
        <label class="rt-field">
          <span class="rt-label">{{ t('settingsSystem.retentionAge') }}</span>
          <input class="rt-input mono" type="number" min="0" step="1" v-model.number="rt.maxAgeDays" :disabled="!rt.enabled || rtLoading" />
          <span class="rt-hint">{{ t('settingsSystem.retentionAgeHint') }}</span>
        </label>
      </div>

      <!-- 磁盘治理项:独立于上方 enabled 开关(缓存/镜像不是审计数据,配置即生效) -->
      <div class="rt-fields">
        <label class="rt-field">
          <span class="rt-label">{{ t('settingsSystem.retentionCacheGB') }}</span>
          <input class="rt-input mono" type="number" min="0" step="1" v-model.number="rt.cacheMaxGb" :disabled="rtLoading" />
          <span class="rt-hint">{{ t('settingsSystem.retentionCacheGBHint') }}</span>
        </label>
        <label class="rt-field">
          <span class="rt-label">{{ t('settingsSystem.retentionImageKeep') }}</span>
          <input class="rt-input mono" type="number" min="0" step="1" v-model.number="rt.imageKeepTags" :disabled="rtLoading" />
          <span class="rt-hint">{{ t('settingsSystem.retentionImageKeepHint') }}</span>
        </label>
      </div>

      <label class="pk-toggle mt-push-toggle">
        <input type="checkbox" v-model="rt.imageRemoveAfterPush" :disabled="rtLoading" />
        <span>{{ t('settingsSystem.retentionImageRmPush') }}</span>
        <span class="rt-hint">{{ t('settingsSystem.retentionImageRmPushHint') }}</span>
      </label>

      <p class="rt-warn">{{ t('settingsSystem.retentionWarn') }}</p>

      <div class="rt-actions">
        <span v-if="rtSaved" class="rt-saved" role="status">{{ t('settingsSystem.retentionSaved') }}</span>
        <span v-if="rtError" class="rt-err" role="alert">{{ rtError }}</span>
        <AppButton variant="primary" :loading="rtSaving" :disabled="rtLoading" @click="saveRetention">
          {{ t('settingsSystem.retentionSave') }}
        </AppButton>
      </div>
    </article>

    <!-- 磁盘清理(手动触发;与后台定时任务同一套实现,48h 年龄门不影响进行中构建) -->
    <article class="sys-panel">
      <span class="sys-accent" aria-hidden="true" />
      <div class="rt-head">
        <div class="rt-head-text">
          <h3 class="rt-title">{{ t('settingsSystem.mtTitle') }}</h3>
          <p class="rt-sub">{{ t('settingsSystem.mtSub') }}</p>
        </div>
      </div>
      <div class="mt-list">
        <div v-for="tg in cleanupTargets" :key="tg.id" class="mt-item">
          <div class="mt-row">
            <div class="mt-row-text">
              <span class="rt-label">{{ t(tg.labelKey) }}</span>
              <span class="rt-hint">{{ t(tg.hintKey) }}</span>
            </div>
            <div class="mt-row-actions">
              <span v-if="mtState[tg.id]?.text" class="mt-result" :class="mtState[tg.id]?.ok ? 'mt-result--ok' : 'mt-result--err'" role="status">
                {{ mtState[tg.id]?.text }}
              </span>
              <AppButton
                variant="default"
                :loading="mtState[tg.id]?.loading"
                @click="runCleanup(tg.id)"
              >
                {{ t('settingsSystem.mtRun') }}
              </AppButton>
            </div>
          </div>
          <!-- 执行明细:在哪台机器上执行了什么命令、删了哪些文件,点了就必须能查 -->
          <details v-if="cleanupRes(tg.id) && ((cleanupRes(tg.id)?.steps?.length ?? 0) > 0 || (cleanupRes(tg.id)?.machines?.length ?? 0) > 0)" class="mt-detail">
            <summary>{{ t('settingsSystem.mtDetail') }}</summary>
            <ul class="mt-steps">
              <li v-for="st in cleanupRes(tg.id)?.steps ?? []" :key="st"><code>{{ st }}</code></li>
            </ul>
            <ul v-if="(cleanupRes(tg.id)?.machines?.length ?? 0) > 0" class="mt-steps">
              <li v-for="m in cleanupRes(tg.id)?.machines ?? []" :key="m.serverId" :class="{ 'mt-step-err': !m.ok }">
                <span class="mt-machine">{{ m.ok ? '✓' : '✗' }} {{ m.name }}({{ m.serverId }})</span>
                <code>{{ m.command }}</code>
                <span v-if="m.error" class="mt-result--err">{{ m.error }}</span>
              </li>
            </ul>
          </details>
        </div>
      </div>
      <p class="rt-warn">{{ t('settingsSystem.mtWarn') }}</p>
    </article>

    <!-- Passkey / 两步验证 RP 配置 -->
    <article class="sys-panel">
      <span class="sys-accent" aria-hidden="true" />
      <div class="rt-head">
        <div class="rt-head-text">
          <h3 class="rt-title">{{ t('settingsSystem.passkeyTitle') }}</h3>
          <p class="rt-sub">{{ t('settingsSystem.passkeySub') }}</p>
        </div>
      </div>
      <div class="rt-fields">
        <label class="pk-toggle">
          <input v-model="pkEnabled" type="checkbox" />
          <span>{{ t('settingsSystem.passkeyEnabledLabel') }}</span>
        </label>
        <div class="pk-grid">
          <label class="pk-field">
            <span class="pk-field__label">{{ t('settingsSystem.passkeyRpIdLabel') }}</span>
            <input
              v-model="pkRpId"
              type="text"
              class="pk-input"
              :placeholder="t('settingsSystem.passkeyRpIdPlaceholder')"
              :disabled="!pkLoaded"
            />
          </label>
          <label class="pk-field">
            <span class="pk-field__label">{{ t('settingsSystem.passkeyOriginsLabel') }}</span>
            <input
              v-model="pkOrigins"
              type="text"
              class="pk-input"
              :placeholder="t('settingsSystem.passkeyOriginsPlaceholder')"
              :disabled="!pkLoaded"
            />
          </label>
        </div>
        <p class="pk-note">{{ t('settingsSystem.passkeyNote') }}</p>
        <p v-if="pkError" class="pk-error" role="alert">{{ pkError }}</p>
        <div class="pk-actions">
          <AppButton
            variant="primary"
            size="sm"
            :disabled="!pkLoaded || pkSaving"
            @click="savePasskeyConfig"
          >
            {{ pkSaved ? t('settingsSystem.passkeySaved') : t('settingsSystem.passkeySave') }}
          </AppButton>
        </div>
      </div>
    </article>

    <!-- 界面语言(原右上角全局切换器收纳入此) -->
    <article class="sys-panel">
      <span class="sys-accent" aria-hidden="true" />
      <div class="rt-head">
        <div class="rt-head-text">
          <h3 class="rt-title">{{ t('settingsSystem.langTitle') }}</h3>
          <p class="rt-sub">{{ t('settingsSystem.langSub') }}</p>
        </div>
      </div>
      <div class="rt-fields">
        <div class="lang-field">
          <AppSelect
            :model-value="locale"
            :options="langOptions"
            :aria-label="t('settingsSystem.langTitle')"
            min-width="220px"
            @update:model-value="onLangChange"
          />
        </div>
      </div>
    </article>
  </section>
</template>

<style scoped>
.sys {
  display: flex;
  flex-direction: column;
  gap: var(--space-4);
  max-width: 680px;
}

.sys-head {
  margin-bottom: var(--space-1);
}
.sys-title {
  font-size: var(--text-h2);
  font-weight: 700;
  letter-spacing: -0.01em;
  color: var(--color-text);
}
.sys-sub {
  font-size: var(--text-body);
  color: var(--color-faint);
  margin-top: 2px;
}

/* ── 版本面板 ───────────────────────────── */
.sys-panel {
  position: relative;
  overflow: hidden;
  background: var(--color-card);
  border: 1px solid var(--color-border);
  border-radius: var(--radius-lg);
  padding: var(--space-5);
  display: flex;
  flex-direction: column;
  gap: var(--space-4);
  box-shadow: 0 1px 2px rgba(0, 0, 0, 0.04), 0 8px 24px -16px rgba(0, 0, 0, 0.18);
}
/* 顶部品牌强调条 */
.sys-accent {
  position: absolute;
  inset: 0 0 auto 0;
  height: 3px;
  background: linear-gradient(90deg, var(--color-primary), var(--color-primary-press) 60%, transparent);
}

/* hero */
.sys-hero {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: var(--space-3);
}
.sys-brand {
  display: flex;
  align-items: center;
  gap: 12px;
  min-width: 0;
}
.sys-glyph {
  width: 40px;
  height: 40px;
  border-radius: var(--rounded, 10px);
  display: grid;
  place-items: center;
  background: linear-gradient(140deg, var(--color-primary), var(--color-primary-press));
  color: #fff;
  font-family: var(--font-mono);
  font-weight: 700;
  font-size: 0.92rem;
  box-shadow: 0 6px 18px -4px var(--color-primary-soft);
  flex: none;
}
.sys-brand-text {
  display: flex;
  flex-direction: column;
  gap: 1px;
  min-width: 0;
}
.sys-brand-name {
  font-size: var(--text-body);
  font-weight: 700;
  color: var(--color-text);
  letter-spacing: -0.01em;
}
.sys-brand-tag {
  font-size: var(--text-micro);
  color: var(--color-faint);
}

/* 状态药丸 */
.sys-pill {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  flex: none;
  font-size: var(--text-micro);
  font-weight: 600;
  padding: 4px 10px 4px 8px;
  border-radius: 999px;
  border: 1px solid transparent;
  white-space: nowrap;
}
.sys-pill-dot {
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: currentColor;
  flex: none;
}
.sys-pill--neutral {
  color: var(--color-dim);
  background: var(--color-inset);
  border-color: var(--color-border);
}
.sys-pill--checking {
  color: var(--color-dim);
  background: var(--color-inset);
  border-color: var(--color-border);
}
.sys-pill--checking .sys-pill-dot {
  animation: sys-blink 1s ease-in-out infinite;
}
.sys-pill--ok {
  color: var(--color-success);
  background: var(--color-green-soft);
  border-color: var(--color-green-line);
}
.sys-pill--update {
  color: var(--color-primary);
  background: var(--color-primary-soft);
  border-color: var(--color-primary);
}
.sys-pill--update .sys-pill-dot {
  animation: sys-pulse 1.5s ease-out infinite;
}
.sys-pill--dev {
  color: var(--color-amber);
  background: var(--color-amber-soft);
  border-color: var(--color-amber-line);
}
.sys-pill--err {
  color: var(--color-danger);
  background: var(--color-danger-soft);
  border-color: var(--color-red-line, var(--color-danger));
}

/* 版本号 + 操作 */
.sys-version-row {
  display: flex;
  align-items: flex-end;
  justify-content: space-between;
  gap: var(--space-3);
  flex-wrap: wrap;
}
.sys-version-block {
  display: flex;
  flex-direction: column;
  gap: 3px;
}
.sys-version-cap {
  font-size: var(--text-micro);
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.1em;
  color: var(--color-faint);
}
.sys-version-num {
  font-size: var(--text-kpi);
  font-weight: 800;
  line-height: 1;
  letter-spacing: -0.03em;
  color: var(--color-text);
  font-variant-numeric: tabular-nums;
  font-family: var(--font-mono);
}
.sys-version-num.is-dev {
  color: var(--color-dim);
}
.sys-btn-icon {
  margin-right: 1px;
}

/* 元数据 */
.sys-meta {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: var(--space-3) var(--space-5);
  margin: 0;
  padding-top: var(--space-4);
  border-top: 1px solid var(--color-border);
}
.sys-meta-item {
  display: flex;
  flex-direction: column;
  gap: 3px;
  min-width: 0;
}
.sys-meta-item dt {
  font-size: var(--text-micro);
  color: var(--color-faint);
  text-transform: uppercase;
  letter-spacing: 0.07em;
}
.sys-meta-item dd {
  margin: 0;
  font-size: var(--text-caption);
  color: var(--color-text-soft);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.sys-meta-item dd.mono {
  font-family: var(--font-mono);
  font-size: var(--text-label);
}

.sys-inline-err {
  font-size: var(--text-caption);
  color: var(--color-danger);
  margin: -4px 0 0;
}

/* ── 升级强调卡 ─────────────────────────── */
.sys-upgrade {
  position: relative;
  border: 1px solid var(--color-primary);
  border-radius: var(--radius-lg);
  padding: var(--space-4) var(--space-5);
  background:
    linear-gradient(180deg, var(--color-primary-soft), transparent 70%),
    var(--color-card);
  box-shadow: 0 10px 30px -18px var(--color-primary);
  display: flex;
  flex-direction: column;
  gap: var(--space-3);
}
.sys-upgrade-head {
  display: flex;
  align-items: center;
  gap: 14px;
}
.sys-upgrade-icon {
  width: 38px;
  height: 38px;
  border-radius: 50%;
  display: grid;
  place-items: center;
  background: var(--color-primary);
  color: #fff;
  flex: none;
  box-shadow: 0 6px 16px -4px var(--color-primary-soft);
  animation: sys-bob 2.4s ease-in-out infinite;
}
.sys-upgrade-meta {
  flex: 1;
  min-width: 0;
}
.sys-upgrade-title {
  font-size: var(--text-body);
  font-weight: 700;
  color: var(--color-text);
  letter-spacing: -0.01em;
}
.sys-vjump {
  display: flex;
  align-items: center;
  gap: 7px;
  margin-top: 5px;
  flex-wrap: wrap;
}
.sys-vtag {
  font-family: var(--font-mono);
  font-size: var(--text-micro);
  font-weight: 600;
  padding: 2px 8px;
  border-radius: 6px;
}
.sys-vtag--cur {
  color: var(--color-dim);
  background: var(--color-inset);
  border: 1px solid var(--color-border);
}
.sys-vtag--new {
  color: var(--color-primary);
  background: var(--color-primary-soft);
  border: 1px solid var(--color-primary);
}
.sys-varrow {
  color: var(--color-faint);
  font-weight: 700;
}
.sys-pubdate {
  font-size: var(--text-micro);
  color: var(--color-faint);
}

/* 升级操作组:立即更新(主)+ 查看发布(次,ghost 链接) */
.sys-upgrade-actions {
  display: flex;
  align-items: center;
  gap: 10px;
  flex: none;
}
.sys-cta-ghost {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  font-size: var(--text-label);
  font-weight: 600;
  color: var(--color-primary);
  text-decoration: none;
  white-space: nowrap;
  transition: color var(--duration-fast);
}
.sys-cta-ghost:hover {
  color: var(--color-primary-press);
  text-decoration: underline;
}

/* 自动更新进行态 */
.sys-update-state {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: var(--space-3) var(--space-4);
  border-radius: var(--radius-md);
  font-size: var(--text-caption);
  border: 1px solid transparent;
}
.sys-update-state--busy {
  background: var(--color-primary-soft);
  border-color: var(--color-primary);
  color: var(--color-text);
}
.sys-update-state--manual {
  flex-direction: column;
  align-items: stretch;
  gap: var(--space-2);
  background: var(--color-amber-soft);
  border-color: var(--color-amber-line);
  color: var(--color-text);
}
.sys-update-state-msg {
  margin: 0;
  color: var(--color-text-soft);
}
.sys-update-state--err {
  background: var(--color-danger-soft);
  border-color: var(--color-red-line, var(--color-danger));
  color: var(--color-danger);
}
.sys-spinner-dark {
  width: 14px;
  height: 14px;
  border: 2px solid var(--color-primary-soft);
  border-top-color: var(--color-primary);
  border-radius: 50%;
  animation: sys-spin 0.7s linear infinite;
  flex: none;
}
@keyframes sys-spin {
  to {
    transform: rotate(360deg);
  }
}

/* docker 升级命令 + 复制 */
.sys-cmd {
  display: flex;
  align-items: center;
  gap: 8px;
  background: var(--color-inset);
  border: 1px solid var(--color-border);
  border-radius: var(--radius-sm);
  padding: 6px 6px 6px 12px;
}
.sys-cmd code {
  flex: 1;
  font-family: var(--font-mono);
  font-size: var(--text-micro);
  color: var(--color-text);
  overflow-x: auto;
  white-space: nowrap;
}
.sys-cmd-copy {
  flex: none;
  padding: 4px 10px;
  font-size: var(--text-micro);
  font-weight: 600;
  color: var(--color-primary);
  background: var(--color-card);
  border: 1px solid var(--color-border);
  border-radius: var(--radius-sm);
  cursor: pointer;
  transition:
    background var(--duration-fast),
    border-color var(--duration-fast);
}
.sys-cmd-copy:hover {
  border-color: var(--color-primary);
  background: var(--color-primary-soft);
}

/* 更新说明折叠 */
.sys-notes-wrap {
  border-top: 1px dashed var(--color-border);
  padding-top: var(--space-3);
}
.sys-notes-toggle {
  display: inline-flex;
  align-items: center;
  gap: 5px;
  background: none;
  border: none;
  padding: 0;
  cursor: pointer;
  font-size: var(--text-label);
  font-weight: 600;
  color: var(--color-primary);
  transition: color var(--duration-fast);
}
.sys-notes-toggle:hover {
  color: var(--color-primary-press);
}
.sys-chevron {
  transition: transform var(--duration-fast) var(--ease-out-expo, ease);
}
.sys-chevron.open {
  transform: rotate(90deg);
}
.sys-notes {
  margin: var(--space-3) 0 0;
  padding: var(--space-3) var(--space-4);
  max-height: 220px;
  overflow: auto;
  background: var(--color-inset);
  border: 1px solid var(--color-border);
  border-radius: var(--radius-sm);
  font-family: var(--font-mono);
  font-size: var(--text-micro);
  line-height: 1.6;
  color: var(--color-text-soft);
  white-space: pre-wrap;
  word-break: break-word;
}

/* ── 动效 ───────────────────────────────── */
@keyframes sys-blink {
  0%, 100% { opacity: 1; }
  50% { opacity: 0.3; }
}
@keyframes sys-pulse {
  0% { box-shadow: 0 0 0 0 var(--color-primary-soft); }
  100% { box-shadow: 0 0 0 6px transparent; }
}
@keyframes sys-bob {
  0%, 100% { transform: translateY(0); }
  50% { transform: translateY(-3px); }
}
.sys-rise-enter-active,
.sys-rise-leave-active {
  transition:
    opacity var(--duration-normal),
    transform var(--duration-normal) var(--ease-out-expo, ease);
}
.sys-rise-enter-from,
.sys-rise-leave-to {
  opacity: 0;
  transform: translateY(-6px);
}

@media (prefers-reduced-motion: reduce) {
  .sys-upgrade-icon,
  .sys-pill-dot {
    animation: none;
  }
}

/* ─── 运行数据保留 ───────────────────────────────────────────────────────────── */
.rt-head {
  display: flex;
  align-items: flex-start;
  justify-content: space-between;
  gap: 16px;
}
.rt-switch-wrap { display: flex; align-items: center; gap: 8px; flex: none; }
.rt-switch-text { font-size: 12px; color: var(--color-text-muted); white-space: nowrap; }
.rt-title {
  font-size: 1rem;
  font-weight: 600;
  color: var(--color-text);
  margin: 0 0 4px;
}
.rt-sub {
  font-size: 0.82rem;
  color: var(--color-faint);
  margin: 0;
  max-width: 52ch;
}
.rt-switch {
  position: relative;
  flex: none;
  width: 40px;
  height: 22px;
  border-radius: 999px;
  border: none;
  cursor: pointer;
  background: var(--color-border);
  transition: background var(--duration-fast);
}
.rt-switch--on { background: var(--color-primary); }
.rt-switch:disabled { opacity: 0.55; cursor: default; }
.rt-switch:focus-visible { outline: 2px solid var(--color-primary); outline-offset: 2px; }
.rt-switch-knob {
  position: absolute;
  top: 3px;
  left: 3px;
  width: 16px;
  height: 16px;
  border-radius: 50%;
  background: #fff;
  transition: transform var(--duration-fast);
}
.rt-switch--on .rt-switch-knob { transform: translateX(18px); }

.rt-fields {
  display: flex;
  gap: 24px;
  flex-wrap: wrap;
  margin-top: 18px;
  transition: opacity var(--duration-fast);
}
.rt-fields--off { opacity: 0.5; }
.rt-field {
  display: flex;
  flex-direction: column;
  gap: 6px;
  min-width: 180px;
}
.rt-label {
  font-size: 0.82rem;
  font-weight: 500;
  color: var(--color-dim);
}
.rt-input {
  width: 120px;
  padding: 7px 10px;
  border: 1px solid var(--color-border);
  border-radius: 8px;
  background: var(--color-surface);
  color: var(--color-text);
  font-size: 0.9rem;
}
.rt-input:focus { outline: 2px solid var(--color-primary); outline-offset: -1px; }
.rt-input:disabled { opacity: 0.6; }
.rt-hint {
  font-size: 0.74rem;
  color: var(--color-faint);
}
.rt-warn {
  margin: 16px 0 0;
  font-size: 0.78rem;
  color: var(--color-faint);
  border-left: 2px solid var(--color-border);
  padding-left: 10px;
}
/* ─── 升级源 ─────────────────────────────────────────────────────────────────── */
.um-field {
  flex: 1 1 320px;
}
.um-input {
  width: 100%;
  font-family: var(--font-mono);
}
.um-effective {
  display: flex;
  flex-direction: column;
  gap: 4px;
  padding: 10px 12px;
  border: 1px solid var(--color-border);
  border-left: 3px solid var(--color-primary);
  border-radius: var(--radius-sm);
  background: var(--color-inset);
}
.um-effective-line {
  display: flex;
  align-items: baseline;
  gap: 8px;
  flex-wrap: wrap;
  min-width: 0;
}
.um-effective-url {
  font-family: var(--font-mono);
  font-size: var(--text-caption);
  color: var(--color-text);
  word-break: break-all;
}
.um-effective-origin {
  font-size: 0.74rem;
  color: var(--color-faint);
  white-space: nowrap;
}

.rt-actions {
  display: flex;
  align-items: center;
  justify-content: flex-end;
  gap: 12px;
  margin-top: 18px;
}
.rt-saved { font-size: 0.82rem; color: var(--color-ok); }
.rt-err { font-size: 0.82rem; color: var(--color-danger, #e5484d); }

/* ─── 磁盘清理(手动触发) ─────────────────────────────────────────────────── */
.mt-push-toggle { margin: 4px 0 0; align-items: baseline; gap: 8px; }
.mt-list { display: flex; flex-direction: column; gap: 10px; margin: 12px 0 4px; }
.mt-row {
  display: flex; align-items: center; justify-content: space-between; gap: 16px;
  padding: 10px 12px; border: 1px solid var(--color-border, #d1d5db); border-radius: 8px;
}
.mt-row-text { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
.mt-row-actions { display: flex; align-items: center; gap: 12px; flex-shrink: 0; }
.mt-result { font-size: 0.82rem; max-width: 320px; text-align: right; }
.mt-result--ok { color: var(--color-ok); }
.mt-result--err { color: var(--color-danger, #e5484d); }
.mt-detail { margin-top: 6px; font-size: 0.8rem; }
.mt-detail summary { cursor: pointer; color: var(--color-text-dim); user-select: none; }
.mt-steps { list-style: none; margin: 6px 0 0; padding: 0; display: flex; flex-direction: column; gap: 3px; }
/* code 片样式与 ServiceOpsPanel 等处同款:--color-code-bg 随主题切换,文字继承主题色。 */
.mt-steps code {
  padding: 0 4px; border-radius: 4px;
  background: var(--color-code-bg, #f3f4f6);
  font-size: 0.76rem; word-break: break-all;
}
.mt-steps li { display: flex; flex-wrap: wrap; gap: 6px; align-items: baseline; }
.mt-machine { font-weight: 600; }
.mt-step-err { color: var(--color-danger, #e5484d); }

/* ─── 界面语言 ───────────────────────────────────────────────────────────────── */
.lang-field {
  width: 220px;
}

/* ——— passkey rp config ——— */
.pk-toggle {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 13px;
  cursor: pointer;
}
.pk-toggle input {
  width: 16px;
  height: 16px;
  accent-color: var(--color-primary, #3b82f6);
}
.pk-grid {
  display: grid;
  grid-template-columns: 1fr 1fr;
  gap: 12px;
}
@media (max-width: 720px) {
  .pk-grid {
    grid-template-columns: 1fr;
  }
}
.pk-field {
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.pk-field__label {
  font-size: 12.5px;
  color: var(--color-text-dim);
}
.pk-input {
  padding: 9px 12px;
  border-radius: 9px;
  border: 1px solid var(--color-border, #e5e7eb);
  background: var(--color-surface, #fff);
  font-size: 13px;
  font-family: inherit;
  outline: none;
}
.pk-input:focus {
  border-color: var(--color-primary, #3b82f6);
}
.pk-input:disabled {
  opacity: 0.55;
  cursor: not-allowed;
}
.pk-note {
  font-size: 12px;
  color: var(--color-text-dim);
}
.pk-error {
  font-size: 12.5px;
  color: #ef4444;
}
.pk-actions {
  display: flex;
}
</style>
