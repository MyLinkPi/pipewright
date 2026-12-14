/**
 * Projects 视图 — 项目卡片「运行」接线回归。
 *
 * 手动触发弹窗抽成共享组件 ManualTriggerModal 后,守住视图侧 wiring:
 * 点运行 → 以该项目挂载弹窗;triggered → 跳转运行详情并收起;close → 收起不跳转。
 * 视图其余弹窗 / 抽屉不在本测试范围,一律 stub;API 层 vi.mock。
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'

import type { Project } from '../api/projects'

const listProjectsMock = vi.fn()
const listCredentialsMock = vi.fn()
const routerPushMock = vi.fn()

vi.mock('../api/projects', () => ({
  listProjects: (...args: unknown[]) => listProjectsMock(...args),
}))
vi.mock('../api/credentials', () => ({
  listCredentials: (...args: unknown[]) => listCredentialsMock(...args),
}))
vi.mock('vue-router', () => ({
  useRouter: () => ({ push: (...args: unknown[]) => routerPushMock(...args) }),
}))

import Projects from './Projects.vue'

// ─── Fixtures ────────────────────────────────────────────────────────────────

function projectDTO(): Project {
  return {
    id: 'p-1',
    name: 'acme-web',
    repoUrl: 'https://example.com/acme/web.git',
    defaultBranch: 'main',
    credentialId: 'c-1',
    credentialName: 'cred',
    pacEnabled: false,
    prStatusEnabled: false,
    lastRunStatus: null,
    lastRunAt: null,
    serviceRegs: [],
    createdAt: '2026-01-01T00:00:00Z',
    updatedAt: '2026-01-01T00:00:00Z',
  }
}

/** stub 触发弹窗:只断言接线(props / 事件),弹窗自身行为见 ManualTriggerModal.test.ts。 */
const ManualTriggerModalStub = {
  name: 'ManualTriggerModal',
  template: '<div class="trigger-stub" />',
  props: ['project', 'note'],
  emits: ['close', 'triggered'],
}

let w: VueWrapper | undefined

beforeEach(() => {
  vi.clearAllMocks()
  listProjectsMock.mockResolvedValue([projectDTO()])
  listCredentialsMock.mockResolvedValue([])
})

afterEach(() => {
  w?.unmount()
  w = undefined
})

async function mountView() {
  w = mount(Projects, {
    global: {
      stubs: {
        ManualTriggerModal: ManualTriggerModalStub,
        CredentialSelect: true,
        ContainerAiPanel: true,
      },
    },
  })
  await flushPromises()
  return w
}

describe('Projects — 项目卡片「运行」接线', () => {
  it('点运行 → 以该项目挂载触发弹窗(不带说明条)', async () => {
    const view = await mountView()
    expect(view.findComponent(ManualTriggerModalStub).exists()).toBe(false)

    await view.find('.action-btn--run').trigger('click')

    const stub = view.findComponent(ManualTriggerModalStub)
    expect(stub.exists()).toBe(true)
    expect(stub.props('project')).toMatchObject({ id: 'p-1', name: 'acme-web' })
    expect(stub.props('note')).toBeUndefined()
  })

  it('弹窗创建运行 → 收起并跳转运行详情', async () => {
    const view = await mountView()
    await view.find('.action-btn--run').trigger('click')

    view.findComponent(ManualTriggerModalStub).vm.$emit('triggered', { id: 'run_7' })
    await flushPromises()

    expect(routerPushMock).toHaveBeenCalledWith('/runs/run_7')
    expect(view.findComponent(ManualTriggerModalStub).exists()).toBe(false)
  })

  it('弹窗关闭 → 收起,不跳转', async () => {
    const view = await mountView()
    await view.find('.action-btn--run').trigger('click')

    view.findComponent(ManualTriggerModalStub).vm.$emit('close')
    await flushPromises()

    expect(routerPushMock).not.toHaveBeenCalled()
    expect(view.findComponent(ManualTriggerModalStub).exists()).toBe(false)
  })
})
