<script setup lang="ts">
/*
  ObjectStorage.vue — 对象存储浏览(只读浏览 + 新建桶;顶部导航「对象存储」)。

  选择器分两级:实例 → 桶。
  - 实例 = 同一账户接入(type + endpoint + useSSL + AccessKeyId),按此去重;一个实例下可有
    多份配置(不同桶 / 前缀)。凭据属于实例,列桶与浏览都复用实例的代表配置。
  - 桶 = 账户下的全部桶(GET /api/object-stores/{id}/buckets)。已登记为配置的桶沿用该配置的
    pathPrefix(与流水线 oss_upload 的写入位置一致);未登记的桶按桶根浏览(后端按 bucket 覆盖)。
  桶内对象可能巨多:S3/OSS 协议没有随机跳页能力,采用 marker 游标分页 —— 每次请求单页返回,
  「上一页」用 marker 历史栈回放,绝不聚合全量。
  「新建桶」只在当前实例的账户下建桶并选中,不登记配置(流水线可用配置仍在设置页显式注册)。
*/
import { ref, computed, onMounted, nextTick } from 'vue'
import { useRoute } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { NIcon } from 'naive-ui'
import { CloudUpload, Folder, File as FileIcon, Refresh, ChevronLeft, ChevronRight, Plus } from '@vicons/tabler'
import {
  listObjectStores, listObjectStoreBuckets, browseObjectStore, createObjectStoreBucket,
  type ObjectStore, type BrowseObjectStoreResult,
} from '../api/objectStores'
import { HttpError } from '../api/http'
import { useToast } from '../composables/useToast'

const { t } = useI18n()
const toast = useToast()
const route = useRoute()

const errMsg = (err: unknown, fallback: string): string =>
  err instanceof HttpError ? (err.apiError?.message ?? fallback) : fallback

// ─── 实例(同一账户接入去重)────────────────────────────────────────────────────
/** 实例 = 同一账户接入;stores 是该实例下已登记的配置(不同桶 / 前缀)。 */
interface StoreInstance {
  key: string
  type: ObjectStore['type']
  endpoint: string
  useSSL: boolean
  accessKeyId: string
  /** 代表配置:优先取已绑凭据的一条,供列桶/浏览未登记桶复用。 */
  rep: ObjectStore
  stores: ObjectStore[]
}

const stores = ref<ObjectStore[]>([])
const currentInstanceKey = ref('')
const loadingStores = ref(true)

/** 实例键:同账户(type + endpoint + useSSL + AccessKeyId)归并,避免一个账户在实例下拉里重复出现。 */
function instanceKeyOf(s: ObjectStore): string {
  return [s.type, s.endpoint.toLowerCase(), s.useSSL ? 'tls' : 'plain', s.accessKeyId].join('|')
}

const instances = computed<StoreInstance[]>(() => {
  const byKey = new Map<string, StoreInstance>()
  for (const s of stores.value) {
    const key = instanceKeyOf(s)
    const hit = byKey.get(key)
    if (hit) {
      hit.stores.push(s)
      if (!hit.rep.credentialConfigured && s.credentialConfigured) hit.rep = s
    } else {
      byKey.set(key, {
        key, type: s.type, endpoint: s.endpoint, useSSL: s.useSSL, accessKeyId: s.accessKeyId,
        rep: s, stores: [s],
      })
    }
  }
  return [...byKey.values()]
})

const currentInstance = computed<StoreInstance | null>(
  () => instances.value.find((i) => i.key === currentInstanceKey.value) ?? null,
)

const typeLabels = computed<Record<ObjectStore['type'], string>>(() => ({
  aliyun_oss: t('objectStorage.typeAliyunOss'),
  rustfs: t('objectStorage.typeRustfs'),
}))

// ─── 桶(实例账户下的全部桶)────────────────────────────────────────────────────
/** 桶下拉项:store 非空 = 该桶已登记为配置(沿用其 pathPrefix),空 = 未登记(按桶根浏览)。 */
interface BucketOption {
  name: string
  store?: ObjectStore
}

const bucketOptions = ref<BucketOption[]>([])
const currentBucket = ref('')
const loadingBuckets = ref(false)
const bucketError = ref('')
// 请求序号:切换实例时旧请求可能后到,只认最后一次(避免旧实例的桶覆盖新实例的选择)。
let bucketReqSeq = 0

/** 当前桶对应的已登记配置(决定 pathPrefix 与浏览目标)。 */
const currentStore = computed<ObjectStore | null>(
  () => bucketOptions.value.find((b) => b.name === currentBucket.value)?.store ?? null,
)

// 配置级 pathPrefix 归一化后的完整形态(无首尾斜杠;空 = 未配置)。
const prefixBase = computed(() => (currentStore.value?.pathPrefix ?? '').replace(/^\/+|\/+$/g, ''))

// 浏览目标:已登记桶用其配置;未登记桶用实例代表配置 + bucket 覆盖。
const browseId = computed(
  () => currentStore.value?.id ?? currentInstance.value?.rep.id ?? '',
)

/** 拉取当前实例的桶:服务端列举 + 已登记配置兜底(列举失败/截断时配置里的桶仍可选)。 */
async function loadBuckets(preferred = ''): Promise<void> {
  const inst = currentInstance.value
  if (!inst) {
    bucketOptions.value = []
    currentBucket.value = ''
    return
  }
  const seq = ++bucketReqSeq
  // 已登记桶先建索引(同一桶多份配置时取首条)。
  const registered: BucketOption[] = []
  for (const s of inst.stores) {
    if (!registered.some((b) => b.name === s.bucket)) registered.push({ name: s.bucket, store: s })
  }
  loadingBuckets.value = true
  bucketError.value = ''
  try {
    const res = await listObjectStoreBuckets(inst.rep.id)
    if (seq !== bucketReqSeq) return // 已切走:丢弃过期响应
    const seen = new Set<string>()
    const merged: BucketOption[] = []
    for (const b of res.buckets) {
      seen.add(b.name)
      merged.push({ name: b.name, store: registered.find((r) => r.name === b.name)?.store })
    }
    for (const b of registered) if (!seen.has(b.name)) merged.push(b)
    bucketOptions.value = merged
  } catch (err) {
    if (seq !== bucketReqSeq) return
    // 列桶失败 → 退回已登记桶;错误提示在桶下拉下方展示,可重试。
    bucketOptions.value = registered
    bucketError.value = errMsg(err, t('objectStorage.errNetwork'))
  } finally {
    if (seq === bucketReqSeq) loadingBuckets.value = false
  }
  if (seq !== bucketReqSeq) return
  const names = bucketOptions.value.map((b) => b.name)
  const pick = [preferred, inst.rep.bucket ?? '', names[0] ?? '']
    .find((n) => n !== '' && names.includes(n))
  currentBucket.value = pick ?? ''
}

async function retryBuckets(): Promise<void> {
  await loadBuckets(currentBucket.value)
  if (currentBucket.value) void loadPage()
}

// 仅首次加载消费路由预选(?store=/?bucket=);之后刷新保留用户当前选择。
let initialSelectionDone = false

async function loadStores(): Promise<void> {
  loadingStores.value = true
  try {
    stores.value = await listObjectStores()
    // 支持 ?store=<id> 预选(设置页「浏览」按钮跳入);否则保留当前实例,最后回退首条。
    const wantedId = initialSelectionDone ? '' : String(route.query.store ?? '')
    const wanted = stores.value.find((s) => s.id === wantedId)
    const kept = instances.value.find((i) => i.key === currentInstanceKey.value)
    const nextKey = wanted ? instanceKeyOf(wanted) : (kept?.key ?? instances.value[0]?.key ?? '')
    if (nextKey !== currentInstanceKey.value) {
      currentInstanceKey.value = nextKey
      resetBrowse()
      currentBucket.value = ''
    }
    const prevBucket = currentBucket.value
    await loadBuckets(wanted ? String(route.query.bucket ?? wanted.bucket) : prevBucket)
    // 桶被切走(原桶已不存在)时,原目录前缀不再有意义。
    if (currentBucket.value !== prevBucket) resetBrowse()
    initialSelectionDone = true
    if (currentBucket.value) void loadPage()
  } catch (err) {
    toast.error(t('objectStorage.errLoadStores'), { detail: errMsg(err, t('objectStorage.errNetwork')) })
  } finally {
    loadingStores.value = false
  }
}

async function onInstanceChange(): Promise<void> {
  resetBrowse()
  currentBucket.value = ''
  await loadBuckets()
  if (currentBucket.value) void loadPage()
}

// ─── 目录与 marker 游标分页 ────────────────────────────────────────────────────
const prefix = ref('') // 当前目录(相对 pathPrefix;空 = 前缀根)
const PAGE_SIZES = [50, 100, 200]
const pageSize = ref(100)
const pageMarkers = ref<string[]>(['']) // 各页起始 marker(第 0 页 = 空)
const pageIdx = ref(0)
const result = ref<BrowseObjectStoreResult | null>(null)
const loading = ref(false)
const error = ref('')

// 当前目录的桶内完整前缀(pathPrefix + 当前目录,以 / 结尾;根为空)。
const fullPrefix = computed(() => {
  const parts = [prefixBase.value, prefix.value]
    .map((p) => p.replace(/^\/+|\/+$/g, ''))
    .filter((p) => p !== '')
  const joined = parts.join('/')
  return joined === '' ? '' : joined + '/'
})

// 面包屑:bucket(根) + pathPrefix 段 + 目录段;每层可点击跳回,rel 为相对 pathPrefix 的目录。
const crumbs = computed(() => {
  const segs = fullPrefix.value === '' ? [] : fullPrefix.value.slice(0, -1).split('/')
  const baseCount = prefixBase.value === '' ? 0 : prefixBase.value.split('/').length
  const out = [{ name: currentBucket.value, rel: '' }]
  segs.forEach((name, i) => {
    out.push({ name, rel: segs.slice(baseCount, i + 1).join('/') })
  })
  return out
})

// 桶内完整键 → 相对 pathPrefix 的形式(去掉配置前缀段)。
function relOf(fullKey: string): string {
  const base = prefixBase.value === '' ? '' : prefixBase.value + '/'
  return fullKey.startsWith(base) ? fullKey.slice(base.length) : fullKey
}

// 行显示名:去掉当前目录前缀后的段名(目录键以 / 结尾)。
function displayName(key: string): string {
  return key.slice(fullPrefix.value.length).replace(/\/$/, '')
}

function formatBytes(n: number): string {
  if (!n) return '—'
  if (n < 1024) return `${n} B`
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KiB`
  if (n < 1024 * 1024 * 1024) return `${(n / 1024 / 1024).toFixed(1)} MiB`
  return `${(n / 1024 / 1024 / 1024).toFixed(2)} GiB`
}

function formatTime(iso: string): string {
  if (!iso) return '—'
  const d = new Date(iso)
  return Number.isNaN(d.getTime()) ? '—' : d.toLocaleString()
}

// 浏览请求序号:切桶/翻页时旧响应可能后到,只认最后一次(避免旧目录内容覆盖新选择)。
let pageReqSeq = 0

function resetBrowse(): void {
  pageReqSeq++ // 让在途的浏览请求失效,避免旧目录结果落到新选择上
  prefix.value = ''
  pageMarkers.value = ['']
  pageIdx.value = 0
  result.value = null
  error.value = ''
}

async function loadPage(): Promise<void> {
  const id = browseId.value
  const bucket = currentBucket.value
  if (!id || !bucket) return
  const seq = ++pageReqSeq
  loading.value = true
  error.value = ''
  try {
    const res = await browseObjectStore(id, {
      // 未登记桶:用实例凭据按桶根浏览(pathPrefix 属于原配置的桶,不套用)。
      ...(currentStore.value ? {} : { bucket }),
      prefix: prefix.value,
      marker: pageMarkers.value[pageIdx.value] ?? '',
      maxKeys: pageSize.value,
    })
    if (seq !== pageReqSeq) return
    result.value = res
  } catch (err) {
    if (seq !== pageReqSeq) return
    result.value = null
    error.value = errMsg(err, t('objectStorage.errNetwork'))
  } finally {
    if (seq === pageReqSeq) loading.value = false
  }
}

// 下一页:nextMarker 压栈(截断旧前进尾巴,翻页路径始终线性)。
function nextPage(): void {
  const nm = result.value?.nextMarker ?? ''
  if (!nm || loading.value) return
  pageMarkers.value = [...pageMarkers.value.slice(0, pageIdx.value + 1), nm]
  pageIdx.value++
  void loadPage()
}

function prevPage(): void {
  if (pageIdx.value === 0 || loading.value) return
  pageIdx.value--
  void loadPage()
}

// 进入目录(p 为桶内完整目录键,以 / 结尾)或面包屑层(rel 为相对 pathPrefix 目录)。
function enterDir(dir: string): void {
  prefix.value = dir.replace(/^\/+|\/+$/g, '')
  pageMarkers.value = ['']
  pageIdx.value = 0
  void loadPage()
}

function enterPrefix(p: string): void {
  enterDir(relOf(p))
}

function onPageSizeChange(): void {
  pageMarkers.value = ['']
  pageIdx.value = 0
  void loadPage()
}

// 切桶:回到桶的前缀根并重置分页。
function onBucketChange(): void {
  resetBrowse()
  if (currentBucket.value) void loadPage()
}

async function refresh(): Promise<void> {
  if (loading.value || loadingStores.value || loadingBuckets.value) return
  await loadStores()
}

onMounted(loadStores)

// ─── 新建桶(当前实例账户下建桶;只建桶,不登记配置)──────────────────────────────
const bucketModalOpen = ref(false)
const bucketName = ref('')
const creating = ref(false)
const createError = ref('')
const bucketInput = ref<HTMLInputElement | null>(null)

// 与后端 bucketNameRe 同规则:3-63 位小写字母/数字/连字符,两端为字母或数字。
const BUCKET_NAME_RE = /^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$/
const bucketNameValid = computed(() => BUCKET_NAME_RE.test(bucketName.value.trim().toLowerCase()))

async function openBucketModal(): Promise<void> {
  bucketName.value = ''
  createError.value = ''
  bucketModalOpen.value = true
  await nextTick()
  bucketInput.value?.focus()
}

async function submitCreateBucket(): Promise<void> {
  const inst = currentInstance.value
  if (!inst || creating.value || !bucketNameValid.value) return
  creating.value = true
  createError.value = ''
  try {
    const created = await createObjectStoreBucket(inst.rep.id, {
      bucket: bucketName.value.trim().toLowerCase(),
    })
    bucketModalOpen.value = false
    toast.success(t('objectStorage.createBucketOk', { bucket: created.bucket }))
    // 只建桶、不登记配置:刷新桶列表并切到新桶(未登记 → 按桶根浏览)。
    await loadBuckets(created.bucket)
    // 列桶可能短暂未包含新桶(最终一致):本地补一条并直接选中。
    if (!bucketOptions.value.some((b) => b.name === created.bucket)) {
      bucketOptions.value = [...bucketOptions.value, { name: created.bucket }]
      currentBucket.value = created.bucket
    }
    resetBrowse()
    if (currentBucket.value) void loadPage()
  } catch (err) {
    createError.value = errMsg(err, t('objectStorage.errNetwork'))
  } finally {
    creating.value = false
  }
}
</script>

<template>
  <div class="obs-view">
    <header class="view-header">
      <div class="header-main">
        <h1 class="view-title">{{ t('objectStorage.title') }}</h1>
        <p class="view-sub">{{ t('objectStorage.subtitle') }}</p>
      </div>
      <div v-if="stores.length > 0" class="header-tools">
        <label class="picker">
          <span class="picker-label">{{ t('objectStorage.instanceLabel') }}</span>
          <select v-model="currentInstanceKey" class="store-select" @change="onInstanceChange">
            <option v-for="i in instances" :key="i.key" :value="i.key">
              {{ typeLabels[i.type] }} · {{ i.endpoint }}
            </option>
          </select>
        </label>
        <label class="picker">
          <span class="picker-label">{{ t('objectStorage.bucketLabel') }}</span>
          <select
            v-model="currentBucket"
            class="store-select"
            :disabled="loadingBuckets || bucketOptions.length === 0"
            @change="onBucketChange"
          >
            <option v-if="loadingBuckets" value="" disabled>{{ t('objectStorage.loading') }}</option>
            <option v-else-if="bucketOptions.length === 0" value="" disabled>{{ t('objectStorage.noBuckets') }}</option>
            <option v-for="b in bucketOptions" :key="b.name" :value="b.name">
              {{ b.name }}{{ b.store?.pathPrefix ? ` /${b.store.pathPrefix}` : '' }}
            </option>
          </select>
        </label>
        <button class="btn-secondary" :disabled="!currentInstance" @click="openBucketModal">
          <NIcon :size="13"><Plus /></NIcon>{{ t('objectStorage.createBucket') }}
        </button>
        <button class="btn-secondary" :disabled="loading || !currentBucket" @click="refresh">
          <NIcon :size="13"><Refresh /></NIcon>{{ t('common.refresh') }}
        </button>
      </div>
    </header>

    <div v-if="loadingStores" class="obs-state">{{ t('objectStorage.loading') }}</div>

    <!-- 无实例:引导去设置页注册 -->
    <div v-else-if="stores.length === 0" class="empty-panel">
      <NIcon :size="26"><CloudUpload /></NIcon>
      <p class="empty-title">{{ t('objectStorage.noStores') }}</p>
      <p class="empty-desc">{{ t('objectStorage.noStoresDesc') }}</p>
      <router-link to="/settings/object-storage" class="btn-primary">
        {{ t('objectStorage.goToSettings') }}
      </router-link>
    </div>

    <template v-else>
      <!-- 桶下拉的失败/未登记说明:未登记桶按桶根浏览,流水线上传需先在设置中登记 -->
      <p v-if="bucketError && currentBucket" class="obs-hint obs-hint--error">
        {{ t('objectStorage.errLoadBuckets') }}:{{ bucketError }}
        <button class="link-btn" @click="retryBuckets">{{ t('objectStorage.retry') }}</button>
      </p>
      <p v-else-if="currentBucket && !currentStore" class="obs-hint">
        {{ t('objectStorage.unregisteredHint') }}
      </p>

      <template v-if="currentBucket">
        <!-- 面包屑:bucket / pathPrefix 段 / 目录段 -->
        <nav class="crumbs" :aria-label="t('objectStorage.breadcrumb')">
          <template v-for="(c, i) in crumbs" :key="`${i}-${c.name}`">
            <span v-if="i > 0" class="crumb-sep">/</span>
            <button v-if="i < crumbs.length - 1" class="crumb-link" @click="enterDir(c.rel)">{{ c.name }}</button>
            <span v-else class="crumb-current" :title="c.name">{{ c.name }}</span>
          </template>
        </nav>

        <div class="obs-toolbar">
          <span class="row-count">
            {{ t('objectStorage.entryCount', {
              dirs: result?.prefixes.length ?? 0,
              files: result?.objects.length ?? 0,
            }) }}
          </span>
          <select v-model="pageSize" class="page-size" :aria-label="t('objectStorage.pageSize')" @change="onPageSizeChange">
            <option v-for="n in PAGE_SIZES" :key="n" :value="n">{{ n }} / {{ t('objectStorage.pageUnit') }}</option>
          </select>
        </div>

        <div v-if="loading" class="obs-state">{{ t('objectStorage.loading') }}</div>
        <div v-else-if="error" class="obs-error">
          <p>{{ error }}</p>
          <button class="btn-secondary" @click="loadPage">{{ t('objectStorage.retry') }}</button>
        </div>
        <div v-else-if="!result || (result.prefixes.length === 0 && result.objects.length === 0)" class="empty-panel empty-panel--slim">
          <NIcon :size="22"><Folder /></NIcon>
          <p class="empty-title">{{ t('objectStorage.emptyDir') }}</p>
        </div>
        <div v-else class="grid-scroll">
          <table class="data-table">
            <thead>
              <tr>
                <th>{{ t('objectStorage.colName') }}</th>
                <th class="col-num">{{ t('objectStorage.colSize') }}</th>
                <th>{{ t('objectStorage.colModified') }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="p in result.prefixes" :key="p" class="row-click" @click="enterPrefix(p)">
                <td class="cell-strong name-cell">
                  <NIcon :size="14" class="icon-dir"><Folder /></NIcon>
                  <span class="mono">{{ displayName(p) }}/</span>
                </td>
                <td class="col-num cell-dim">—</td>
                <td class="cell-dim">—</td>
              </tr>
              <tr v-for="o in result.objects" :key="o.key">
                <td class="name-cell">
                  <NIcon :size="14" class="icon-file"><FileIcon /></NIcon>
                  <span class="mono" :title="o.key">{{ displayName(o.key) }}</span>
                </td>
                <td class="col-num">{{ formatBytes(o.size) }}</td>
                <td class="cell-dim">{{ formatTime(o.lastModified) }}</td>
              </tr>
            </tbody>
          </table>
        </div>

        <!-- marker 游标分页:只有顺序翻页;下一页由 nextMarker 驱动,上一页回放历史栈 -->
        <div class="pager">
          <button class="icon-btn" :disabled="pageIdx === 0 || loading" :aria-label="t('objectStorage.prevPage')" @click="prevPage">
            <NIcon :size="13"><ChevronLeft /></NIcon>
          </button>
          <span class="pager-info">{{ t('objectStorage.pageOf', { n: pageIdx + 1 }) }}</span>
          <button
            class="icon-btn"
            :disabled="!result?.nextMarker || loading"
            :aria-label="t('objectStorage.nextPage')"
            @click="nextPage"
          >
            <NIcon :size="13"><ChevronRight /></NIcon>
          </button>
        </div>
      </template>

      <!-- 没有可浏览的桶(列桶失败且无已登记配置 / 账户为空) -->
      <div v-else class="empty-panel empty-panel--slim">
        <NIcon :size="22"><Folder /></NIcon>
        <p class="empty-title">{{ bucketError ? t('objectStorage.errLoadBuckets') : t('objectStorage.noBuckets') }}</p>
        <button v-if="bucketError" class="btn-secondary" @click="retryBuckets">{{ t('objectStorage.retry') }}</button>
      </div>
    </template>

    <!-- 新建桶:当前实例账户下只建桶,不登记配置 -->
    <Teleport to="body">
      <div
        v-if="bucketModalOpen"
        class="modal-scrim"
        role="dialog"
        :aria-label="t('objectStorage.createBucketTitle')"
        aria-modal="true"
        @click.self="bucketModalOpen = false"
        @keydown.esc="bucketModalOpen = false"
      >
        <form class="modal" @submit.prevent="submitCreateBucket">
          <div class="modal-head">
            <span class="modal-icon"><NIcon :size="17"><Plus /></NIcon></span>
            <div>
              <h2 class="modal-title">{{ t('objectStorage.createBucketTitle') }}</h2>
              <p class="modal-sub">{{ t('objectStorage.createBucketSub', { endpoint: currentInstance?.endpoint ?? '' }) }}</p>
            </div>
          </div>
          <div class="modal-body">
            <label class="field">
              <span class="field-label">{{ t('objectStorage.bucketNameField') }}</span>
              <input
                ref="bucketInput"
                v-model="bucketName"
                class="field-input mono"
                type="text"
                :placeholder="t('objectStorage.bucketNamePlaceholder')"
                autocomplete="off"
                spellcheck="false"
              />
              <span v-if="bucketName !== '' && !bucketNameValid" class="field-hint field-hint--error">
                {{ t('objectStorage.bucketNameHint') }}
              </span>
            </label>
            <p v-if="createError" class="modal-error">{{ createError }}</p>
          </div>
          <div class="modal-foot">
            <button type="button" class="btn-secondary" :disabled="creating" @click="bucketModalOpen = false">
              {{ t('objectStorage.cancel') }}
            </button>
            <button type="submit" class="btn-primary" :disabled="creating || !bucketNameValid" :aria-busy="creating">
              {{ creating ? t('objectStorage.creating') : t('objectStorage.createBucketConfirm') }}
            </button>
          </div>
        </form>
      </div>
    </Teleport>
  </div>
</template>

<style scoped>
.obs-view {
  display: flex;
  flex-direction: column;
  gap: 18px;
}

.view-header {
  display: flex;
  align-items: flex-start;
  gap: 16px;
  padding-bottom: 18px;
  border-bottom: 1px solid var(--color-border);
}
.header-main {
  flex: 1;
}
.view-title {
  font-size: var(--text-display);
  font-weight: 700;
  letter-spacing: -0.02em;
  color: var(--color-text);
}
.view-sub {
  font-size: var(--text-body);
  color: var(--color-faint);
  margin-top: 2px;
}
.header-tools {
  display: flex;
  align-items: center;
  gap: 10px;
  flex-wrap: wrap;
}
.picker {
  display: flex;
  align-items: center;
  gap: 7px;
}
.picker-label {
  font-size: 0.74rem;
  font-weight: 500;
  color: var(--color-faint);
  white-space: nowrap;
}
.store-select {
  height: 34px;
  padding: 0 10px;
  background: var(--color-inset);
  border: 1px solid var(--color-border);
  border-radius: var(--rounded);
  color: var(--color-text);
  font-family: var(--font-sans);
  font-size: 0.84rem;
  max-width: 260px;
}
.store-select:disabled {
  opacity: 0.6;
  cursor: not-allowed;
}

.obs-hint {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 0.76rem;
  color: var(--color-faint);
  line-height: 1.5;
}
.obs-hint--error {
  color: var(--color-red);
}
.link-btn {
  background: none;
  border: none;
  padding: 0;
  font-size: 0.76rem;
  color: var(--color-primary);
  cursor: pointer;
}
.link-btn:hover {
  text-decoration: underline;
}

.mono {
  font-family: var(--font-mono);
}

.empty-panel {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 10px;
  padding: 72px 32px;
  text-align: center;
  border: 1.5px dashed var(--color-border-strong);
  border-radius: var(--rounded-card);
  color: var(--color-dim);
}
.empty-panel--slim {
  padding: 40px 32px;
}
.empty-title {
  font-size: 1rem;
  font-weight: 600;
  color: var(--color-text);
}
.empty-desc {
  font-size: 0.82rem;
  color: var(--color-faint);
  max-width: 48ch;
}

.btn-primary {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 34px;
  padding: 0 16px;
  background: var(--color-primary);
  color: var(--color-primary-contrast, #fff);
  border: none;
  border-radius: var(--rounded);
  font-size: 0.82rem;
  font-weight: 600;
  cursor: pointer;
  text-decoration: none;
}
.btn-secondary {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 32px;
  padding: 0 12px;
  background: var(--color-card);
  color: var(--color-text);
  border: 1px solid var(--color-border-strong);
  border-radius: var(--rounded);
  font-size: 0.8rem;
  font-weight: 500;
  cursor: pointer;
}
.btn-secondary:disabled {
  opacity: 0.55;
  cursor: not-allowed;
}

.crumbs {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 6px;
  font-size: 0.84rem;
}
.crumb-link {
  border: none;
  background: none;
  padding: 0;
  color: var(--color-primary);
  font-size: 0.84rem;
  font-weight: 500;
  cursor: pointer;
  max-width: 260px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.crumb-link:hover {
  text-decoration: underline;
}
.crumb-current {
  color: var(--color-text);
  font-weight: 600;
  max-width: 260px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.crumb-sep {
  color: var(--color-faint);
}

.obs-toolbar {
  display: flex;
  align-items: center;
  gap: 10px;
}
.row-count {
  font-size: 0.74rem;
  color: var(--color-faint);
}
.page-size {
  height: 32px;
  padding: 0 8px;
  margin-left: auto;
  background: var(--color-inset);
  border: 1px solid var(--color-border);
  border-radius: var(--rounded);
  color: var(--color-text);
  font-size: 0.78rem;
}

.obs-state {
  padding: 48px 24px;
  text-align: center;
  color: var(--color-faint);
  font-size: 0.84rem;
}
.obs-error {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 12px;
  padding: 40px 24px;
  text-align: center;
  border: 1px solid var(--color-red-line);
  background: var(--color-red-soft);
  border-radius: var(--rounded);
  color: var(--color-red);
  font-size: 0.82rem;
  word-break: break-all;
}

.grid-scroll {
  overflow-x: auto;
  border: 1px solid var(--color-border);
  border-radius: var(--rounded);
}
.data-table {
  width: 100%;
  border-collapse: collapse;
  font-size: 0.78rem;
}
.data-table th {
  text-align: left;
  padding: 8px 10px;
  font-size: 0.7rem;
  font-weight: 600;
  color: var(--color-faint);
  text-transform: uppercase;
  letter-spacing: 0.04em;
  border-bottom: 1px solid var(--color-border);
  background: var(--color-card-2);
  white-space: nowrap;
}
.data-table td {
  padding: 8px 10px;
  border-bottom: 1px solid var(--color-border);
  color: var(--color-dim);
  vertical-align: top;
}
.data-table tbody tr:last-child td {
  border-bottom: none;
}
.row-click {
  cursor: pointer;
  transition: background-color var(--duration-fast);
}
.row-click:hover {
  background: var(--color-inset);
}
.cell-strong {
  color: var(--color-text);
  font-weight: 500;
}
.cell-dim {
  color: var(--color-faint);
}
.col-num {
  text-align: right;
  white-space: nowrap;
}
.name-cell {
  max-width: 520px;
}
.name-cell .mono {
  display: inline-block;
  vertical-align: middle;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  max-width: 460px;
}
.icon-dir {
  color: var(--color-primary);
  vertical-align: middle;
  margin-right: 7px;
}
.icon-file {
  color: var(--color-faint);
  vertical-align: middle;
  margin-right: 7px;
}

.pager {
  display: flex;
  align-items: center;
  justify-content: center;
  gap: 10px;
}
.pager-info {
  font-size: 0.78rem;
  color: var(--color-dim);
}
.icon-btn {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  width: 30px;
  height: 30px;
  background: var(--color-card);
  border: 1px solid var(--color-border-strong);
  border-radius: var(--rounded);
  color: var(--color-dim);
  cursor: pointer;
}
.icon-btn:disabled {
  opacity: 0.45;
  cursor: not-allowed;
}
.icon-btn:hover:not(:disabled) {
  color: var(--color-text);
}

/* ——— 新建桶弹窗(样式体系与设置页一致)——— */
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
  to { opacity: 1; }
}
.modal {
  width: 100%;
  max-width: 480px;
  max-height: min(90vh, calc(100dvh - 48px));
  display: flex;
  flex-direction: column;
  background: var(--color-card);
  border: 1px solid var(--color-border-strong);
  border-radius: var(--rounded-xl);
  box-shadow: var(--shadow-modal);
  overflow: hidden;
  animation: modal-in 0.35s var(--ease-out-expo) both;
}
@keyframes modal-in {
  from { opacity: 0; transform: translateY(14px) scale(0.98); }
  to { opacity: 1; transform: none; }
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
.modal-body {
  padding: 18px 20px;
  display: flex;
  flex-direction: column;
  gap: 14px;
  min-height: 0;
  overflow-y: auto;
}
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
.field-input {
  width: 100%;
  height: 38px;
  box-sizing: border-box;
  background: var(--color-inset);
  border: 1px solid var(--color-border);
  border-radius: var(--rounded);
  padding: 0 12px;
  color: var(--color-text);
  font-family: var(--font-sans);
  font-size: 0.86rem;
  transition: border-color var(--duration-fast), box-shadow var(--duration-fast);
}
.field-input.mono {
  font-family: var(--font-mono);
  font-size: 0.8rem;
}
.field-input::placeholder {
  color: var(--color-faint);
}
.field-input:focus {
  outline: none;
  border-color: var(--color-primary);
  box-shadow: 0 0 0 3px var(--color-primary-soft);
}
.field-hint {
  font-size: 0.72rem;
  color: var(--color-faint);
  line-height: 1.4;
}
.field-hint--error {
  color: var(--color-red);
}
.modal-error {
  padding: 10px 12px;
  background: var(--color-red-soft);
  border: 1px solid var(--color-red-line);
  color: var(--color-red);
  border-radius: var(--rounded);
  font-size: 0.78rem;
  white-space: pre-wrap;
  word-break: break-all;
  margin: 0;
}
.modal-foot {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
  padding: 14px 20px 18px;
  border-top: 1px solid var(--color-border);
}
</style>
