<script setup lang="ts">
/**
 * ManualTriggerModal — 手动触发一次流水线运行。
 *
 * 项目卡片「运行」与流水线编辑器「保存并运行」共用:分支 / commit(仅 git 项目,均可选)·
 * 推送修订与条目(被推送源项目)· 参数(有类型化定义 → TypedRunParams;无 → 自由 KV)。
 * 创建成功只 emit `triggered`(携带 RunDetail),去向由父级决定。
 * 父级以 v-if 挂载:每次打开都是新实例,表单状态自然复位。
 */
import { ref, computed, onMounted, watch } from 'vue'
import { useI18n } from 'vue-i18n'
import { useDirtyGuard } from '../../composables/useDirtyGuard'
import { triggerManual, type RunDetail, type TriggerManualInput } from '../../api/runs'
import type { Project } from '../../api/projects'
import { listPushedRevisions, type PushedRevision } from '../../api/mesh'
import { listRefs, listCommits, type GitRef, type GitCommit } from '../../api/refs'
import RunParamsEditor from '../RunParamsEditor.vue'
import TypedRunParams from '../TypedRunParams.vue'
import { getParameters, validateParamValues, type ParamDef } from '../../api/parameters'
import { HttpError } from '../../api/http'

const props = defineProps<{
  /** 触发对象:默认分支、源类型(git / 被推送源)与类型化参数定义都取自它。 */
  project: Project
  /** 前提说明条(如「流水线即代码」已开启时,本次运行读的是仓库文件而非库内配置);留空不显示。 */
  note?: string
}>()

const emit = defineEmits<{
  (e: 'close'): void
  /** 运行已创建;跳转运行详情等后续动作由父级决定。 */
  (e: 'triggered', run: RunDetail): void
}>()

const { t } = useI18n()
const { confirmDiscard } = useDirtyGuard()

// ─── 表单状态(挂载即按项目初始化)──────────────────────────────────────────

const triggerForm        = ref({ branch: props.project.defaultBranch || '', commit: '' })
const triggerParams      = ref<Record<string, string>>({})
const triggerDefs        = ref<ParamDef[]>([])
const triggerPushed      = ref(props.project.sourceType === 'pushed') // 被推送源项目 → 修订/条目选择
const triggerRevisions   = ref<PushedRevision[]>([])
const triggerRevision    = ref('')
const triggerItemSel     = ref<Record<string, boolean>>({})
const triggerBranchError = ref('')
const triggerBanner      = ref('')
const triggerSubmitting  = ref(false)

/** 打开时的表单/参数快照:关闭时据此判断有没有改动(有 → 先确认丢弃)。 */
const triggerSnapshot = ref('')
function triggerEditJson(): string {
  return JSON.stringify({ form: triggerForm.value, params: triggerParams.value })
}
triggerSnapshot.value = triggerEditJson()

async function requestTriggerClose(): Promise<void> {
  if (triggerEditJson() !== triggerSnapshot.value && !(await confirmDiscard())) return
  closeTriggerModal()
}

onMounted(() => {
  if (triggerPushed.value) {
    listPushedRevisions(props.project.id)
      .then((res) => { triggerRevisions.value = res.items ?? [] })
      .catch(() => { triggerRevisions.value = [] })
  } else {
    void loadBranchOptions(props.project.id)
  }
  void loadTriggerDefs(props.project.id)
})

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
  void loadCommitOptions(props.project.id, triggerForm.value.branch)
}

function closeTriggerModal(): void {
  if (triggerSubmitting.value) return
  emit('close')
}

async function handleTriggerSubmit(): Promise<void> {
  triggerBranchError.value = ''
  triggerBanner.value      = ''

  // 分支可选:留空时后端按项目默认分支解析(项目已知默认分支,不必逼用户填)。
  const branch = triggerForm.value.branch.trim()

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

    const run: RunDetail = await triggerManual(props.project.id, input)
    emit('triggered', run)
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
</script>

<template>
  <Teleport to="body">
    <div
      class="modal-scrim"
      role="dialog"
      :aria-label="t('projects.triggerDialogAria', { name: project.name })"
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
            <p class="modal-sub">{{ t('projects.triggerSub', { name: project.name }) }}</p>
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

        <!-- 前提说明(非错误):由父级按需传入,如「流水线即代码」已开启 -->
        <div v-if="note" class="banner banner--info modal-banner">{{ note }}</div>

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
              :key="`typed-${project.id}`"
              :defs="triggerDefs"
              v-model="triggerParams"
            />
            <RunParamsEditor
              v-else
              :key="project.id"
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
</template>

<style scoped>
/* 与项目列表 / 运行列表页的弹窗同款;本仓库的 modal 类由各视图 scoped 自持,无全局定义。 */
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

/* 前提说明(非错误):中性底 + 主色淡底,不与红色错误横幅混淆。 */
.banner--info {
  background: var(--color-primary-soft);
  border: 1px solid var(--color-border);
  color: var(--color-text);
}

.modal-form {
  padding: 20px;
  display: flex;
  flex-direction: column;
  gap: 16px;
  min-height: 0;
  overflow-y: auto;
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

/* ─── form fields ──────────────────────────────────────────────────────────── */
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

.field-error {
  font-size: 0.76rem;
  color: var(--color-red);
  line-height: 1.4;
}

/* ─── buttons ──────────────────────────────────────────────────────────────── */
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

/* ─── spinner ──────────────────────────────────────────────────────────────── */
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

@keyframes spin {
  to { transform: rotate(360deg); }
}

@media (prefers-reduced-motion: reduce) {
  .spinner { animation: none; border-top-color: currentColor; }
}

/* ─── pushed-source item picker ────────────────────────────────────────────── */
.pushed-items { display: flex; flex-wrap: wrap; gap: 8px; }
.pushed-item { display: inline-flex; align-items: center; gap: 6px; border: 1px solid var(--color-border); border-radius: 8px; padding: 4px 10px; font-size: 12px; cursor: pointer; }
</style>
