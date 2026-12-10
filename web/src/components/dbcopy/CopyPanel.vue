<script setup lang="ts">
/**
 * CopyPanel — 数据库复制/同步面板(/databases 复制页签)。
 * 复制表单(目标实例/库名/整库或部分表) + 复制对记录表(状态轮询) +
 * 重新同步(破坏性全量刷新,useConfirm 强确认)/删除记录。
 * 目标实例只读等拒绝由服务端把关,错误文案直接呈现(提示去设置页解锁)。
 */
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useConfirm } from '../../composables/useConfirm'
import {
  createDBCopy, listDBCopies, syncDBCopy, deleteDBCopy, type DBCopyJob,
} from '../../api/dbCopy'
import { listDBTables, type DBInstance, type TableInfo } from '../../api/dbAdmin'
import { HttpError } from '../../api/http'
import StatusBadge from '../ui/StatusBadge.vue'

const props = defineProps<{
  instanceId: string
  instanceName: string
  engine: string
  currentDb: string
  instances: DBInstance[]
}>()

const { t } = useI18n()
const confirm = useConfirm()

// ─── 复制表单 ────────────────────────────────────────────────────────────────
const targetInstanceId = ref(props.instanceId)
const targetDatabase = ref('')
const scope = ref<'all' | 'partial'>('all')
const tables = ref<TableInfo[]>([])
const checked = ref<string[]>([])
const loadingTables = ref(false)
const creating = ref(false)
const error = ref('')

const targetInstances = computed(() => props.instances.filter((i) => i.engine === props.engine))

function defaultTargetName(): string {
  return props.currentDb ? `${props.currentDb}_copy` : ''
}

async function loadTables(): Promise<void> {
  tables.value = []
  checked.value = []
  if (!props.instanceId || !props.currentDb) return
  loadingTables.value = true
  try {
    const res = await listDBTables(props.instanceId, props.currentDb)
    tables.value = res.items
    checked.value = res.items.map((tb) => tb.ref)
  } catch (err) {
    error.value = err instanceof HttpError ? err.message : t('dbCopy.errLoadTables')
  } finally {
    loadingTables.value = false
  }
}

watch(() => props.currentDb, () => {
  targetDatabase.value = defaultTargetName()
  void loadTables()
})
watch(() => props.instanceId, (id) => {
  targetInstanceId.value = id
  void loadTables()
})

function selectAll(): void { checked.value = tables.value.map((tb) => tb.ref) }
function clearAll(): void { checked.value = [] }

async function submitCopy(): Promise<void> {
  if (!props.currentDb || !targetDatabase.value.trim() || creating.value) return
  if (scope.value === 'partial' && checked.value.length === 0) {
    error.value = t('dbCopy.errNoTables')
    return
  }
  const input = {
    sourceInstanceId: props.instanceId,
    sourceDatabase: props.currentDb,
    targetInstanceId: targetInstanceId.value,
    targetDatabase: targetDatabase.value.trim(),
    tables: scope.value === 'all' ? [] : checked.value,
  }
  creating.value = true
  error.value = ''
  try {
    try {
      await createDBCopy(input)
    } catch (err) {
      // 目标库已存在:后端要求显式覆盖确认,确认后带 overwrite 重试。
      if (!(err instanceof HttpError) || err.apiError?.code !== 'dbcopy_target_exists') throw err
      const ok = await confirm.open({
        title: t('dbCopy.overwriteTitle', { db: input.targetDatabase }),
        body: t('dbCopy.overwriteBody', { db: input.targetDatabase }),
        confirmLabel: t('dbCopy.overwriteGo'),
        variant: 'danger',
      })
      if (!ok) return
      await createDBCopy({ ...input, overwrite: true })
    }
    await refreshJobs()
  } catch (err) {
    error.value = err instanceof HttpError ? err.message : t('dbCopy.errCreate')
  } finally {
    creating.value = false
  }
}

// ─── 记录列表 + 轮询 ─────────────────────────────────────────────────────────
const jobs = ref<DBCopyJob[]>([])
let pollTimer: number | undefined

const hasRunning = computed(() => jobs.value.some((j) => j.status === 'running'))

async function refreshJobs(): Promise<void> {
  try {
    jobs.value = await listDBCopies()
  } catch {
    /* 列表失败静默(表单区已有错误位) */
  }
}

function instanceLabel(id: string): string {
  return props.instances.find((i) => i.id === id)?.name ?? id
}

function sourceLabel(j: DBCopyJob): string {
  return `${instanceLabel(j.sourceInstanceId)}.${j.sourceDatabase}`
}

function targetLabel(j: DBCopyJob): string {
  return `${instanceLabel(j.targetInstanceId)}.${j.targetDatabase}`
}

function scopeLabel(j: DBCopyJob): string {
  return j.tables?.length ? t('dbCopy.scopeTables', { n: j.tables.length }) : t('dbCopy.scopeAllText')
}

function formatTime(iso: string): string {
  return iso ? iso.replace('T', ' ').slice(0, 19) : ''
}

// ─── 记录操作 ────────────────────────────────────────────────────────────────
async function syncJob(j: DBCopyJob): Promise<void> {
  const ok = await confirm.open({
    title: t('dbCopy.syncTitle', { name: targetLabel(j) }),
    body: t('dbCopy.syncBody', { target: targetLabel(j), source: sourceLabel(j) }),
    confirmLabel: t('dbCopy.syncGo'),
    variant: 'danger',
  })
  if (!ok) return
  error.value = ''
  try {
    await syncDBCopy(j.id)
    await refreshJobs()
  } catch (err) {
    error.value = err instanceof HttpError ? err.message : t('dbCopy.errSync')
  }
}

async function removeJob(j: DBCopyJob): Promise<void> {
  const ok = await confirm.open({
    title: t('dbCopy.deleteTitle'),
    body: t('dbCopy.deleteBody', { name: targetLabel(j) }),
    confirmLabel: t('dbCopy.deleteGo'),
    variant: 'danger',
  })
  if (!ok) return
  try {
    await deleteDBCopy(j.id)
    await refreshJobs()
  } catch (err) {
    error.value = err instanceof HttpError ? err.message : t('dbCopy.errDelete')
  }
}

// ─── 生命周期 ────────────────────────────────────────────────────────────────
onMounted(async () => {
  targetDatabase.value = defaultTargetName()
  await loadTables()
  await refreshJobs()
  pollTimer = window.setInterval(() => {
    if (hasRunning.value) void refreshJobs()
  }, 2000)
})

onBeforeUnmount(() => {
  if (pollTimer !== undefined) window.clearInterval(pollTimer)
})
</script>

<template>
  <div class="dbcp">
    <!-- 复制表单 -->
    <div v-if="!currentDb" class="dbcp-state">{{ t('dbCopy.pickDatabase') }}</div>
    <template v-else>
      <div class="dbcp-row">
        <label class="dbcp-field">
          <span>{{ t('dbCopy.sourceLabel') }}</span>
          <span class="dbcp-static dbcp-mono">{{ instanceName }}.{{ currentDb }}</span>
        </label>
        <label class="dbcp-field">
          <span>{{ t('dbCopy.targetInstance') }}</span>
          <select v-model="targetInstanceId" class="dbcp-input">
            <option v-for="i in targetInstances" :key="i.id" :value="i.id">{{ i.name }}（{{ i.host }}:{{ i.port }}）</option>
          </select>
        </label>
        <label class="dbcp-field">
          <span>{{ t('dbCopy.targetDatabase') }}</span>
          <input v-model="targetDatabase" class="dbcp-input" :placeholder="t('dbCopy.targetDbPh')" maxlength="63" />
        </label>
        <button class="dbcp-btn dbcp-btn--primary" :disabled="creating || !targetDatabase.trim()" @click="submitCopy">
          {{ creating ? t('dbCopy.creating') : t('dbCopy.startCopy') }}
        </button>
      </div>

      <div class="dbcp-row">
        <span class="dbcp-field-label">{{ t('dbCopy.scopeLabel') }}</span>
        <label class="dbcp-radio">
          <input v-model="scope" type="radio" value="all" />{{ t('dbCopy.scopeAll') }}
        </label>
        <label class="dbcp-radio">
          <input v-model="scope" type="radio" value="partial" />{{ t('dbCopy.scopePartial') }}
        </label>
      </div>
      <div v-if="scope === 'partial'" class="dbcp-tables">
        <div class="dbcp-tables-bar">
          <span v-if="loadingTables">{{ t('dbCopy.tablesLoading') }}</span>
          <template v-else>
            <button class="dbcp-link" @click="selectAll">{{ t('dbCopy.selectAll') }}</button>
            <button class="dbcp-link" @click="clearAll">{{ t('dbCopy.clearAll') }}</button>
          </template>
        </div>
        <div class="dbcp-tables-list">
          <label v-for="tb in tables" :key="tb.ref" class="dbcp-check">
            <input v-model="checked" type="checkbox" :value="tb.ref" />
            <span class="dbcp-mono">{{ tb.ref }}</span>
          </label>
        </div>
      </div>
      <p class="dbcp-hint">{{ t('dbCopy.note') }}</p>
    </template>

    <!-- 复制对记录 -->
    <div v-if="jobs.length" class="dbcp-table-wrap">
      <table class="dbcp-table">
        <thead>
          <tr>
            <th>{{ t('dbCopy.colSource') }}</th>
            <th>{{ t('dbCopy.colTarget') }}</th>
            <th>{{ t('dbCopy.colScope') }}</th>
            <th>{{ t('dbCopy.colStatus') }}</th>
            <th>{{ t('dbCopy.colCreated') }}</th>
            <th>{{ t('dbCopy.colFinished') }}</th>
            <th class="dbcp-ops">{{ t('dbCopy.colOps') }}</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="j in jobs" :key="j.id">
            <td class="dbcp-mono">{{ sourceLabel(j) }}</td>
            <td class="dbcp-mono">{{ targetLabel(j) }}</td>
            <td :title="j.tables?.join(', ')">{{ scopeLabel(j) }}</td>
            <td>
              <StatusBadge :status="j.status === 'completed' ? 'success' : j.status === 'failed' ? 'failed' : 'running'" />
              <span v-if="j.status === 'running' && j.phase" class="dbcp-phase">{{ t(`dbCopy.phase_${j.phase}`) }}</span>
              <span v-if="j.status === 'failed' && j.error" class="dbcp-err" :title="j.error">{{ j.error.slice(0, 60) }}</span>
            </td>
            <td>{{ formatTime(j.createdAt) }}</td>
            <td>{{ formatTime(j.finishedAt) }}</td>
            <td class="dbcp-ops">
              <button class="dbcp-link" :disabled="j.status === 'running'" @click="syncJob(j)">{{ t('dbCopy.opSync') }}</button>
              <button class="dbcp-link dbcp-link--danger" :disabled="j.status === 'running'" @click="removeJob(j)">{{ t('dbCopy.opDelete') }}</button>
            </td>
          </tr>
        </tbody>
      </table>
    </div>
    <p v-else class="dbcp-empty">{{ t('dbCopy.empty') }}</p>

    <p v-if="error" class="dbcp-error" role="alert">{{ error }}</p>
  </div>
</template>

<style scoped>
.dbcp { display: flex; flex-direction: column; gap: 12px; }
.dbcp-state { padding: 24px; text-align: center; opacity: 0.7; font-size: var(--text-body, 13px); }
.dbcp-row { display: flex; gap: 10px; align-items: flex-end; flex-wrap: wrap; }
.dbcp-field { display: flex; flex-direction: column; gap: 4px; font-size: 12px; }
.dbcp-field > span:first-child { font-weight: 600; opacity: 0.8; }
.dbcp-field-label { font-weight: 600; opacity: 0.8; font-size: 12px; }
.dbcp-static { padding: 6px 0; font-size: 13px; }
.dbcp-input { padding: 6px 9px; border: 1px solid var(--color-border, #ccc); border-radius: 6px; font-size: 13px; background: var(--color-bg-input, #fff); color: inherit; max-width: 280px; }
.dbcp-btn { padding: 6px 14px; border: 1px solid var(--color-border, #ccc); border-radius: 6px; background: var(--color-bg-card, #fff); color: inherit; font-size: 13px; cursor: pointer; }
.dbcp-btn:disabled { opacity: 0.5; cursor: not-allowed; }
.dbcp-btn--primary { border-color: var(--color-primary, #3b82f6); color: var(--color-primary, #3b82f6); font-weight: 600; }
.dbcp-radio { display: inline-flex; align-items: center; gap: 4px; font-size: 12.5px; cursor: pointer; }
.dbcp-tables { border: 1px solid var(--color-border, #eee); border-radius: 6px; padding: 8px; }
.dbcp-tables-bar { display: flex; gap: 10px; margin-bottom: 6px; font-size: 12px; }
.dbcp-tables-list { max-height: 180px; overflow-y: auto; display: flex; flex-direction: column; gap: 4px; }
.dbcp-check { display: inline-flex; align-items: center; gap: 6px; font-size: 12.5px; cursor: pointer; }
.dbcp-hint { margin: 0; font-size: 11.5px; opacity: 0.6; }
.dbcp-empty { margin: 0; opacity: 0.6; font-size: 12.5px; }
.dbcp-error { margin: 0; color: #c62828; font-size: 12.5px; }
.dbcp-table-wrap { overflow-x: auto; }
.dbcp-table { width: 100%; border-collapse: collapse; font-size: 12.5px; }
.dbcp-table th, .dbcp-table td { text-align: left; padding: 7px 8px; border-bottom: 1px solid var(--color-border, #eee); vertical-align: middle; }
.dbcp-table th { font-weight: 600; opacity: 0.75; white-space: nowrap; }
.dbcp-ops { white-space: nowrap; }
.dbcp-mono { font-family: ui-monospace, monospace; }
.dbcp-phase { margin-left: 6px; font-size: 11px; opacity: 0.7; }
.dbcp-err { display: block; font-size: 11px; color: #c62828; max-width: 260px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.dbcp-link { background: none; border: none; padding: 0; color: var(--color-primary, #3b82f6); cursor: pointer; font-size: 12.5px; margin-right: 10px; }
.dbcp-link:disabled { opacity: 0.5; cursor: not-allowed; }
.dbcp-link--danger { color: #c62828; }
</style>