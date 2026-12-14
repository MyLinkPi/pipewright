<script setup lang="ts">
// GroupsView.vue — 身份组(EasyTier ACL 身份组):本机声明所属的组,平台节点的 ACL 规则
// 按组放行或拦截流量。所属组与已知组密钥作为一个整体提交(后端一起校验:所属组必须有密钥)。
import { computed, onMounted, ref } from 'vue'
import { NButton, NCard, NInput, NSwitch, NTag, useMessage } from 'naive-ui'
import { useConfigStore } from '../stores/config'
import { useStatusStore } from '../stores/status'
import { buildJoinPatch, joinDraft, type JoinDraft } from '../lib/configDraft'
import { validateGroups } from '../lib/validate'

const config = useConfigStore()
const status = useStatusStore()
const message = useMessage()

// 草稿取整个 join(其余字段与基线相同,不会产生提交);只有身份组行可编辑。
const draft = ref<JoinDraft | null>(null)
const base = ref<JoinDraft | null>(null)
const saving = ref(false)

const groups = computed(() => draft.value?.groups ?? [])

function syncDraft(): void {
  const view = config.view
  if (!view) return
  draft.value = joinDraft(view.join)
  base.value = joinDraft(view.join)
}

onMounted(async () => {
  if (!config.view) await config.load()
  syncDraft()
})

const dirty = computed(
  () => !!draft.value && !!base.value && Object.keys(buildJoinPatch(draft.value, base.value)).length > 0,
)

// hasSecret 报告该组在已存配置里是否已有密钥(密钥输入框留空 = 保持)。
function hasSecret(name: string): boolean {
  return (config.view?.join.groupSecrets ?? []).some((s) => s.name === name.trim())
}

function addGroup(): void {
  if (!draft.value) return
  draft.value.groups = [...draft.value.groups, { name: '', secret: '', member: false }]
}

function removeGroup(index: number): void {
  if (!draft.value) return
  draft.value.groups = draft.value.groups.filter((_, i) => i !== index)
}

async function save(): Promise<void> {
  if (!draft.value || !base.value) return
  const err = validateGroups(draft.value.groups.map((g) => ({ ...g, hasSecret: hasSecret(g.name) })))
  if (err) {
    message.error(err)
    return
  }
  saving.value = true
  try {
    await config.save(buildJoinPatch(draft.value, base.value))
    syncDraft()
    await status.refresh()
    message.success('已保存并应用（组网可能短暂重连）')
  } catch (e) {
    message.error(e instanceof Error ? e.message : String(e))
  } finally {
    saving.value = false
  }
}

const currentGroups = computed(() => status.snapshot?.join.groups ?? [])
// EasyTier 不提供运行时回读,只能如实说明配置是否随连接下发。
const stateText = computed(() => {
  const snap = status.snapshot
  if (!snap) return '—'
  if (!snap.configured) return '未配置集群连接'
  if (!snap.enabled) return '未连接（连接后随配置下发）'
  return snap.supervisor.running ? '已随连接配置下发' : '连接中…'
})
</script>

<template>
  <div class="page">
    <n-card title="身份组（ACL）" size="small">
      <template #header-extra>
        <n-tag v-if="dirty" size="small" type="warning">有未保存修改</n-tag>
      </template>
      <p class="faint hint">
        身份组是本机在集群里的访问身份：平台节点的 ACL 规则按组放行或拦截流量。
        组名与组密钥须与集群其余节点的组定义一致；打开「本机加入」的组才会对本机生效。
        平台节点尚未配置相同的组时，本机的组声明不产生访问控制效果。
      </p>

      <div class="field-head">
        <span class="faint">组列表（组名 / 组密钥 / 本机是否加入）</span>
        <n-button size="tiny" @click="addGroup">添加组</n-button>
      </div>
      <div v-if="groups.length > 0" class="groups">
        <div v-for="(group, index) in groups" :key="index" class="group-row">
          <n-input v-model:value="group.name" placeholder="如 admin" class="name" />
          <n-input
            v-model:value="group.secret"
            type="password"
            show-password-on="click"
            class="grow"
            :placeholder="hasSecret(group.name) ? '已配置，留空保持不变' : '组密钥（至少 4 个字符）'"
          />
          <label class="member">
            <n-switch v-model:value="group.member" size="small" />
            <span class="faint">本机加入</span>
          </label>
          <n-button size="small" quaternary @click="removeGroup(index)">删除</n-button>
        </div>
      </div>
      <div v-else class="faint hint">未配置身份组</div>

      <template #action>
        <div class="actions">
          <n-button size="small" @click="syncDraft">重置</n-button>
          <n-button size="small" type="primary" :loading="saving" :disabled="!dirty" @click="save">
            保存并应用
          </n-button>
        </div>
      </template>
    </n-card>

    <n-card title="运行状态" size="small">
      <div class="kv">
        <span class="faint">本机所属</span>
        <span>{{ currentGroups.length > 0 ? currentGroups.join('、') : '未加入任何组' }}</span>
      </div>
      <div class="kv">
        <span class="faint">状态</span>
        <span>{{ stateText }}</span>
      </div>
    </n-card>
  </div>
</template>

<style scoped>
.page {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.hint {
  margin: 0 0 10px;
  font-size: 13px;
}

.field-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  margin: 14px 0 6px;
  font-size: 13px;
}

.groups {
  display: flex;
  flex-direction: column;
  gap: 6px;
}

.group-row {
  display: flex;
  gap: 8px;
  align-items: center;
}

.name {
  width: 180px;
  flex: 0 0 180px;
}

.grow {
  flex: 1;
}

.member {
  display: flex;
  align-items: center;
  gap: 6px;
  white-space: nowrap;
  cursor: pointer;
  user-select: none;
}

.kv {
  display: flex;
  gap: 12px;
  padding: 4px 0;
  font-size: 14px;
}

.actions {
  display: flex;
  justify-content: flex-end;
  gap: 8px;
}
</style>
