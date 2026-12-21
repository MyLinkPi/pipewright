<script setup lang="ts">
/**
 * HookCallsPanel — 「接收记录」tab 面板:默认是 Webhook 接收记录(代码平台投递到接收端点的
 * 请求及处理结果);类型筛选切「全部类型」可查看其余 Hook 的执行历史。
 *
 * 加载/轮询门控:仅在 `active`(tab 激活)且页面可见(document.visibilityState)
 * 时拉取数据与轮询;切走 tab、切后台或卸载即停止,不产生后台请求。
 *
 * 翻页:稳定游标(before)顺序取「更早」记录,分页结果按页缓存 —— 轮询只刷新
 * 第一页(最新记录),已加载的更早页原位不动,行不会因新数据插入而漂移。
 * 手动刷新按每页各自的游标并行重取,保持分页状态。
 */
import { ref, computed, watch, onMounted, onBeforeUnmount } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRouter } from 'vue-router'
import { listHooks, HOOK_TYPES, HOOK_STATUSES, type HookSummary } from '../../api/hooks'
import { HttpError } from '../../api/http'
import { formatHookTime, formatHookDuration, formatHookBytes, hookStatusTone, estimateTextUnits } from './hookFormat'
import HookCallDetailDrawer from './HookCallDetailDrawer.vue'

// ─── Props / emits ────────────────────────────────────────────────────────────

const props = defineProps<{
  projectId: string
  /** 所属 tab 是否激活(与页面可见性共同门控加载/轮询)。 */
  active: boolean
}>()

const { t, te } = useI18n()
const router = useRouter()

// ─── 详情抽屉(Teleport 到 body;仅当前 tab 内可打开)───────────────────────────

const drawerId = ref<string | null>(null)

function openDetail(item: HookSummary): void {
  drawerId.value = item.id
}

function openRun(runId: string): void {
  void router.push(`/runs/${runId}`)
}

/** 抽屉内点子调用/父调用:换当前查看的调用(父面板持有抽屉状态)。 */
function onNavigateChild(id: string): void {
  drawerId.value = id
}

const retry = (): void => { void resetAndLoad() }

// ─── 常量 ─────────────────────────────────────────────────────────────────────

const PAGE_LIMIT = 50
const POLL_MS = 5000
const RUN_ID_DEBOUNCE_MS = 350

/** 默认视图 = Webhook 接收记录;其余 Hook 类型经类型筛选的「全部类型」查看。 */
const WEBHOOK_VIEW_TYPE = 'webhook.receive'
/** 类型筛选项:Webhook 接收 → 全部类型 → 其余类型。 */
const OTHER_HOOK_TYPES = HOOK_TYPES.filter((ty) => ty !== WEBHOOK_VIEW_TYPE)
/** 结果列的可见宽度:.cell-result-text 的 max-width 260px ≈ 20 个中文字宽,超过即可能被省略。 */
const RESULT_VISIBLE_UNITS = 20

// ─── 筛选 ─────────────────────────────────────────────────────────────────────

const filterType = ref(WEBHOOK_VIEW_TYPE)
const filterStatus = ref('')
const filterRunId = ref('')

/** 是否为默认的 Webhook 接收视图(决定标题、空态提示与列)。 */
const isWebhookView = computed(() => filterType.value === WEBHOOK_VIEW_TYPE)

function typeLabel(type: string): string {
  return t(`projectHooks.types.${type}`)
}
function statusLabel(status: string): string {
  return t(`projectHooks.statuses.${status}`)
}

/** Webhook 行的事件名(代码平台原始事件,如 Push Hook)。 */
function webhookEvent(item: HookSummary): string {
  const event = item.context?.event
  return typeof event === 'string' ? event : ''
}

/** Webhook 行的触发引用:分支(或标签)+ 短提交号。 */
function webhookRef(item: HookSummary): string {
  return [item.webhook?.branch, item.webhook?.commit?.slice(0, 7)].filter(Boolean).join(' · ')
}

/** 「结果」列:Webhook 行是处理结果(已触发运行 / 重复投递 / 分支不匹配 …);其余类型
 *  没有对应文案时原样显示后端的结果码(如 no_enabled_targets),至少可检索、可对日志。 */
function resultLabel(item: HookSummary): string {
  if (!item.outcome) return ''
  const key = `projectHooks.reasons.${item.outcome}`
  return te(key) ? t(key) : item.outcome
}

/** 仅当结果文本长到可能被限宽省略时才挂 title(完整值);短结果码放得下,不挂,
 *  免得悬停弹出与可见文本相同的内容。 */
function resultTitle(item: HookSummary): string | undefined {
  const label = resultLabel(item)
  return estimateTextUnits(label) > RESULT_VISIBLE_UNITS ? label : undefined
}

// ─── 列表状态(按页缓存,游标稳定)────────────────────────────────────────────

const pages = ref<HookSummary[][]>([])
const pageNexts = ref<(string | null)[]>([])

type LoadState = 'idle' | 'loading' | 'error'
const loadState = ref<LoadState>('idle')
const loadError = ref('')
const loadingMore = ref(false)
const refreshing = ref(false)
const pollFailed = ref(false)

/** 已加载页是否非空(驱动空态/表格切换)。 */
const items = computed<HookSummary[]>(() => pages.value.flat())
const hasMore = computed(() => {
  const last = pageNexts.value[pageNexts.value.length - 1]
  return !!last
})

/** 第 i 页的请求游标:第 0 页不带 before,之后用前一页返回的 nextBefore。 */
function cursorForPage(i: number): string | undefined {
  if (i === 0) return undefined
  const prev = pageNexts.value[i - 1]
  return prev ?? undefined
}

function currentParams(before?: string): {
  type?: string
  status?: string
  runId?: string
  before?: string
  limit: number
} {
  return {
    type: filterType.value || undefined,
    status: filterStatus.value || undefined,
    runId: filterRunId.value.trim() || undefined,
    before,
    limit: PAGE_LIMIT,
  }
}

// ─── 加载门控(active × 页面可见)─────────────────────────────────────────────

/** 本次会话是否已完成过首次加载(tab 激活期间只拉一次,切回不重复)。 */
const everLoaded = ref(false)
/** 浏览器页面可见性:后台标签页暂停加载/轮询。 */
const docVisible = ref(
  typeof document === 'undefined' ? true : document.visibilityState === 'visible',
)

function onVisibilityChange(): void {
  docVisible.value = document.visibilityState === 'visible'
  // 首次加载由 docVisible watcher 统一触发,这里只负责轮询启停,避免双重拉取。
  syncPolling()
}

// ─── 请求代际:快速切换筛选/项目时丢弃过期响应 ──────────────────────────────────

let generation = 0
let runIdDebounce: ReturnType<typeof setTimeout> | null = null

function clearRunIdDebounce(): void {
  if (runIdDebounce) {
    clearTimeout(runIdDebounce)
    runIdDebounce = null
  }
}

/** 重置并重新加载第一页(筛选变化 / 首次激活 / 首次失败重试)。 */
async function resetAndLoad(): Promise<void> {
  const gen = ++generation
  clearRunIdDebounce()
  // 旧代的加载更多/刷新请求已被代际作废,清掉其 loading 标记,避免按钮永久禁用。
  loadingMore.value = false
  refreshing.value = false
  pages.value = []
  pageNexts.value = []
  pollFailed.value = false
  loadState.value = 'loading'
  loadError.value = ''
  try {
    const res = await listHooks(props.projectId, currentParams())
    if (gen !== generation) return
    pages.value = [res.items]
    pageNexts.value = [res.nextBefore]
    everLoaded.value = true
    loadState.value = 'idle'
    syncPolling()
  } catch (err) {
    if (gen !== generation) return
    loadError.value = err instanceof HttpError
      ? (err.apiError?.message ?? t('projectHooks.loadFailedStatus', { status: err.status }))
      : t('projectHooks.loadFailed')
    loadState.value = 'error'
  }
}

/** 加载更早一页:用最后一页的 nextBefore 作为 before,结果追加,不打乱已有行。 */
async function loadMore(): Promise<void> {
  if (loadingMore.value || !hasMore.value) return
  const gen = generation
  const before = pageNexts.value[pageNexts.value.length - 1] as string
  loadingMore.value = true
  try {
    const res = await listHooks(props.projectId, currentParams(before))
    if (gen !== generation) return
    pages.value = [...pages.value, res.items]
    pageNexts.value = [...pageNexts.value, res.nextBefore]
  } catch {
    // 加载更多失败不打断已有数据;按钮恢复可点,用户可重试。
  } finally {
    if (gen === generation) loadingMore.value = false
  }
}

/** 手动刷新:按每页各自的游标并行重取,保持分页状态;失败保留旧数据并提示。 */
async function refreshAll(): Promise<void> {
  if (refreshing.value || pages.value.length === 0) {
    if (pages.value.length === 0) void resetAndLoad()
    return
  }
  const gen = generation
  refreshing.value = true
  try {
    const results = await Promise.all(
      pages.value.map((_, i) => listHooks(props.projectId, currentParams(cursorForPage(i)))),
    )
    if (gen !== generation) return
    pages.value = results.map((r) => r.items)
    pageNexts.value = results.map((r) => r.nextBefore)
    pollFailed.value = false
  } catch (err) {
    if (gen !== generation) return
    pollFailed.value = true
    if (err instanceof HttpError && err.apiError?.message) {
      loadError.value = err.apiError.message
    }
  } finally {
    if (gen === generation) refreshing.value = false
  }
}

/** 轮询:只重取第一页(最新记录);已加载的更早页保持稳定。失败静默,下周期重试。 */
async function pollLatest(): Promise<void> {
  if (pages.value.length === 0) return
  const gen = generation
  try {
    const res = await listHooks(props.projectId, currentParams())
    if (gen !== generation || pages.value.length === 0) return
    pages.value = pages.value.map((p, i) => (i === 0 ? res.items : p))
    pageNexts.value = pageNexts.value.map((c, i) => (i === 0 ? res.nextBefore : c))
    pollFailed.value = false
  } catch {
    if (gen === generation) pollFailed.value = true
  }
}

// ─── 轮询定时器 ───────────────────────────────────────────────────────────────

let pollTimer: ReturnType<typeof setInterval> | null = null

function stopPolling(): void {
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
}

function syncPolling(): void {
  const shouldPoll = props.active && docVisible.value && everLoaded.value && loadState.value === 'idle'
  if (shouldPoll) {
    if (!pollTimer) pollTimer = setInterval(() => { void pollLatest() }, POLL_MS)
  } else {
    stopPolling()
  }
}

// ─── 生命周期与联动 ────────────────────────────────────────────────────────────

watch(() => props.active, (active) => {
  if (!active) {
    // 切走 tab:停轮询、收起抽屉(抽屉 Teleport 到 body,不能跨 tab 遗留)。
    drawerId.value = null
  } else if (docVisible.value && !everLoaded.value) {
    void resetAndLoad()
  }
  syncPolling()
})

watch(docVisible, () => {
  if (docVisible.value && props.active && !everLoaded.value) void resetAndLoad()
  syncPolling()
})

watch(() => props.projectId, () => {
  generation++
  clearRunIdDebounce()
  loadingMore.value = false
  refreshing.value = false
  everLoaded.value = false
  pages.value = []
  pageNexts.value = []
  drawerId.value = null
  filterType.value = WEBHOOK_VIEW_TYPE
  filterStatus.value = ''
  filterRunId.value = ''
  if (props.active && docVisible.value) void resetAndLoad()
})

// 类型/状态筛选:立即重查。运行 ID:输入防抖后重查。
watch([filterType, filterStatus], () => {
  if (!props.active || !everLoaded.value) return
  void resetAndLoad()
})

watch(filterRunId, () => {
  if (!props.active || !everLoaded.value) return
  clearRunIdDebounce()
  runIdDebounce = setTimeout(() => {
    runIdDebounce = null
    void resetAndLoad()
  }, RUN_ID_DEBOUNCE_MS)
})

onMounted(() => {
  document.addEventListener('visibilitychange', onVisibilityChange)
  if (props.active && docVisible.value && !everLoaded.value) void resetAndLoad()
  syncPolling()
})

onBeforeUnmount(() => {
  generation++
  document.removeEventListener('visibilitychange', onVisibilityChange)
  stopPolling()
  clearRunIdDebounce()
})
</script>

<template>
  <div class="hooks-panel">
    <!-- ─── 面板头 + 筛选工具条 ────────────────────────────────────────────── -->
    <section class="config-card" aria-labelledby="hooks-panel-heading">
      <div class="card-head">
        <span class="card-icon" aria-hidden="true">
          <svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9">
            <path d="M18 2a3 3 0 0 0-3 3c0 .8.3 1.5.9 2L13 12M6.5 12a3 3 0 1 0 3 3M12 20a3 3 0 1 0 0-6"/>
          </svg>
        </span>
        <h2 id="hooks-panel-heading" class="card-title">
          {{ isWebhookView ? t('projectHooks.panelTitle') : t('projectHooks.panelTitleAll') }}
        </h2>
        <span class="card-sub">{{ isWebhookView ? t('projectHooks.panelSub') : t('projectHooks.panelSubAll') }}</span>
        <span class="toolbar-grow" />
        <button
          class="refresh-btn"
          :disabled="refreshing"
          :aria-label="refreshing ? t('projectHooks.refreshing') : t('projectHooks.refresh')"
          @click="refreshAll"
        >
          <span v-if="refreshing" class="spinner" aria-hidden="true"/>
          <svg v-else width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
            <path d="M3 12a9 9 0 1 0 9-9 9.75 9.75 0 0 0-6.74 2.74L3 8"/><path d="M3 3v5h5"/>
          </svg>
          {{ refreshing ? t('projectHooks.refreshing') : t('projectHooks.refresh') }}
        </button>
      </div>

      <div class="filter-bar">
        <select v-model="filterType" class="filter-select" :aria-label="t('projectHooks.filterTypeAria')">
          <option :value="WEBHOOK_VIEW_TYPE">{{ typeLabel(WEBHOOK_VIEW_TYPE) }}</option>
          <option value="">{{ t('projectHooks.filterAllTypes') }}</option>
          <option v-for="ty in OTHER_HOOK_TYPES" :key="ty" :value="ty">{{ typeLabel(ty) }}</option>
        </select>
        <select v-model="filterStatus" class="filter-select" :aria-label="t('projectHooks.filterStatusAria')">
          <option value="">{{ t('projectHooks.filterAll') }}</option>
          <option v-for="st in HOOK_STATUSES" :key="st" :value="st">{{ statusLabel(st) }}</option>
        </select>
        <input
          v-model="filterRunId"
          class="filter-input mono"
          type="text"
          :placeholder="t('projectHooks.filterRunIdPlaceholder')"
          :aria-label="t('projectHooks.filterRunIdAria')"
          spellcheck="false"
        >
        <span class="filter-hint" :title="t('projectHooks.autoRefreshHint')">{{ t('projectHooks.autoRefreshHint') }}</span>
      </div>

      <!-- ─── 加载错误 ─────────────────────────────────────────────────────── -->
      <div v-if="loadState === 'error'" class="banner banner--error" role="alert">
        <svg width="15" height="15" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true">
          <circle cx="12" cy="12" r="9"/><path d="M12 8v4M12 16h.01"/>
        </svg>
        <span>{{ loadError || t('projectHooks.loadFailed') }}</span>
        <button class="banner-retry" @click="retry">{{ t('projectHooks.retry') }}</button>
      </div>
      <div v-else-if="pollFailed && items.length > 0" class="banner banner--warn" role="status">
        <span>{{ t('projectHooks.pollFailedHint') }}</span>
      </div>

      <!-- ─── 首次加载 ─────────────────────────────────────────────────────── -->
      <div v-if="loadState === 'loading'" class="panel-hint" aria-busy="true">{{ t('projectHooks.loading') }}</div>

      <!-- ─── 空态 ─────────────────────────────────────────────────────────── -->
      <div v-else-if="loadState === 'idle' && items.length === 0" class="empty-state">
        <p class="empty-title">{{ t('projectHooks.empty') }}</p>
        <p class="empty-hint">{{ isWebhookView ? t('projectHooks.emptyHint') : t('projectHooks.emptyHintAll') }}</p>
      </div>

      <!-- ─── 列表 ─────────────────────────────────────────────────────────── -->
      <template v-else-if="items.length > 0">
        <div class="table-wrap">
          <table class="hook-table">
            <thead>
              <tr>
                <th scope="col">{{ t('projectHooks.colTime') }}</th>
                <th v-if="isWebhookView" scope="col">{{ t('projectHooks.colRef') }}</th>
                <th v-else scope="col">{{ t('projectHooks.colType') }}</th>
                <th scope="col">{{ t('projectHooks.colStatus') }}</th>
                <th scope="col">{{ t('projectHooks.colResult') }}</th>
                <th v-if="!isWebhookView" scope="col">{{ t('projectHooks.colStage') }}</th>
                <th scope="col">{{ t('projectHooks.colRun') }}</th>
                <th v-if="!isWebhookView" scope="col">{{ t('projectHooks.colDuration') }}</th>
                <th scope="col">{{ t('projectHooks.colBody') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr
                v-for="item in items"
                :key="item.id"
                class="hook-row"
                tabindex="0"
                role="button"
                :aria-label="t('projectHooks.openDetailAria')"
                @click="openDetail(item)"
                @keydown.enter="openDetail(item)"
                @keydown.space.prevent="openDetail(item)"
              >
                <td class="mono cell-time">{{ formatHookTime(item.startedAt) }}</td>
                <td v-if="isWebhookView" class="cell-stage">
                  <span v-if="webhookEvent(item)" class="stage-name">{{ webhookEvent(item) }}</span>
                  <span v-if="webhookRef(item)" class="cell-ref mono">{{ webhookRef(item) }}</span>
                  <span v-if="!webhookEvent(item) && !webhookRef(item)" class="cell-faint">{{ t('projectHooks.noValue') }}</span>
                </td>
                <td v-else><span class="type-chip mono">{{ typeLabel(item.type) }}</span></td>
                <td>
                  <span class="hstatus" :class="`hstatus--${hookStatusTone(item.status)}`">
                    <span class="hstatus-dot" aria-hidden="true"/>
                    {{ statusLabel(item.status) }}
                  </span>
                </td>
                <td class="cell-result">
                  <span
                    v-if="resultLabel(item)"
                    class="cell-result-text"
                    :title="resultTitle(item)"
                  >{{ resultLabel(item) }}</span>
                  <span v-else class="cell-faint">{{ t('projectHooks.noValue') }}</span>
                </td>
                <td v-if="!isWebhookView" class="cell-stage">
                  <span v-if="item.stageName" class="stage-name">{{ item.stageName }}</span>
                  <span v-if="item.jobId" class="job-id mono">{{ item.jobId }}</span>
                  <span v-if="!item.stageName && !item.jobId" class="cell-faint">{{ t('projectHooks.noValue') }}</span>
                </td>
                <td>
                  <button
                    v-if="item.runId"
                    class="run-link mono"
                    :aria-label="t('projectHooks.runLinkAria', { id: item.runId })"
                    @click.stop="openRun(item.runId)"
                  >{{ item.runId }}</button>
                  <span v-else class="cell-faint">{{ t('projectHooks.noValue') }}</span>
                </td>
                <td v-if="!isWebhookView" class="mono">{{ formatHookDuration(item.durationMs) }}</td>
                <td class="cell-body">
                  <span class="mono">{{ formatHookBytes(item.rawBodySize) }}</span>
                  <span v-if="item.rawBodyTruncated" class="trunc-chip">{{ t('projectHooks.bodyTruncated') }}</span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>

        <!-- ─── 翻页脚注:稳定游标顺序取更早记录 ──────────────────────────────── -->
        <div class="list-foot">
          <span class="foot-count">{{ t('projectHooks.loadedCount', { n: items.length }) }}</span>
          <button
            v-if="hasMore"
            class="load-more"
            :disabled="loadingMore"
            @click="loadMore"
          >
            <span v-if="loadingMore" class="spinner spinner--dim" aria-hidden="true"/>
            {{ loadingMore ? t('projectHooks.loading') : t('projectHooks.loadMore') }}
          </button>
          <span v-else class="foot-nomore">{{ t('projectHooks.noMore') }}</span>
        </div>
      </template>
    </section>

    <!-- ─── 详情抽屉(Teleport 到 body;仅当前 tab 内可打开)────────────────── -->
    <HookCallDetailDrawer
      v-if="drawerId"
      :project-id="projectId"
      :invocation-id="drawerId"
      @close="drawerId = null"
      @navigate="onNavigateChild"
    />
  </div>
</template>

<style scoped>
.hooks-panel {
  display: flex;
  flex-direction: column;
  gap: var(--card-gap);
}
.config-card {
  background: var(--color-card);
  border: 1px solid var(--color-border);
  border-radius: var(--rounded-card);
  box-shadow: var(--shadow);
  overflow: hidden;
}
.card-head { display: flex; align-items: center; gap: 9px; padding: 14px 18px; border-bottom: 1px solid var(--color-border); }
.card-icon { width: 22px; height: 22px; border-radius: 6px; background: var(--color-primary-soft); color: var(--color-primary); display: grid; place-items: center; flex-shrink: 0; }
.card-title { font-size: 0.88rem; font-weight: 600; color: var(--color-text); }
.card-sub { margin-left: 6px; font-size: 0.75rem; color: var(--color-faint); font-weight: 400; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.toolbar-grow { flex: 1; }
.mono { font-family: var(--font-mono); }

/* ─── 工具条 ─────────────────────────────────────────────────── */
.refresh-btn {
  display: inline-flex; align-items: center; gap: 6px;
  height: 30px; padding: 0 12px;
  font-size: 0.78rem; font-weight: 500; font-family: var(--font-sans);
  color: var(--color-text); background: var(--color-card-2);
  border: 1px solid var(--color-border-strong); border-radius: var(--rounded);
  cursor: pointer; white-space: nowrap; flex-shrink: 0;
  transition: border-color var(--duration-fast), background-color var(--duration-fast);
}
.refresh-btn:hover:not(:disabled) { border-color: var(--color-faint); background: var(--color-inset); }
.refresh-btn:disabled { opacity: 0.5; cursor: not-allowed; }
.refresh-btn:focus-visible { outline: 2px solid var(--color-primary); outline-offset: 2px; }

.filter-bar {
  display: flex; align-items: center; gap: 8px; flex-wrap: wrap;
  padding: 10px 18px; border-bottom: 1px solid var(--color-border);
  background: var(--color-card-2);
}
.filter-select {
  height: 32px; max-width: 190px;
  background: var(--color-inset); color: var(--color-dim);
  border: 1px solid var(--color-border); border-radius: var(--rounded);
  padding: 0 8px; font-size: 0.78rem; font-family: var(--font-sans); cursor: pointer;
}
.filter-select:hover, .filter-select:focus { color: var(--color-text); }
.filter-select:focus { outline: none; border-color: var(--color-primary); }
.filter-input {
  height: 32px; width: 220px;
  background: var(--color-inset); border: 1px solid var(--color-border);
  border-radius: var(--rounded); padding: 0 10px;
  color: var(--color-text); font-size: 0.78rem;
}
.filter-input::placeholder { color: var(--color-faint); }
.filter-input:focus { outline: none; border-color: var(--color-primary); box-shadow: 0 0 0 3px var(--color-primary-soft); }
.filter-hint { margin-left: auto; font-size: 0.72rem; color: var(--color-faint); white-space: nowrap; }

/* ─── 横幅 / 提示 / 空态 ─────────────────────────────────────── */
.banner { display: flex; align-items: center; gap: 9px; margin: 12px 18px 0; padding: 10px 14px; border-radius: var(--rounded); font-size: 0.83rem; line-height: 1.5; }
.banner--error { background: var(--color-red-soft); border: 1px solid var(--color-red-line); color: var(--color-red); }
.banner--warn { background: var(--color-amber-soft); border: 1px solid var(--color-amber-line); color: var(--color-amber); }
.banner-retry { margin-left: auto; background: none; border: none; color: var(--color-red); font-size: 0.83rem; font-weight: 600; cursor: pointer; padding: 0; text-decoration: underline; text-underline-offset: 2px; }
.panel-hint { padding: 34px 18px; text-align: center; font-size: 0.82rem; color: var(--color-faint); }
.empty-state { padding: 48px 24px; text-align: center; }
.empty-title { font-size: 0.9rem; font-weight: 600; color: var(--color-dim); }
.empty-hint { margin-top: 6px; font-size: 0.78rem; color: var(--color-faint); line-height: 1.6; }

/* ─── 表格 ───────────────────────────────────────────────────── */
.table-wrap { overflow-x: auto; }
.hook-table { width: 100%; border-collapse: collapse; font-size: 0.8rem; }
.hook-table thead th {
  position: sticky; top: 0; z-index: 1;
  text-align: left; padding: 9px 14px;
  font-size: var(--text-caps, 0.68rem); font-weight: 600; text-transform: uppercase; letter-spacing: 0.04em;
  color: var(--color-faint); background: var(--color-card-2);
  border-bottom: 1px solid var(--color-border); white-space: nowrap;
}
.hook-table td { padding: 9px 14px; border-bottom: 1px solid var(--color-border); vertical-align: middle; }
.hook-row { cursor: pointer; transition: background-color var(--duration-fast); }
.hook-row:hover { background: var(--color-inset); }
.hook-row:focus-visible { outline: 2px solid var(--color-primary); outline-offset: -2px; }
.cell-time { white-space: nowrap; color: var(--color-dim); font-size: 0.76rem; }
.cell-stage { display: flex; flex-direction: column; gap: 2px; min-width: 0; }
.stage-name { color: var(--color-text); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 220px; }
.job-id { font-size: 0.7rem; color: var(--color-faint); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 220px; }
.cell-faint { color: var(--color-faint); }
.cell-ref { font-size: 0.74rem; color: var(--color-dim); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 220px; }
.cell-result { white-space: nowrap; font-size: 0.78rem; color: var(--color-text); }
/* 结果码多数是短枚举,但 run.diagnose 的 reason 是人读长句:限宽省略,完整值走 title。 */
.cell-result-text { display: inline-block; max-width: 260px; overflow: hidden; text-overflow: ellipsis; vertical-align: bottom; }
.cell-body { white-space: nowrap; }

.type-chip {
  display: inline-block; font-size: 0.72rem; color: var(--color-cyan);
  background: var(--color-cyan-soft); border: 1px solid var(--color-cyan-line);
  border-radius: 100px; padding: 2px 9px; white-space: nowrap;
}

/* 状态 chip:与 StatusBadge 同构(dot + 柔和底色 + 文字;非仅颜色)。 */
.hstatus {
  display: inline-flex; align-items: center; gap: 6px;
  font-size: 0.74rem; font-weight: 600; padding: 3px 9px 3px 8px;
  border-radius: var(--rounded-md, 6px); line-height: 1; white-space: nowrap;
}
.hstatus-dot { width: 6px; height: 6px; border-radius: 50%; flex-shrink: 0; }
.hstatus--success { color: var(--color-green); background: var(--color-green-soft); }
.hstatus--success .hstatus-dot { background: var(--color-green); }
.hstatus--failed { color: var(--color-red); background: var(--color-red-soft); border: 1px solid var(--color-red-line); }
.hstatus--failed .hstatus-dot { background: var(--color-red); }
.hstatus--running { color: var(--color-amber); background: var(--color-amber-soft); }
.hstatus--running .hstatus-dot { background: var(--color-amber); animation: hook-dot-pulse 1.1s ease-in-out infinite; }
.hstatus--partial { color: var(--color-amber); background: var(--color-amber-soft); border: 1px solid var(--color-amber-line); }
.hstatus--partial .hstatus-dot { background: var(--color-amber); }
.hstatus--neutral { color: var(--color-dim); background: var(--color-inset); }
.hstatus--neutral .hstatus-dot { background: var(--color-faint); }
@keyframes hook-dot-pulse { 0%, 100% { opacity: 1; } 50% { opacity: 0.35; } }
@media (prefers-reduced-motion: reduce) { .hstatus--running .hstatus-dot { animation: none; } }

.run-link {
  font-size: 0.74rem; color: var(--color-primary);
  background: none; border: none; cursor: pointer; padding: 0;
  text-decoration: underline; text-underline-offset: 2px;
  overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 140px;
}
.run-link:hover { color: var(--color-primary-press, var(--color-primary)); }
.run-link:focus-visible { outline: 2px solid var(--color-primary); outline-offset: 2px; border-radius: 2px; }

.trunc-chip {
  display: inline-block; margin-left: 7px;
  font-size: 0.66rem; font-weight: 600; color: var(--color-amber);
  background: var(--color-amber-soft); border: 1px solid var(--color-amber-line);
  border-radius: 100px; padding: 1px 7px; vertical-align: 1px;
}

/* ─── 脚注 ───────────────────────────────────────────────────── */
.list-foot { display: flex; align-items: center; gap: 12px; padding: 10px 18px; }
.foot-count { font-size: 0.74rem; color: var(--color-faint); }
.load-more {
  display: inline-flex; align-items: center; gap: 6px;
  height: 30px; padding: 0 14px;
  font-size: 0.78rem; font-weight: 500; font-family: var(--font-sans);
  color: var(--color-text); background: var(--color-card-2);
  border: 1px solid var(--color-border-strong); border-radius: var(--rounded);
  cursor: pointer; transition: border-color var(--duration-fast);
}
.load-more:hover:not(:disabled) { border-color: var(--color-faint); }
.load-more:disabled { opacity: 0.5; cursor: not-allowed; }
.foot-nomore { font-size: 0.74rem; color: var(--color-faint); }

/* ─── Spinner ────────────────────────────────────────────────── */
.spinner {
  display: inline-block; width: 12px; height: 12px;
  border: 2px solid color-mix(in oklab, var(--color-primary) 30%, transparent);
  border-top-color: var(--color-primary);
  border-radius: 50%; animation: hook-spin 0.7s linear infinite; flex-shrink: 0;
}
.spinner--dim { border-color: var(--color-border-strong); border-top-color: var(--color-dim); }
@keyframes hook-spin { to { transform: rotate(360deg); } }
@media (prefers-reduced-motion: reduce) { .spinner { animation: none; border-top-color: currentColor; } }
</style>
