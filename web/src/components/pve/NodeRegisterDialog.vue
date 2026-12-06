<script setup lang="ts">
/*
  NodeRegisterDialog.vue — PVE 集群「登记新增机器」(发现 + 确认混合)。

  打开时经 discoverPVENodes 读取集群真实节点(/cluster/status)并比对登记状态:
    - registered 已在本池(只读徽章,不入列表);
    - attachable 池外已有同 host 服务器(勾选即归池,凭据沿用原机器);
    - missing 未登记(勾选 + 补填地址/用户/端口/凭据,预填池内种子机默认值)。
  提交经 registerPVENodes 批量幂等归池;逐台结果,单台失败隔离(弹窗保留供重试)。
  登记是平台侧写操作,不受集群 readonly 闸门限制。凭据明文绝不进前端日志。
*/
import { ref, computed, onMounted } from 'vue'
import { useI18n } from 'vue-i18n'
import { NIcon } from 'naive-ui'
import { Server } from '@vicons/tabler'
import {
  discoverPVENodes, registerPVENodes,
  type PVENodeCandidate, type PVENodeDiscovery,
  type PVERegisterNodeInput,
} from '../../api/pveAdmin'
import { listCredentials, type Credential } from '../../api/credentials'
import { HttpError } from '../../api/http'
import { useToast } from '../../composables/useToast'
import AppSelect from '../ui/AppSelect.vue'

const props = defineProps<{ clusterId: string; clusterName: string }>()
const emit = defineEmits<{ close: []; registered: [] }>()

const { t } = useI18n()
const toast = useToast()
const errMsg = (err: unknown, fallback: string): string =>
  err instanceof HttpError ? (err.apiError?.message ?? fallback) : fallback

// ─── 加载 / 提交态 ─────────────────────────────────────────────────────────────
const loading = ref(true)
const loadError = ref('')
const submitting = ref(false)
const banner = ref('')

// ─── 发现结果 + 凭据下拉 ───────────────────────────────────────────────────────
const discovery = ref<PVENodeDiscovery | null>(null)
const credentials = ref<Credential[]>([])
const sshCredentials = computed(() =>
  credentials.value.filter((c) => c.type === 'ssh_key' || c.type === 'ssh_password'))
const credentialOptions = computed(() =>
  sshCredentials.value.map((c) => ({ value: c.id, label: c.name, hint: c.maskedValue })))
const sudoCredentials = computed(() =>
  credentials.value.filter((c) => c.type === 'sudo_password'))
const sudoOptions = computed(() =>
  sudoCredentials.value.map((c) => ({ value: c.id, label: c.name, hint: c.maskedValue })))

// ─── 待登记节点行(missing 全字段可编辑;attachable 仅勾选归池) ──────────────────
interface NodeRow {
  node: PVENodeCandidate
  selected: boolean
  host: string
  user: string
  port: number
  credentialId: string
  error: string
}
const rows = ref<NodeRow[]>([])
const sudoCredentialId = ref('')

const nodes = computed(() => discovery.value?.nodes ?? [])
const registeredCount = computed(() => nodes.value.filter((n) => n.status === 'registered').length)
const selectedCount = computed(() => rows.value.filter((r) => r.selected).length)
const hasMissing = computed(() => rows.value.some((r) => r.node.status === 'missing'))

async function load(): Promise<void> {
  loading.value = true
  loadError.value = ''
  try {
    const [d, creds] = await Promise.all([
      discoverPVENodes(props.clusterId),
      listCredentials().catch(() => [] as Credential[]),
    ])
    discovery.value = d
    credentials.value = creds
    const seed = d.seed
    sudoCredentialId.value = seed?.sudoCredentialId ?? ''
    rows.value = (d.nodes ?? [])
      .filter((n) => n.status !== 'registered')
      .map((n) => ({
        node: n,
        selected: true,
        // attachable 用既有服务器真实 host 定位(后端按 host 归池);missing 用节点地址。
        host: n.status === 'attachable' ? (n.serverHost || n.addr || n.name) : (n.addr || n.name),
        user: seed?.user ?? 'root',
        port: seed?.port ?? 22,
        credentialId: seed?.credentialId ?? '',
        error: '',
      }))
  } catch (err) {
    loadError.value = errMsg(err, t('pveAdmin.errNetwork'))
  } finally {
    loading.value = false
  }
}

onMounted(load)

function validate(): boolean {
  let ok = true
  for (const r of rows.value) {
    r.error = ''
    if (!r.selected) continue
    if (!r.host.trim()) { r.error = t('pveAdmin.nodeErrHost'); ok = false; continue }
    if (r.node.status === 'missing') {
      if (!r.user.trim()) { r.error = t('pveAdmin.nodeErrUser'); ok = false }
      else if (!r.credentialId) { r.error = t('pveAdmin.nodeErrCredential'); ok = false }
      else if (!Number.isInteger(r.port) || r.port < 1 || r.port > 65535) { r.error = t('pveAdmin.nodeErrPort'); ok = false }
    }
  }
  return ok
}

async function submit(): Promise<void> {
  if (submitting.value) return
  banner.value = ''
  if (selectedCount.value === 0) { banner.value = t('pveAdmin.nodeErrNoneSelected'); return }
  if (!validate()) return
  const items: PVERegisterNodeInput[] = rows.value
    .filter((r) => r.selected)
    .map((r) => r.node.status === 'attachable'
      ? { name: r.node.name, host: r.host.trim() }
      : {
          name: r.node.name, host: r.host.trim(), port: r.port,
          user: r.user.trim(), credentialId: r.credentialId,
          sudoCredentialId: sudoCredentialId.value || undefined,
        })
  submitting.value = true
  try {
    const res = await registerPVENodes(props.clusterId, items)
    if (res.failed === 0) {
      toast.success(t('pveAdmin.nodeRegisterSuccess', { n: res.ok }))
      emit('registered')
      emit('close')
      return
    }
    // 部分失败:刷新发现(成功节点转 registered 出列),保留失败节点并回填逐台错误。
    const failedItems = (res.items ?? []).filter((it) => !it.ok)
    toast.error(t('pveAdmin.nodeRegisterPartial', { ok: res.ok, failed: res.failed }))
    await load()
    for (const it of failedItems) {
      const r = rows.value.find((row) => row.node.name === it.name)
      if (r) r.error = it.error || t('pveAdmin.nodeErrRegister')
    }
    banner.value = t('pveAdmin.nodeRegisterPartial', { ok: res.ok, failed: res.failed })
  } catch (err) {
    banner.value = errMsg(err, t('pveAdmin.errNetwork'))
  } finally {
    submitting.value = false
  }
}
</script>

<template>
  <Teleport to="body">
    <div
      class="modal-scrim"
      role="dialog"
      :aria-label="t('pveAdmin.nodeRegisterTitle')"
      aria-modal="true"
      @click.self="emit('close')"
      @keydown.esc="emit('close')"
    >
      <form class="modal modal--wide" @submit.prevent="submit">
        <div class="modal-head">
          <span class="modal-icon"><NIcon :size="17"><Server /></NIcon></span>
          <div>
            <h2 class="modal-title">{{ t('pveAdmin.nodeRegisterTitle') }} · {{ clusterName }}</h2>
            <p class="modal-sub">{{ t('pveAdmin.nodeRegisterSub') }}</p>
          </div>
        </div>
        <div class="modal-body">
          <div v-if="loading" class="load-state">{{ t('pveAdmin.loading') }}</div>
          <div v-else-if="loadError" class="banner">{{ loadError }}</div>
          <template v-else>
            <p class="hint">
              {{ t('pveAdmin.nodeRegisterSummary', { total: nodes.length, registered: registeredCount, pending: rows.length }) }}
            </p>
            <p v-if="banner" class="banner" role="alert">{{ banner }}</p>
            <div v-if="rows.length === 0" class="load-state">{{ t('pveAdmin.nodeAllRegistered') }}</div>
            <div v-else class="node-list">
              <div v-for="r in rows" :key="r.node.name" class="node-row" :class="{ 'node-row--off': !r.selected }">
                <input v-model="r.selected" type="checkbox" class="node-check" :disabled="submitting" :aria-label="r.node.name" />
                <div class="node-main">
                  <div class="node-id">
                    <span class="node-dot" :class="r.node.online ? 'up' : 'down'" />
                    <strong class="node-name">{{ r.node.name }}</strong>
                    <span class="badge" :class="r.node.status === 'attachable' ? 'badge--warn' : 'badge--new'">
                      {{ r.node.status === 'attachable' ? t('pveAdmin.nodeStatusAttachable') : t('pveAdmin.nodeStatusMissing') }}
                    </span>
                  </div>
                  <p v-if="r.node.status === 'attachable'" class="hint">
                    {{ t('pveAdmin.nodeAttachHint', { name: r.node.serverName || r.node.name, host: r.host }) }}
                  </p>
                  <div v-else class="node-form">
                    <label class="field">
                      <span class="field-label">{{ t('pveAdmin.nodeFieldHost') }}</span>
                      <input v-model="r.host" class="field-input mono" type="text" :disabled="submitting" />
                    </label>
                    <div class="field-row">
                      <label class="field">
                        <span class="field-label">{{ t('pveAdmin.nodeFieldUser') }}</span>
                        <input v-model="r.user" class="field-input mono" type="text" :disabled="submitting" />
                      </label>
                      <label class="field">
                        <span class="field-label">{{ t('pveAdmin.nodeFieldPort') }}</span>
                        <input v-model.number="r.port" class="field-input mono" type="number" min="1" max="65535" :disabled="submitting" />
                      </label>
                    </div>
                    <label class="field">
                      <span class="field-label">{{ t('pveAdmin.nodeFieldCredential') }}</span>
                      <AppSelect
                        v-model="r.credentialId"
                        :options="credentialOptions"
                        searchable
                        portal
                        :placeholder="t('pveAdmin.nodePickCredential')"
                        :disabled="submitting"
                      />
                    </label>
                  </div>
                  <p v-if="r.error" class="field-error">{{ r.error }}</p>
                </div>
              </div>
            </div>
            <label v-if="hasMissing" class="field">
              <span class="field-label">{{ t('pveAdmin.nodeFieldSudo') }}</span>
              <AppSelect
                v-model="sudoCredentialId"
                :options="sudoOptions"
                searchable
                portal
                :placeholder="t('pveAdmin.nodeSudoOptional')"
                :disabled="submitting"
              />
              <span class="hint">{{ t('pveAdmin.nodeSudoHint') }}</span>
            </label>
          </template>
        </div>
        <div class="modal-foot">
          <button type="button" class="btn-secondary" :disabled="submitting" @click="emit('close')">
            {{ t('pveAdmin.cancel') }}
          </button>
          <button
            type="submit"
            class="btn-primary"
            :disabled="submitting || loading || !!loadError || selectedCount === 0"
            :aria-busy="submitting"
          >
            {{ submitting ? t('pveAdmin.nodeRegisterSubmitting') : t('pveAdmin.nodeRegisterSubmit', { n: selectedCount }) }}
          </button>
        </div>
      </form>
    </div>
  </Teleport>
</template>

<style scoped>
.modal-scrim {
  position: fixed;
  inset: 0;
  background: oklch(0% 0 0 / 0.62);
  display: grid;
  place-items: center;
  z-index: 100;
  padding: 24px;
}
.modal {
  width: 100%;
  max-width: 540px;
  max-height: min(90vh, calc(100dvh - 48px));
  display: flex;
  flex-direction: column;
  background: var(--color-card);
  border: 1px solid var(--color-border-strong);
  border-radius: var(--rounded-xl);
  box-shadow: var(--shadow-modal);
  overflow: hidden;
}
.modal--wide { max-width: 680px; }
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
.modal-title { font-size: 1rem; font-weight: 600; color: var(--color-text); margin-top: 2px; }
.modal-sub { font-size: 0.78rem; color: var(--color-faint); margin-top: 3px; }
.modal-body { padding: 18px 20px; display: flex; flex-direction: column; gap: 14px; min-height: 0; overflow-y: auto; }
.modal-foot {
  display: flex;
  justify-content: flex-end;
  gap: 10px;
  padding: 14px 20px 18px;
  border-top: 1px solid var(--color-border);
}
.load-state { padding: 28px 16px; text-align: center; color: var(--color-faint); font-size: 0.82rem; }
.banner {
  padding: 9px 12px;
  border-radius: var(--rounded);
  background: var(--color-red-soft, oklch(95% 0.03 25));
  color: var(--color-red);
  font-size: 0.78rem;
  line-height: 1.5;
}
.hint { font-size: 0.74rem; color: var(--color-faint); line-height: 1.5; }
.field { display: flex; flex-direction: column; gap: 6px; min-width: 0; }
.field-row { display: grid; grid-template-columns: 1fr 1fr; gap: 12px; }
.field-label { font-size: 0.76rem; font-weight: 500; color: var(--color-dim); }
.field-input {
  width: 100%;
  height: 36px;
  box-sizing: border-box;
  background: var(--color-inset);
  border: 1px solid var(--color-border);
  border-radius: var(--rounded);
  padding: 0 10px;
  color: var(--color-text);
  font-family: var(--font-sans);
  font-size: 0.84rem;
}
.field-input.mono { font-family: var(--font-mono); font-size: 0.8rem; }
.field-input:focus {
  outline: none;
  border-color: var(--color-primary);
  box-shadow: 0 0 0 3px var(--color-primary-soft);
}
.field-error { font-size: 0.74rem; color: var(--color-danger, #d4503e); }

.node-list { display: flex; flex-direction: column; gap: 10px; }
.node-row {
  display: grid;
  grid-template-columns: auto 1fr;
  gap: 12px;
  align-items: start;
  padding: 12px 14px;
  border: 1px solid var(--color-border);
  border-radius: var(--rounded);
  background: var(--color-card);
}
.node-row--off { opacity: 0.55; }
.node-check { margin-top: 3px; width: 15px; height: 15px; accent-color: var(--color-primary); cursor: pointer; }
.node-main { display: flex; flex-direction: column; gap: 8px; min-width: 0; }
.node-id { display: flex; align-items: center; gap: 8px; }
.node-dot { width: 8px; height: 8px; border-radius: 50%; flex-shrink: 0; }
.node-dot.up { background: var(--color-green); }
.node-dot.down { background: var(--color-red); }
.node-name { font-size: 0.86rem; color: var(--color-text); }
.badge {
  flex-shrink: 0;
  font-size: 0.66rem;
  padding: 2px 7px;
  border-radius: var(--rounded-full);
  font-weight: 600;
  background: var(--color-inset);
  color: var(--color-dim);
}
.badge--new { background: var(--color-primary-soft); color: var(--color-primary); }
.badge--warn { background: var(--color-red-soft, oklch(95% 0.03 25)); color: var(--color-red); }
.node-form { display: flex; flex-direction: column; gap: 10px; }

.btn-primary {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 36px;
  padding: 0 16px;
  background: var(--color-primary);
  color: var(--color-primary-contrast, #fff);
  border: none;
  border-radius: var(--rounded);
  font-size: 0.82rem;
  font-weight: 600;
  cursor: pointer;
}
.btn-primary:disabled { opacity: 0.55; cursor: not-allowed; }
.btn-secondary {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  height: 36px;
  padding: 0 12px;
  background: var(--color-card);
  color: var(--color-text);
  border: 1px solid var(--color-border-strong);
  border-radius: var(--rounded);
  font-size: 0.8rem;
  font-weight: 500;
  cursor: pointer;
}
.btn-secondary:disabled { opacity: 0.55; cursor: not-allowed; }
.mono { font-family: var(--font-mono); }
</style>