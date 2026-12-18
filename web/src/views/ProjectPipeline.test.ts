/**
 * ProjectPipeline 视图级回归:
 *  ① settings 加载失败时,vars/envs tab 点保存不再「假成功」(错误横幅 + 不发请求)。
 *  ② 脏检查键序无关:画布回写内容等价但键序不同的 stages 不报脏(改回原值不判脏)。
 *  ③ 保存并运行:先全 scope 落库再弹触发弹窗;保存失败不弹;创建运行后跳转运行详情。
 * 重型子面板全部 stub;API 层 vi.mock。
 */
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { nextTick } from 'vue'

import type { PipelineDTO, PipelineStage } from '../api/pipeline'
import type { SettingsDTO } from '../api/pipelineSettings'
import { saveSettings } from '../api/pipelineSettings'
import type { Project } from '../api/projects'

// ─── API mocks ───────────────────────────────────────────────────────────────

const getPipelineMock = vi.fn()
const getSettingsMock = vi.fn()
const listProjectsMock = vi.fn()
const routerPushMock = vi.fn()
const routerReplaceMock = vi.fn()

vi.mock('../api/pipeline', () => ({
  getPipeline: (...args: unknown[]) => getPipelineMock(...args),
  savePipeline: vi.fn(),
}))
vi.mock('../api/pipelineSettings', () => ({
  getSettings: (...args: unknown[]) => getSettingsMock(...args),
  saveSettings: vi.fn(),
}))
vi.mock('../api/credentials', () => ({ listCredentials: vi.fn().mockResolvedValue([]) }))
vi.mock('../api/projects', () => ({
  listProjects: (...args: unknown[]) => listProjectsMock(...args),
  updateProject: vi.fn(),
}))
vi.mock('../api/servers', () => ({ listServers: vi.fn().mockResolvedValue([]) }))
vi.mock('../api/notifications', () => ({ listChannels: vi.fn().mockResolvedValue([]) }))
vi.mock('../api/objectStores', () => ({ listObjectStores: vi.fn().mockResolvedValue([]) }))
vi.mock('../api/pipelineValidation', () => ({ getValidation: vi.fn().mockResolvedValue({ ready: true, issues: [] }) }))

let routeQuery: Record<string, string> = { tab: 'vars' }
vi.mock('vue-router', () => ({
  useRoute: () => ({ params: { id: 'p1' }, query: routeQuery }),
  useRouter: () => ({
    replace: (...args: unknown[]) => routerReplaceMock(...args),
    push: (...args: unknown[]) => routerPushMock(...args),
    beforeEach: vi.fn(() => vi.fn()),
  }),
}))

import ProjectPipeline from './ProjectPipeline.vue'

// ─── Fixtures ────────────────────────────────────────────────────────────────

function pipelineDTO(stages: PipelineStage[]): PipelineDTO {
  return { stages, yaml: '', status: 'draft', updatedAt: '2026-01-01T00:00:00Z' }
}

function settingsDTO(): SettingsDTO {
  return {
    build: {
      model: 'dockerfile',
      dockerfilePath: 'Dockerfile',
      toolchain: { language: '', version: '' },
      artifactType: 'image',
      vars: [],
      cache: { enabled: false, paths: [] },
    },
    updatedAt: '2026-01-01T00:00:00Z',
  }
}

function projectDTO(over: Partial<Project> = {}): Project {
  return {
    id: 'p1',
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
    ...over,
  }
}

/** 供脏检查用例:stub 画布组件,捕获实例以便手动 emit update。 */
const PipelineCanvasStub = {
  name: 'PipelineCanvas',
  template: '<div class="canvas-stub" />',
  emits: ['update'],
}

/** 供保存并运行用例:stub 触发弹窗,断言 props / 手动 emit close、triggered。 */
const ManualTriggerModalStub = {
  name: 'ManualTriggerModal',
  template: '<div class="trigger-stub" />',
  props: ['project', 'note'],
  emits: ['close', 'triggered'],
}

/** 供 hooks tab 用例:stub 调用记录面板,断言 active 门控随 tab 深链联动。 */
const HookCallsPanelStub = {
  name: 'HookCallsPanel',
  template: '<div class="hooks-stub" />',
  props: ['projectId', 'active'],
  emits: [],
}

/** 供 hooks 入口用例:stub 触发器面板,可手动 emit openHooks。 */
const TriggersPanelStub = {
  name: 'TriggersPanel',
  template: '<div class="triggers-stub" />',
  props: ['projectId'],
  emits: ['openHooks'],
}

function mountView() {
  return mount(ProjectPipeline, {
    global: {
      stubs: {
        PipelineCanvas: PipelineCanvasStub,
        ManualTriggerModal: ManualTriggerModalStub,
        VarsCacheTab: true,
        TriggersPanel: true,
        HookCallsPanel: HookCallsPanelStub,
        RunnerPanel: true,
        ValidationPanel: true,
        AIGenerateWizard: true,
        RiskAnnotationModal: true,
        YamlImportModal: true,
        TemplatePickerModal: true,
        PacPreviewModal: true,
        AppTooltip: true,
        RouterLink: { template: '<a><slot /></a>' },
      },
    },
  })
}

beforeEach(() => {
  vi.clearAllMocks()
  routeQuery = { tab: 'vars' }
  getPipelineMock.mockResolvedValue(pipelineDTO([]))
  // 默认项目列表为空 → project 未加载(「保存并运行」按钮禁用);相关用例自行覆盖。
  listProjectsMock.mockResolvedValue([])
})

describe('ProjectPipeline — settings 加载失败时保存不假成功', () => {
  it('loadSettings 失败 → vars tab 保存:错误横幅、不发 saveSettings、无成功横幅', async () => {
    getSettingsMock.mockRejectedValue(new Error('boom'))
    const w = mountView()
    await flushPromises()

    await w.find('.top-btn--save').trigger('click')
    await flushPromises()

    expect(saveSettings).not.toHaveBeenCalled()
    const banner = w.find('.pipeline-banner--error')
    expect(banner.exists()).toBe(true)
    expect(banner.text()).toContain('设置尚未加载成功')
    expect(w.find('.pipeline-banner--success').exists()).toBe(false)
  })

  it('loadSettings 成功且无任何脏改动 → 保存:不发包,如实提示「没有未保存的修改」', async () => {
    getSettingsMock.mockResolvedValue(settingsDTO())
    const w = mountView()
    await flushPromises()

    await w.find('.top-btn--save').trigger('click')
    await flushPromises()

    expect(saveSettings).not.toHaveBeenCalled()
    expect(w.find('.pipeline-banner--success').text()).toContain('没有未保存的修改')
  })
})

// ─── #190 回归:按 dirty 全 scope 保存,不再按激活 tab 决定范围 ────────────────

/** 供 settings 脏用例:stub VarsCacheTab,捕获实例以手动 emit update。 */
const VarsCacheTabStub = {
  name: 'VarsCacheTab',
  template: '<div class="vars-stub" />',
  emits: ['update'],
}

/** 供模板应用用例:stub TemplatePickerModal,可手动 emit applied。 */
const TemplatePickerModalStub = {
  name: 'TemplatePickerModal',
  template: '<div class="tpl-stub" />',
  emits: ['applied', 'close'],
}

function mountViewEx(extra: Record<string, unknown> = {}) {
  return mount(ProjectPipeline, {
    global: {
      stubs: {
        PipelineCanvas: PipelineCanvasStub,
        VarsCacheTab: VarsCacheTabStub,
        ManualTriggerModal: ManualTriggerModalStub,
        TriggersPanel: TriggersPanelStub,
        HookCallsPanel: HookCallsPanelStub,
        RunnerPanel: true,
        ValidationPanel: true,
        AIGenerateWizard: true,
        RiskAnnotationModal: true,
        YamlImportModal: true,
        TemplatePickerModal: TemplatePickerModalStub,
        PacPreviewModal: true,
        AppTooltip: true,
        RouterLink: { template: '<a><slot /></a>' },
        ...extra,
      },
    },
  })
}

describe('ProjectPipeline — 按 dirty 全 scope 保存(#190)', () => {
  const serverStage: PipelineStage = { id: 'p_s1', name: 's1', jobs: [] } as unknown as PipelineStage

  function dirtyBuild(dto: SettingsDTO): SettingsDTO {
    return { ...dto, build: { ...dto.build, dockerfilePath: 'Dockerfile.prod' } }
  }

  it('激活 vars tab 但只有画布脏 → 保存发 savePipeline 不发 saveSettings(与激活 tab 无关)', async () => {
    getSettingsMock.mockResolvedValue(settingsDTO())
    getPipelineMock.mockResolvedValue(pipelineDTO([serverStage]))
    const { savePipeline } = await import('../api/pipeline')
    vi.mocked(savePipeline).mockResolvedValue(pipelineDTO([serverStage]))
    const w = mountViewEx()
    await flushPromises()

    // 画布替换 stages → pipeline 脏;settings 未动。
    w.findComponent(PipelineCanvasStub).vm.$emit('update', [{ ...serverStage, name: 's1-renamed' } as unknown as PipelineStage])
    await nextTick()
    await w.find('.top-btn--save').trigger('click')
    await flushPromises()

    expect(savePipeline).toHaveBeenCalledTimes(1)
    expect(saveSettings).not.toHaveBeenCalled()
    expect(w.find('.pipeline-banner--success').text()).toContain('流水线已保存')
  })

  it('settings 与画布都脏 → 两个 scope 依次保存', async () => {
    getSettingsMock.mockResolvedValue(settingsDTO())
    vi.mocked(saveSettings).mockResolvedValue(settingsDTO())
    getPipelineMock.mockResolvedValue(pipelineDTO([serverStage]))
    const { savePipeline } = await import('../api/pipeline')
    vi.mocked(savePipeline).mockResolvedValue(pipelineDTO([serverStage]))
    const w = mountViewEx()
    await flushPromises()

    w.findComponent(VarsCacheTabStub).vm.$emit('update', dirtyBuild(settingsDTO()).build)
    w.findComponent(PipelineCanvasStub).vm.$emit('update', [{ ...serverStage, name: 'renamed' } as unknown as PipelineStage])
    await nextTick()
    await w.find('.top-btn--save').trigger('click')
    await flushPromises()

    expect(saveSettings).toHaveBeenCalledTimes(1)
    expect(savePipeline).toHaveBeenCalledTimes(1)
    expect(w.find('.pipeline-banner--success').exists()).toBe(true)
  })

  it('settings 保存成功但画布保存失败 → 错误横幅如实列出已保存 scope(#190 部分失败可见)', async () => {
    getSettingsMock.mockResolvedValue(settingsDTO())
    vi.mocked(saveSettings).mockResolvedValue(settingsDTO())
    getPipelineMock.mockResolvedValue(pipelineDTO([serverStage]))
    const { savePipeline } = await import('../api/pipeline')
    vi.mocked(savePipeline).mockRejectedValue(new Error('boom'))
    const w = mountViewEx()
    await flushPromises()

    w.findComponent(VarsCacheTabStub).vm.$emit('update', dirtyBuild(settingsDTO()).build)
    w.findComponent(PipelineCanvasStub).vm.$emit('update', [{ ...serverStage, name: 'renamed' } as unknown as PipelineStage])
    await nextTick()
    await w.find('.top-btn--save').trigger('click')
    await flushPromises()

    expect(saveSettings).toHaveBeenCalledTimes(1)
    const banner = w.find('.pipeline-banner--error')
    expect(banner.exists()).toBe(true)
    expect(banner.text()).toContain('变量')
  })

  it('模板应用只重载流水线,不再覆写未保存的 settings 草稿(#190)', async () => {
    getSettingsMock.mockResolvedValue(settingsDTO())
    getPipelineMock.mockResolvedValue(pipelineDTO([serverStage]))
    const w = mountViewEx()
    await flushPromises()
    const settingsCallsBefore = getSettingsMock.mock.calls.length

    // 打开模板弹窗(v-if 挂载),再触发 applied(stages-only 持久化):
    // 此前会 loadSettings() 把草稿冲掉。
    // 头部按钮按顺序找到「模板」入口(点击后模板弹窗挂载)。
    for (const btn of w.findAll('.top-btn')) {
      await btn.trigger('click')
      if (w.findComponent(TemplatePickerModalStub).exists()) break
    }
    expect(w.findComponent(TemplatePickerModalStub).exists()).toBe(true)
    w.findComponent(TemplatePickerModalStub).vm.$emit('applied', pipelineDTO([serverStage]))
    await flushPromises()

    expect(getPipelineMock.mock.calls.length).toBeGreaterThanOrEqual(2)
    expect(getSettingsMock.mock.calls.length).toBe(settingsCallsBefore) // 未再拉 settings
  })
})

describe('ProjectPipeline — 脏检查键序无关(改回原值不判脏)', () => {
  const serverStages: PipelineStage[] = [
    {
      id: 'stg_1',
      name: '构建',
      kind: 'build',
      jobs: [
        {
          id: 'job_1',
          name: '前端',
          type: 'build_nodejs',
          summary: '',
          // 服务器 DTO 键序:image 在前
          config: { image: 'node:20', commands: 'npm ci' },
        },
      ],
    },
  ]

  it('画布回写内容等价但 config 键序不同 → 不报脏', async () => {
    routeQuery = { tab: 'canvas' }
    getPipelineMock.mockResolvedValue(pipelineDTO(serverStages))
    getSettingsMock.mockResolvedValue(settingsDTO())
    const w = mountView()
    await flushPromises()
    expect(w.find('.unsaved-chip').exists()).toBe(false)

    // JobDrawer 以 {...extras, ...typed} 重建 config → 键序颠倒、内容等价。
    const reordered: PipelineStage[] = [
      {
        ...serverStages[0],
        jobs: [{ ...serverStages[0].jobs[0], config: { commands: 'npm ci', image: 'node:20' } }],
      },
    ]
    w.findComponent(PipelineCanvasStub).vm.$emit('update', reordered)
    await nextTick()

    expect(w.find('.unsaved-chip').exists()).toBe(false)
  })

  it('内容真变更仍报脏(对照组)', async () => {
    routeQuery = { tab: 'canvas' }
    getPipelineMock.mockResolvedValue(pipelineDTO(serverStages))
    getSettingsMock.mockResolvedValue(settingsDTO())
    const w = mountView()
    await flushPromises()

    const changed: PipelineStage[] = [
      {
        ...serverStages[0],
        jobs: [{ ...serverStages[0].jobs[0], config: { image: 'node:22', commands: 'npm ci' } }],
      },
    ]
    w.findComponent(PipelineCanvasStub).vm.$emit('update', changed)
    await nextTick()

    expect(w.find('.unsaved-chip').exists()).toBe(true)
    // 位置回归:未保存提示应与状态标签同处标题区,而非混进右上操作按钮组
    expect(w.find('.pipeline-title .unsaved-chip').exists()).toBe(true)
    expect(w.find('.pipeline-top-actions .unsaved-chip').exists()).toBe(false)
  })
})

describe('ProjectPipeline — 保存并运行', () => {
  const serverStage: PipelineStage = { id: 'p_s1', name: 's1', jobs: [] } as unknown as PipelineStage
  const renamedStages = (): PipelineStage[] => [{ ...serverStage, name: 'renamed' } as unknown as PipelineStage]

  /** 项目已加载、流水线与 settings 就绪的干净编辑器。 */
  async function mountReady(project: Project = projectDTO()) {
    listProjectsMock.mockResolvedValue([project])
    getSettingsMock.mockResolvedValue(settingsDTO())
    getPipelineMock.mockResolvedValue(pipelineDTO([serverStage]))
    const { savePipeline } = await import('../api/pipeline')
    vi.mocked(savePipeline).mockResolvedValue(pipelineDTO([serverStage]))
    const w = mountViewEx()
    await flushPromises()
    return w
  }

  /** 点「保存并运行」并等保存流程走完,返回触发弹窗 stub。 */
  async function clickSaveAndRun(w: Awaited<ReturnType<typeof mountReady>>) {
    await w.find('.top-btn--run').trigger('click')
    await flushPromises()
    return w.findComponent(ManualTriggerModalStub)
  }

  it('位置回归:紧邻「保存」左侧,原主按钮仍在最右', async () => {
    const w = await mountReady()
    const actions = w.findAll('.pipeline-top-actions .top-btn')

    expect(actions[actions.length - 1].classes()).toContain('top-btn--save')
    expect(actions[actions.length - 2].classes()).toContain('top-btn--run')
    expect(actions[actions.length - 2].text()).toBe('保存并运行')
  })

  it('没有未保存的修改 → 不发包,直接弹触发弹窗(带项目信息,不带说明)', async () => {
    const { savePipeline } = await import('../api/pipeline')
    const w = await mountReady()
    const stub = await clickSaveAndRun(w)

    expect(savePipeline).not.toHaveBeenCalled()
    expect(saveSettings).not.toHaveBeenCalled()
    expect(stub.exists()).toBe(true)
    expect(stub.props('project')).toMatchObject({ id: 'p1', defaultBranch: 'main' })
    expect(stub.props('note')).toBe('')
    expect(routerPushMock).not.toHaveBeenCalled()
  })

  it('画布脏 → 先落库,全部成功后才弹触发弹窗', async () => {
    const { savePipeline } = await import('../api/pipeline')
    const w = await mountReady()
    w.findComponent(PipelineCanvasStub).vm.$emit('update', renamedStages())
    await nextTick()
    expect(w.findComponent(ManualTriggerModalStub).exists()).toBe(false)

    const stub = await clickSaveAndRun(w)

    expect(savePipeline).toHaveBeenCalledTimes(1)
    expect(stub.exists()).toBe(true)
    // 落库后画布不再脏
    expect(w.find('.unsaved-chip').exists()).toBe(false)
  })

  it('保存失败 → 停在错误横幅,不弹触发弹窗(不拿未落库的配置去跑)', async () => {
    const { savePipeline } = await import('../api/pipeline')
    const w = await mountReady()
    vi.mocked(savePipeline).mockRejectedValue(new Error('boom'))
    w.findComponent(PipelineCanvasStub).vm.$emit('update', renamedStages())
    await nextTick()

    const stub = await clickSaveAndRun(w)

    expect(savePipeline).toHaveBeenCalledTimes(1)
    expect(w.find('.pipeline-banner--error').exists()).toBe(true)
    expect(stub.exists()).toBe(false)
  })

  it('保存进行中:只有被点的按钮转圈,「保存」仅禁用', async () => {
    const { savePipeline } = await import('../api/pipeline')
    const w = await mountReady()
    let release!: (dto: PipelineDTO) => void
    vi.mocked(savePipeline).mockReturnValue(new Promise<PipelineDTO>((resolve) => { release = resolve }))
    w.findComponent(PipelineCanvasStub).vm.$emit('update', renamedStages())
    await nextTick()

    await w.find('.top-btn--run').trigger('click')
    await nextTick()

    const runBtn = w.find('.top-btn--run')
    const saveBtn = w.find('.top-btn--save')
    expect(runBtn.text()).toContain('保存中')
    expect(runBtn.attributes('aria-busy')).toBe('true')
    expect(saveBtn.text()).toBe('保存')
    expect(saveBtn.attributes('disabled')).toBeDefined()
    expect(w.findComponent(ManualTriggerModalStub).exists()).toBe(false)

    release(pipelineDTO([serverStage]))
    await flushPromises()

    expect(w.findComponent(ManualTriggerModalStub).exists()).toBe(true)
    expect(w.find('.top-btn--save').attributes('disabled')).toBeUndefined()
  })

  it('弹窗创建运行 → 收起弹窗并跳转运行详情', async () => {
    const w = await mountReady()
    await clickSaveAndRun(w)

    w.findComponent(ManualTriggerModalStub).vm.$emit('triggered', { id: 'run_9' })
    await nextTick()

    expect(routerPushMock).toHaveBeenCalledWith('/runs/run_9')
    expect(w.findComponent(ManualTriggerModalStub).exists()).toBe(false)
  })

  it('弹窗关闭 → 留在编辑器,不创建运行', async () => {
    const w = await mountReady()
    await clickSaveAndRun(w)

    w.findComponent(ManualTriggerModalStub).vm.$emit('close')
    await nextTick()

    expect(w.findComponent(ManualTriggerModalStub).exists()).toBe(false)
    expect(routerPushMock).not.toHaveBeenCalled()
  })

  it('流水线即代码开启 → 弹窗说明本次运行读仓库文件(含项目指定的文件名)', async () => {
    const w = await mountReady(projectDTO({ pacEnabled: true, pacFile: 'ci/pw.yml' }))
    const stub = await clickSaveAndRun(w)

    expect(stub.props('note')).toContain('流水线即代码')
    expect(stub.props('note')).toContain('ci/pw.yml')
  })

  it('项目信息未加载 → 按钮禁用(弹窗无从取默认分支),「保存」不受影响', async () => {
    getSettingsMock.mockResolvedValue(settingsDTO())
    getPipelineMock.mockResolvedValue(pipelineDTO([serverStage]))
    const w = mountViewEx()
    await flushPromises()

    expect(w.find('.top-btn--run').attributes('disabled')).toBeDefined()
    expect(w.find('.top-btn--save').attributes('disabled')).toBeUndefined()
  })
})

// ─── 第五个 tab:调用记录(hooks)──────────────────────────────────────────────

describe('ProjectPipeline — hooks tab(深链与门控)', () => {
  it('?tab=hooks 深链 → 第五个 tab 激活且 HookCallsPanel 收到 active=true', async () => {
    routeQuery = { tab: 'hooks' }
    const w = mountViewEx()
    await flushPromises()

    const hooksPanel = w.findComponent(HookCallsPanelStub)
    expect(hooksPanel.exists()).toBe(true)
    expect(hooksPanel.props('active')).toBe(true)
    expect(hooksPanel.props('projectId')).toBe('p1')

    const activeTabBtn = w.find('.tab-btn--active')
    expect(activeTabBtn.attributes('id')).toBe('tab-hooks')
    expect(w.findAll('.tab-btn')).toHaveLength(5)
    // 面板容器挂载(面板内部自行决定是否拉取),tabpanel 的可及性属性接好
    expect(w.find('#tabpanel-hooks').attributes('aria-labelledby')).toBe('tab-hooks')
  })

  it('默认 canvas tab → HookCallsPanel 收到 active=false(不加载)', async () => {
    routeQuery = { tab: 'canvas' }
    const w = mountViewEx()
    await flushPromises()
    expect(w.findComponent(HookCallsPanelStub).props('active')).toBe(false)
  })

  it('点击 tab 栏「调用记录」→ replace 深链 ?tab=hooks', async () => {
    routeQuery = { tab: 'canvas' }
    const w = mountViewEx()
    await flushPromises()
    await w.find('#tab-hooks').trigger('click')
    expect(routerReplaceMock).toHaveBeenCalledWith({ query: { tab: 'hooks' } })
  })

  it('触发设置面板 emit openHooks → 切到 hooks tab(同一深链语义)', async () => {
    routeQuery = { tab: 'triggers' }
    const w = mountViewEx()
    await flushPromises()
    w.findComponent(TriggersPanelStub).vm.$emit('openHooks')
    await nextTick()
    expect(routerReplaceMock).toHaveBeenCalledWith({ query: { tab: 'hooks' } })
  })
})
