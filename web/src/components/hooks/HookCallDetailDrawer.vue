<script setup lang="ts">
/**
 * HookCallDetailDrawer — Hook 调用详情抽屉(右侧滑入)。
 *
 * 展示:基本信息 / 错误 / 上下文 / 请求 / 响应 / 请求头(后端已脱敏,前端原样展示)/
 * 原始请求体(rawBodyText 优先,二进制以 Base64 展示并标注编码;截断有标记)/ 子调用。
 * 复制:各 JSON 段与原始体一键复制;Clipboard API 不可用时降级为手动复制对话框
 * (复用 CopyTextDialog + utils/clipboard 的既有模式)。
 * 子调用/父调用点击后经 `navigate` 事件交由父面板切换查看目标(抽屉按 invocationId
 * 变化重新拉取),Escape 关闭。
 */
import { ref, computed, shallowRef, watch, onMounted, onBeforeUnmount } from 'vue'
import { useI18n } from 'vue-i18n'
import { useRouter } from 'vue-router'
import { getHook, type HookDetail, type HookSummary } from '../../api/hooks'
import { HttpError } from '../../api/http'
import { copyText } from '../../utils/clipboard'
import { formatHookTime, formatHookDuration, formatHookBytes, hookStatusTone } from './hookFormat'
import CopyTextDialog from '../ops/CopyTextDialog.vue'

// ─── Props / emits ────────────────────────────────────────────────────────────

const props = defineProps<{
  projectId: string
  invocationId: string
}>()

const emit = defineEmits<{
  (e: 'close'): void
  /** 请求切换到另一条调用(子调用 / 父调用)。 */
  (e: 'navigate', invocationId: string): void
}>()

const { t } = useI18n()
const router = useRouter()

/** 关联运行 → 运行详情页(与列表页一致的跳转语义)。 */
function openRun(runId: string): void {
  void router.push(`/runs/${runId}`)
}

// ─── 数据加载 ─────────────────────────────────────────────────────────────────

type ViewState = 'loading' | 'loaded' | 'error'
const viewState = ref<ViewState>('loading')
const errorMsg = ref('')
const detail = ref<HookDetail | null>(null)
const children = ref<HookSummary[]>([])

let generation = 0

async function load(): Promise<void> {
  const gen = ++generation
  const projectId = props.projectId
  const invocationId = props.invocationId
  viewState.value = 'loading'
  errorMsg.value = ''
  try {
    const res = await getHook(projectId, invocationId)
    if (gen !== generation) return
    detail.value = res.item
    children.value = res.children
    viewState.value = 'loaded'
  } catch (err) {
    if (gen !== generation) return
    errorMsg.value = err instanceof HttpError
      ? (err.apiError?.message ?? t('projectHooks.drawerLoadFailedStatus', { status: err.status }))
      : t('projectHooks.drawerLoadFailed')
    viewState.value = 'error'
  }
}

watch(() => [props.projectId, props.invocationId] as const, () => { void load() }, { immediate: true })

// ─── 展示派生 ─────────────────────────────────────────────────────────────────

/** 任意值为空(空串/null/undefined)→ 显示占位符。 */
function nv(v: string | number | null | undefined): string {
  return v === null || v === undefined || v === '' ? t('projectHooks.noValue') : String(v)
}

/** JSON 段 pretty-print;空对象显示空对象字面量,异常值降级为 String。 */
function prettyJson(obj: unknown): string {
  if (obj === null || obj === undefined) return ''
  try {
    return JSON.stringify(obj, null, 2)
  } catch {
    return String(obj)
  }
}

const contextText = computed(() => prettyJson(detail.value?.context))
const requestText = computed(() => prettyJson(detail.value?.request))
const responseText = computed(() => prettyJson(detail.value?.response))

/** 请求头来自 request.headers(后端脱敏后下发;前端只读展示,空则不渲染该区块)。 */
const headerEntries = computed<Array<[string, string]>>(() => {
  const h = detail.value?.request?.headers
  if (h && typeof h === 'object' && !Array.isArray(h)) {
    return Object.entries(h as Record<string, unknown>).map(([k, v]) => [k, String(v)])
  }
  return []
})

/** 原始体展示:文本优先;否则 Base64(标注编码)。null = 无请求体。 */
const rawBodyText = computed(() => detail.value?.rawBodyText)
const rawBodyBase64 = computed(() => detail.value?.rawBodyBase64)
const rawBodyDisplay = computed<string | null>(() => {
  if (typeof rawBodyText.value === 'string') return rawBodyText.value
  if (typeof rawBodyBase64.value === 'string') return rawBodyBase64.value
  return null
})

// ─── 复制(成功即时反馈;失败降级手动复制对话框)────────────────────────────────

const copiedKey = ref<string | null>(null)
let copyTimer: ReturnType<typeof setTimeout> | null = null
const manualCopyText = shallowRef<string | null>(null)

function flashCopied(key: string): void {
  copiedKey.value = key
  if (copyTimer) clearTimeout(copyTimer)
  copyTimer = setTimeout(() => { copiedKey.value = null }, 2200)
}

async function copyWithFeedback(key: string, text: string): Promise<void> {
  if (!text) return
  if (await copyText(text)) {
    flashCopied(key)
  } else {
    manualCopyText.value = text
  }
}

function copyId(): void {
  if (detail.value) void copyWithFeedback('id', detail.value.id)
}
function copyContext(): void {
  void copyWithFeedback('context', contextText.value)
}
function copyRequest(): void {
  void copyWithFeedback('request', requestText.value)
}
function copyResponse(): void {
  void copyWithFeedback('response', responseText.value)
}
function copyRawBody(): void {
  if (rawBodyDisplay.value !== null) void copyWithFeedback('rawbody', rawBodyDisplay.value)
}

// ─── 关闭与跳转 ───────────────────────────────────────────────────────────────

function onKeydown(e: KeyboardEvent): void {
  if (e.key === 'Escape') emit('close')
}
onMounted(() => { window.addEventListener('keydown', onKeydown) })
onBeforeUnmount(() => {
  window.removeEventListener('keydown', onKeydown)
  if (copyTimer) clearTimeout(copyTimer)
})

function copyLabel(key: string): string {
  return copiedKey.value === key ? t('projectHooks.copied') : t('projectHooks.copyJson')
}
</script>

<template>
  <div class="drawer-scrim">
    <aside class="drawer" role="dialog" :aria-label="t('projectHooks.drawerAria')">
      <!-- ─── 头部:类型 + 状态 + ID ──────────────────────────────────────── -->
      <header class="drawer__head">
        <div class="drawer__title">
          <span v-if="detail" class="drawer__type mono">{{ detail.type }}</span>
          <span
            v-if="detail"
            class="hstatus"
            :class="`hstatus--${hookStatusTone(detail.status)}`"
          >
            <span class="hstatus-dot" aria-hidden="true"/>
            {{ t(`projectHooks.statuses.${detail.status}`) }}
          </span>
          <span v-if="detail" class="drawer__id mono" :title="detail.id">{{ detail.id }}</span>
          <button
            v-if="detail"
            class="copy-mini"
            :class="{ 'copy-mini--done': copiedKey === 'id' }"
            :aria-label="copiedKey === 'id' ? t('projectHooks.copied') : t('projectHooks.copyId')"
            @click="copyId"
          >
            {{ copiedKey === 'id' ? t('projectHooks.copied') : t('projectHooks.copyIdShort') }}
          </button>
        </div>
        <button class="drawer__close" :aria-label="t('projectHooks.closeAria')" @click="emit('close')">✕</button>
      </header>

      <!-- ─── 主体 ───────────────────────────────────────────────────────── -->
      <div class="drawer__body">
        <div v-if="viewState === 'loading'" class="drawer__hint" aria-busy="true">{{ t('projectHooks.loading') }}</div>
        <div v-else-if="viewState === 'error'" class="drawer__hint drawer__hint--err">
          ⚠ {{ errorMsg }}
          <button class="retry-link" @click="load">{{ t('projectHooks.retry') }}</button>
        </div>

        <template v-else-if="detail">
          <!-- 基本信息 -->
          <section class="sec" aria-labelledby="hooks-drawer-meta">
            <h3 id="hooks-drawer-meta" class="sec__title">{{ t('projectHooks.sectionMeta') }}</h3>
            <dl class="meta-grid">
              <div class="meta-item"><dt>{{ t('projectHooks.metaStartedAt') }}</dt><dd class="mono">{{ formatHookTime(detail.startedAt) }}</dd></div>
              <div class="meta-item"><dt>{{ t('projectHooks.metaFinishedAt') }}</dt><dd class="mono">{{ formatHookTime(detail.finishedAt) }}</dd></div>
              <div class="meta-item"><dt>{{ t('projectHooks.metaDuration') }}</dt><dd class="mono">{{ formatHookDuration(detail.durationMs) }}</dd></div>
              <div class="meta-item"><dt>{{ t('projectHooks.metaAttempt') }}</dt><dd class="mono">{{ detail.attempt }}</dd></div>
              <div class="meta-item">
                <dt>{{ t('projectHooks.metaStage') }}</dt>
                <dd>{{ nv(detail.stageName) }}<span v-if="detail.stageId" class="meta-sub mono">{{ detail.stageId }}</span></dd>
              </div>
              <div class="meta-item"><dt>{{ t('projectHooks.metaJob') }}</dt><dd class="mono">{{ nv(detail.jobId) }}</dd></div>
              <div class="meta-item">
                <dt>{{ t('projectHooks.metaRun') }}</dt>
                <dd>
                  <button v-if="detail.runId" class="link mono" :title="t('projectHooks.viewRun')" @click="openRun(detail.runId)">
                    {{ detail.runId }}
                  </button>
                  <span v-else>{{ t('projectHooks.noValue') }}</span>
                </dd>
              </div>
              <div class="meta-item">
                <dt>{{ t('projectHooks.metaParent') }}</dt>
                <dd>
                  <button v-if="detail.parentId" class="link mono" @click="emit('navigate', detail.parentId)">
                    {{ t('projectHooks.parentLink') }}
                  </button>
                  <span v-else class="mono">{{ t('projectHooks.noValue') }}</span>
                </dd>
              </div>
              <div class="meta-item"><dt>{{ t('projectHooks.metaCorrelation') }}</dt><dd class="mono">{{ nv(detail.correlationId) }}</dd></div>
              <div class="meta-item">
                <dt>{{ t('projectHooks.metaBodySize') }}</dt>
                <dd class="mono">
                  {{ formatHookBytes(detail.rawBodySize) }}
                  <span v-if="detail.rawBodyTruncated" class="trunc-chip">{{ t('projectHooks.truncatedBadge') }}</span>
                </dd>
              </div>
            </dl>
          </section>

          <!-- 错误 -->
          <section v-if="detail.error" class="sec" aria-labelledby="hooks-drawer-error">
            <h3 id="hooks-drawer-error" class="sec__title sec__title--err">{{ t('projectHooks.sectionError') }}</h3>
            <pre class="code-pre code-pre--err mono">{{ detail.error }}</pre>
          </section>

          <!-- 上下文 -->
          <section v-if="contextText" class="sec" aria-labelledby="hooks-drawer-context">
            <div class="sec__head">
              <h3 id="hooks-drawer-context" class="sec__title">{{ t('projectHooks.sectionContext') }}</h3>
              <button class="copy-mini" :class="{ 'copy-mini--done': copiedKey === 'context' }" @click="copyContext">{{ copyLabel('context') }}</button>
            </div>
            <pre class="code-pre mono">{{ contextText }}</pre>
          </section>

          <!-- 请求 -->
          <section v-if="requestText" class="sec" aria-labelledby="hooks-drawer-request">
            <div class="sec__head">
              <h3 id="hooks-drawer-request" class="sec__title">{{ t('projectHooks.sectionRequest') }}</h3>
              <button class="copy-mini" :class="{ 'copy-mini--done': copiedKey === 'request' }" @click="copyRequest">{{ copyLabel('request') }}</button>
            </div>
            <pre class="code-pre mono">{{ requestText }}</pre>
          </section>

          <!-- 响应 -->
          <section v-if="responseText" class="sec" aria-labelledby="hooks-drawer-response">
            <div class="sec__head">
              <h3 id="hooks-drawer-response" class="sec__title">{{ t('projectHooks.sectionResponse') }}</h3>
              <button class="copy-mini" :class="{ 'copy-mini--done': copiedKey === 'response' }" @click="copyResponse">{{ copyLabel('response') }}</button>
            </div>
            <pre class="code-pre mono">{{ responseText }}</pre>
          </section>

          <!-- 请求头(后端已脱敏) -->
          <section class="sec" aria-labelledby="hooks-drawer-headers">
            <h3 id="hooks-drawer-headers" class="sec__title">{{ t('projectHooks.sectionHeaders') }}</h3>
            <div v-if="headerEntries.length > 0" class="headers-list">
              <div v-for="[hk, hv] in headerEntries" :key="hk" class="header-row">
                <span class="header-key mono">{{ hk }}:</span>
                <span class="header-val mono">{{ hv }}</span>
              </div>
            </div>
            <p v-else class="sec__empty">{{ t('projectHooks.headersEmpty') }}</p>
          </section>

          <!-- 原始请求体 -->
          <section v-if="rawBodyDisplay !== null" class="sec" aria-labelledby="hooks-drawer-rawbody">
            <div class="sec__head">
              <h3 id="hooks-drawer-rawbody" class="sec__title">{{ t('projectHooks.sectionRawBody') }}</h3>
              <span v-if="detail.rawBodyTruncated" class="trunc-chip" :title="t('projectHooks.truncatedHint')">{{ t('projectHooks.truncatedBadge') }}</span>
              <span class="toolbar-grow" />
              <button
                class="copy-mini"
                :class="{ 'copy-mini--done': copiedKey === 'rawbody' }"
                :aria-label="copiedKey === 'rawbody' ? t('projectHooks.copied') : t('projectHooks.copyRawBody')"
                @click="copyRawBody"
              >
                {{ copiedKey === 'rawbody' ? t('projectHooks.copied') : t('projectHooks.copyRawBody') }}
              </button>
            </div>
            <p v-if="!rawBodyText && rawBodyBase64" class="sec__note">
              {{ t('projectHooks.rawBodyBase64Note', { encoding: detail.rawBodyEncoding }) }}
            </p>
            <p v-if="detail.rawBodyTruncated" class="sec__note">{{ t('projectHooks.truncatedHint') }}</p>
            <pre class="code-pre mono">{{ rawBodyDisplay }}</pre>
          </section>

          <!-- 子调用 -->
          <section class="sec" aria-labelledby="hooks-drawer-children">
            <h3 id="hooks-drawer-children" class="sec__title">{{ t('projectHooks.sectionChildren', { n: children.length }) }}</h3>
            <p v-if="children.length === 0" class="sec__empty">{{ t('projectHooks.childrenEmpty') }}</p>
            <ul v-else class="child-list">
              <li v-for="child in children" :key="child.id">
                <button
                  class="child-row"
                  :aria-label="t('projectHooks.childOpenAria', { id: child.id })"
                  @click="emit('navigate', child.id)"
                >
                  <span class="mono child-type">{{ child.type }}</span>
                  <span class="hstatus" :class="`hstatus--${hookStatusTone(child.status)}`">
                    <span class="hstatus-dot" aria-hidden="true"/>
                    {{ t(`projectHooks.statuses.${child.status}`) }}
                  </span>
                  <span class="mono child-time">{{ formatHookTime(child.startedAt) }}</span>
                  <span class="mono child-dur">{{ formatHookDuration(child.durationMs) }}</span>
                </button>
              </li>
            </ul>
          </section>
        </template>
      </div>
    </aside>
  </div>
  <CopyTextDialog v-if="manualCopyText !== null" :text="manualCopyText" @close="manualCopyText = null" />
</template>

<style scoped>
.drawer-scrim {
  position: fixed; inset: 0; z-index: 500;
  background: oklch(0% 0 0 / 0.42);
  display: flex; justify-content: flex-end;
  animation: scrimIn var(--duration-fast) var(--ease-out-expo);
}
@keyframes scrimIn { from { opacity: 0; } to { opacity: 1; } }
.drawer {
  width: min(880px, 94vw); height: 100%;
  display: flex; flex-direction: column;
  background: var(--color-card);
  border-left: 1px solid var(--color-border-strong);
  box-shadow: var(--shadow-modal);
  animation: drawerIn var(--duration-normal) var(--ease-out-expo);
}
@keyframes drawerIn { from { transform: translateX(24px); opacity: 0.4; } to { transform: translateX(0); opacity: 1; } }
@media (prefers-reduced-motion: reduce) { .drawer-scrim { animation: none; } .drawer { animation: none; } }

.drawer__head {
  display: flex; align-items: center; justify-content: space-between; gap: 12px;
  padding: 14px 18px; border-bottom: 1px solid var(--color-border);
}
.drawer__title { display: flex; align-items: center; gap: 9px; min-width: 0; flex-wrap: wrap; }
.drawer__type {
  font-size: 0.78rem; color: var(--color-cyan);
  background: var(--color-cyan-soft); border: 1px solid var(--color-cyan-line);
  padding: 2px 9px; border-radius: 999px;
}
.drawer__id { font-size: var(--text-micro, 0.72rem); color: var(--color-faint); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 260px; }
.drawer__close {
  flex-shrink: 0; width: 28px; height: 28px; border-radius: var(--rounded-sm, 6px);
  border: 1px solid var(--color-border); background: transparent; color: var(--color-dim);
  cursor: pointer; transition: all var(--duration-fast) var(--ease-out-expo);
}
.drawer__close:hover { color: var(--color-text); border-color: var(--color-text); }
.mono { font-family: var(--font-mono); }
.toolbar-grow { flex: 1; }

.drawer__body { flex: 1; min-height: 0; overflow: auto; padding: 14px 18px 20px; display: flex; flex-direction: column; gap: 16px; }
.drawer__hint { color: var(--color-faint); font-size: 0.82rem; padding: 10px 2px; }
.drawer__hint--err { color: var(--color-red); }
.retry-link { margin-left: 8px; background: none; border: none; color: var(--color-red); font-size: 0.82rem; font-weight: 600; cursor: pointer; padding: 0; text-decoration: underline; text-underline-offset: 2px; }

/* ─── 区块 ──────────────────────────────────────────────────── */
.sec { border: 1px solid var(--color-border); border-radius: var(--rounded-card, 10px); overflow: hidden; }
.sec__head { display: flex; align-items: center; gap: 8px; padding: 10px 14px 0; }
.sec__title { margin: 0; padding: 10px 14px 0; font-size: 0.78rem; font-weight: 600; color: var(--color-dim); text-transform: uppercase; letter-spacing: 0.04em; }
.sec__head .sec__title { padding: 0; flex: 1; }
.sec__title--err { color: var(--color-red); }
.sec__empty { margin: 8px 14px 12px; font-size: 0.78rem; color: var(--color-faint); }
.sec__note { margin: 8px 14px 0; font-size: 0.75rem; color: var(--color-faint); line-height: 1.5; }

.copy-mini {
  display: inline-flex; align-items: center; gap: 5px;
  height: 26px; padding: 0 10px; margin: 0;
  font-size: 0.72rem; font-weight: 500; font-family: var(--font-sans);
  color: var(--color-dim); background: var(--color-card-2);
  border: 1px solid var(--color-border-strong); border-radius: var(--rounded, 6px);
  cursor: pointer; white-space: nowrap; flex-shrink: 0;
  transition: border-color var(--duration-fast), color var(--duration-fast);
}
.copy-mini:hover { color: var(--color-text); border-color: var(--color-faint); }
.copy-mini--done { color: var(--color-green); border-color: var(--color-green-line); }

/* 基本信息:1px gap + 容器底色形成内部发丝线(末行不与区块外框叠线) */
.meta-grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(240px, 1fr)); gap: 1px; background: var(--color-border); margin: 10px 0 1px; }
.meta-item { background: var(--color-card); padding: 9px 14px; min-width: 0; }
.meta-item dt { font-size: 0.7rem; color: var(--color-faint); margin-bottom: 3px; }
.meta-item dd { margin: 0; font-size: 0.8rem; color: var(--color-text); overflow-wrap: anywhere; display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.meta-sub { font-size: 0.7rem; color: var(--color-faint); }
.link {
  font-size: 0.78rem; color: var(--color-primary); background: none; border: none;
  cursor: pointer; padding: 0; text-decoration: underline; text-underline-offset: 2px;
  overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 240px;
}
.link:hover { color: var(--color-primary-press, var(--color-primary)); }

/* 代码段 */
.code-pre {
  margin: 10px 14px 14px; padding: 12px 14px;
  background: var(--color-term, var(--color-inset));
  border: 1px solid var(--color-border); border-radius: var(--rounded, 6px);
  font-size: 0.75rem; line-height: 1.55;
  color: oklch(88% 0.01 250);
  white-space: pre-wrap; word-break: break-word;
  overflow: auto; max-height: 320px;
}
.code-pre--err { color: var(--color-red); border-color: var(--color-red-line); background: var(--color-red-soft); }

/* 请求头 */
.headers-list { padding: 6px 14px 12px; }
.header-row { display: flex; gap: 8px; padding: 3px 0; font-size: 0.76rem; min-width: 0; }
.header-key { color: var(--color-dim); flex-shrink: 0; }
.header-val { color: var(--color-text); overflow-wrap: anywhere; }

/* 截断标记 */
.trunc-chip {
  display: inline-block; font-size: 0.66rem; font-weight: 600; color: var(--color-amber);
  background: var(--color-amber-soft); border: 1px solid var(--color-amber-line);
  border-radius: 100px; padding: 1px 7px; white-space: nowrap;
}

/* 状态 chip:与列表/StatusBadge 同构 */
.hstatus {
  display: inline-flex; align-items: center; gap: 6px;
  font-size: 0.72rem; font-weight: 600; padding: 3px 9px 3px 8px;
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

/* 子调用 */
.child-list { list-style: none; margin: 6px 0 8px; padding: 0; }
.child-row {
  display: flex; align-items: center; gap: 12px; width: 100%;
  padding: 8px 14px; background: none; border: none; cursor: pointer;
  font-family: var(--font-sans); text-align: left;
  border-bottom: 1px solid var(--color-border);
  transition: background-color var(--duration-fast);
}
.child-list li:last-child .child-row { border-bottom: none; }
.child-row:hover { background: var(--color-inset); }
.child-row:focus-visible { outline: 2px solid var(--color-primary); outline-offset: -2px; }
.child-type { font-size: 0.74rem; color: var(--color-dim); flex: 1; min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.child-time { font-size: 0.72rem; color: var(--color-faint); white-space: nowrap; }
.child-dur { font-size: 0.72rem; color: var(--color-dim); white-space: nowrap; }
</style>
