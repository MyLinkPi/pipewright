/**
 * HookCallsPanel 组件回归:
 *  ① 加载门控:仅 active(tab 激活)且页面可见时拉取/轮询;挂载即 inactive 不发包,
 *     active 变 true / 页面重新可见后补拉;切走 / 卸载 / 页面隐藏后轮询停止。
 *  ② 稳定游标翻页:加载更多用上一页 nextBefore 作 before、按页追加;轮询只替换第一页,
 *     已加载的更早页原位不动;手动刷新按各页游标并行重取。
 *  ③ 交互:筛选重查、行点击开详情抽屉(切走 tab 收起)、运行链接跳 /runs/{id}。
 *  ④ 默认视图是 Webhook 接收记录:只请求 webhook.receive、按「事件 / 分支 + 结果」展示;
 *     类型筛选切「全部类型」才平铺其余 Hook。
 * API 层 vi.mock;抽屉以 stub 接线。
 */
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { mount, flushPromises, type VueWrapper } from '@vue/test-utils'

import { listHooks } from '../../api/hooks'
import type { HookSummary } from '../../api/hooks'

vi.mock('../../api/hooks', () => ({
  listHooks: vi.fn(),
  HOOK_TYPES: [
    'webhook.receive', 'stage.post', 'stage.notify', 'run.terminal.dispatch', 'run.notify',
    'notification.delivery', 'run.pr_status', 'run.chain', 'run.diagnose', 'deploy.diagnose',
    'approval.gate', 'approval.notify', 'mesh.trigger', 'mesh.shared_build',
  ],
  HOOK_STATUSES: ['running', 'success', 'failed', 'partial_failed', 'skipped', 'unknown'],
}))

const routerPush = vi.fn()
vi.mock('vue-router', () => ({
  useRouter: () => ({ push: (...args: unknown[]) => routerPush(...args) }),
}))

import HookCallsPanel from './HookCallsPanel.vue'

// ─── Fixtures ────────────────────────────────────────────────────────────────

/** 一条已触发运行的 Webhook 接收记录(默认视图的主体)。 */
function hook(over: Partial<HookSummary> = {}): HookSummary {
  return {
    id: 'inv-1',
    parentId: null,
    runId: 'run-1',
    stageId: null,
    stageName: null,
    jobId: null,
    type: 'webhook.receive',
    status: 'success',
    correlationId: null,
    attempt: 1,
    context: { event: 'Push Hook' },
    error: null,
    startedAt: '2026-01-02T07:04:05Z',
    finishedAt: '2026-01-02T07:04:06Z',
    durationMs: 950,
    rawBodySize: 512,
    rawBodyTruncated: false,
    outcome: 'accepted',
    webhook: { branch: 'main', commit: 'a1b2c3d4e5f6' },
    ...over,
  }
}

/** 指定触发分支的 Webhook 接收记录(用分支名区分各行)。 */
function wh(id: string, branch: string): HookSummary {
  return hook({ id, webhook: { branch, commit: 'a1b2c3d4e5f6' } })
}

/** 其余 Hook 类型的记录(仅在「全部类型」视图出现)。 */
function internalHook(over: Partial<HookSummary> = {}): HookSummary {
  return hook({
    type: 'run.chain', status: 'skipped', runId: 'run-9', context: { finalStatus: 'success' },
    outcome: 'no_enabled_targets', webhook: undefined, ...over,
  })
}

const HookCallDetailDrawerStub = {
  name: 'HookCallDetailDrawer',
  template: '<div class="drawer-stub" />',
  props: ['projectId', 'invocationId'],
  emits: ['close', 'navigate'],
}

function mountPanel(props: { projectId?: string; active?: boolean } = {}) {
  return mount(HookCallsPanel, {
    props: { projectId: 'p1', active: true, ...props },
    global: { stubs: { HookCallDetailDrawer: HookCallDetailDrawerStub } },
  })
}

let wrapper: VueWrapper | undefined

beforeEach(() => {
  vi.clearAllMocks()
  vi.mocked(listHooks).mockResolvedValue({ items: [hook()], nextBefore: null })
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = undefined
  document.body.replaceChildren()
  vi.useRealTimers()
  vi.restoreAllMocks()
})

function setVisibility(state: 'visible' | 'hidden'): void {
  Object.defineProperty(document, 'visibilityState', { configurable: true, value: state })
  document.dispatchEvent(new Event('visibilitychange'))
}

describe('HookCallsPanel — 加载门控(active × 页面可见)', () => {
  it('active=true 挂载即拉取第一页并渲染行', async () => {
    wrapper = mountPanel()
    expect(listHooks).toHaveBeenCalledWith('p1', { type: 'webhook.receive', status: undefined, runId: undefined, before: undefined, limit: 50 })
    await flushPromises()
    expect(wrapper.findAll('.hook-row')).toHaveLength(1)
    expect(wrapper.text()).toContain('Push Hook')
  })

  it('挂载时 active=false 不发包;active 变 true 后补拉', async () => {
    wrapper = mountPanel({ active: false })
    await flushPromises()
    expect(listHooks).not.toHaveBeenCalled()

    await wrapper.setProps({ active: true })
    await flushPromises()
    expect(listHooks).toHaveBeenCalledTimes(1)
    expect(wrapper.findAll('.hook-row')).toHaveLength(1)
  })

  it('页面隐藏时挂载不拉取;恢复可见后补拉', async () => {
    setVisibility('hidden')
    wrapper = mountPanel()
    await flushPromises()
    expect(listHooks).not.toHaveBeenCalled()

    setVisibility('visible')
    await flushPromises()
    expect(listHooks).toHaveBeenCalledTimes(1)
    setVisibility('visible')
  })

  it('卸载后不再发任何请求(代际失效)', async () => {
    wrapper = mountPanel()
    await flushPromises()
    const calls = vi.mocked(listHooks).mock.calls.length
    wrapper.unmount()
    wrapper = undefined
    await flushPromises()
    expect(vi.mocked(listHooks).mock.calls.length).toBe(calls)
  })
})

describe('HookCallsPanel — 轮询', () => {
  it('加载完成后启动 5s 轮询,只重取第一页;已加载的更早页保持稳定', async () => {
    vi.useFakeTimers()
    // 依次消费:首页 / 加载更多 / 之后所有轮询
    vi.mocked(listHooks)
      .mockResolvedValueOnce({ items: [wh('inv-1', 'br-first')], nextBefore: 'cur-1' })
      .mockResolvedValueOnce({ items: [wh('inv-0', 'br-older')], nextBefore: null })
      .mockResolvedValue({ items: [wh('inv-new', 'br-new')], nextBefore: 'cur-1' })

    wrapper = mountPanel()
    await flushPromises()

    // 加载更早一页(第 2 页)
    await wrapper.find('.load-more').trigger('click')
    await flushPromises()
    expect(wrapper.findAll('.hook-row')).toHaveLength(2)

    // 轮询:第一页替换为最新,第 2 页原位保留
    const callsBefore = vi.mocked(listHooks).mock.calls.length
    await vi.advanceTimersByTimeAsync(5000)
    await flushPromises()
    expect(vi.mocked(listHooks).mock.calls.length).toBe(callsBefore + 1)
    const rows = wrapper.findAll('.hook-row')
    expect(rows).toHaveLength(2)
    expect(rows[0]!.text()).toContain('br-new')
    expect(rows[1]!.text()).toContain('br-older')
    expect(vi.mocked(listHooks).mock.lastCall![1]).toMatchObject({ before: undefined, limit: 50 })
  })

  it('active=false 或页面隐藏后轮询停止;恢复后重新启动', async () => {
    vi.useFakeTimers()
    wrapper = mountPanel()
    await flushPromises()
    expect(listHooks).toHaveBeenCalledTimes(1)

    await wrapper.setProps({ active: false })
    await vi.advanceTimersByTimeAsync(20000)
    await flushPromises()
    expect(listHooks).toHaveBeenCalledTimes(1) // 无轮询发包

    await wrapper.setProps({ active: true })
    await vi.advanceTimersByTimeAsync(5000)
    await flushPromises()
    expect(listHooks).toHaveBeenCalledTimes(2)

    setVisibility('hidden')
    await vi.advanceTimersByTimeAsync(20000)
    await flushPromises()
    expect(listHooks).toHaveBeenCalledTimes(2)

    setVisibility('visible')
    await vi.advanceTimersByTimeAsync(5000)
    await flushPromises()
    expect(listHooks).toHaveBeenCalledTimes(3)
  })

  it('轮询失败静默保留旧数据并提示,下个周期重试', async () => {
    vi.useFakeTimers()
    wrapper = mountPanel()
    await flushPromises()
    expect(wrapper.find('.banner--warn').exists()).toBe(false)

    vi.mocked(listHooks).mockRejectedValueOnce(new Error('boom'))
    await vi.advanceTimersByTimeAsync(5000)
    await flushPromises()
    expect(wrapper.findAll('.hook-row')).toHaveLength(1) // 旧数据保留
    expect(wrapper.find('.banner--warn').exists()).toBe(true)

    vi.mocked(listHooks).mockResolvedValueOnce({ items: [wh('inv-2', 'br-recovered')], nextBefore: null })
    await vi.advanceTimersByTimeAsync(5000)
    await flushPromises()
    expect(wrapper.find('.banner--warn').exists()).toBe(false)
    expect(wrapper.text()).toContain('br-recovered')
  })
})

describe('HookCallsPanel — 筛选与刷新', () => {
  it('状态筛选变化立即带参重查并重置列表', async () => {
    wrapper = mountPanel()
    await flushPromises()
    await wrapper.find('select[aria-label="按状态筛选"]').setValue('failed')
    await flushPromises()
    expect(vi.mocked(listHooks).mock.lastCall![1]).toMatchObject({ status: 'failed', before: undefined })
  })

  it('运行 ID 筛选防抖后带参重查', async () => {
    vi.useFakeTimers()
    wrapper = mountPanel()
    await flushPromises()

    const input = wrapper.find('input.filter-input')
    await input.setValue('run-9')
    await vi.advanceTimersByTimeAsync(100)
    expect(listHooks).toHaveBeenCalledTimes(1) // 防抖窗口内不发包
    await vi.advanceTimersByTimeAsync(400)
    await flushPromises()
    expect(vi.mocked(listHooks).mock.lastCall![1]).toMatchObject({ runId: 'run-9' })
  })

  it('手动刷新按每页游标并行重取并保持分页', async () => {
    // 依次消费:首页(nextBefore='cur-1')/ 加载更多 / 刷新的页 0 / 刷新的页 1
    vi.mocked(listHooks)
      .mockResolvedValueOnce({ items: [wh('inv-1', 'br-1')], nextBefore: 'cur-1' })
      .mockResolvedValueOnce({ items: [wh('inv-0', 'br-0')], nextBefore: null })

    wrapper = mountPanel()
    await flushPromises()
    await wrapper.find('.load-more').trigger('click')
    await flushPromises()
    expect(wrapper.findAll('.hook-row')).toHaveLength(2)

    vi.mocked(listHooks)
      .mockResolvedValueOnce({ items: [wh('inv-1b', 'br-1b')], nextBefore: 'cur-2' })
      .mockResolvedValueOnce({ items: [wh('inv-0b', 'br-0b')], nextBefore: null })

    await wrapper.find('.refresh-btn').trigger('click')
    await flushPromises()
    const calls = vi.mocked(listHooks).mock.calls
    expect(calls[calls.length - 2]![1]).toMatchObject({ before: undefined })
    expect(calls[calls.length - 1]![1]).toMatchObject({ before: 'cur-1' })
    const rows = wrapper.findAll('.hook-row')
    expect(rows).toHaveLength(2)
    expect(rows[0]!.text()).toContain('br-1b')
    expect(rows[1]!.text()).toContain('br-0b')
  })

  it('加载更多进行中切换筛选 → 旧请求作废后按钮恢复可用', async () => {
    let resolveMore!: (v: { items: HookSummary[]; nextBefore: string | null }) => void
    let resolveFiltered!: (v: { items: HookSummary[]; nextBefore: string | null }) => void
    vi.mocked(listHooks)
      .mockResolvedValueOnce({ items: [hook({ id: 'inv-1' })], nextBefore: 'cur-1' })
      .mockImplementationOnce(() => new Promise((r) => { resolveMore = r }))
      .mockImplementationOnce(() => new Promise((r) => { resolveFiltered = r }))

    wrapper = mountPanel()
    await flushPromises()
    await wrapper.find('.load-more').trigger('click')
    await flushPromises()
    expect(wrapper.find('.load-more').attributes('disabled')).toBeDefined()

    await wrapper.find('select[aria-label="按状态筛选"]').setValue('failed')
    resolveFiltered({ items: [hook({ id: 'inv-f' })], nextBefore: 'cur-f' })
    await flushPromises()
    expect(wrapper.find('.load-more').attributes('disabled')).toBeUndefined()

    resolveMore({ items: [hook({ id: 'inv-old' })], nextBefore: null })
    await flushPromises()
    expect(wrapper.find('.load-more').attributes('disabled')).toBeUndefined()
    expect(wrapper.text()).not.toContain('inv-old')
  })
})

function headers(): string[] {
  return wrapper!.findAll('th').map((th) => th.text())
}

describe('HookCallsPanel — 默认视图:Webhook 接收记录', () => {
  it('标题为 Webhook 接收记录;列为 事件/分支 + 结果,不显示类型/阶段/耗时', async () => {
    wrapper = mountPanel()
    await flushPromises()
    expect(wrapper.find('.card-title').text()).toBe('Webhook 接收记录')
    expect(headers()).toEqual(['时间', '事件 / 分支', '状态', '结果', '运行', '请求体'])

    const row = wrapper.find('.hook-row')
    expect(row.text()).toContain('Push Hook')
    expect(row.text()).toContain('main · a1b2c3')
    expect(row.text()).toContain('已触发运行')
    expect(wrapper.find('.type-chip').exists()).toBe(false)
  })

  it('类型筛选:默认 Webhook 接收,可切「全部类型」或其余单一类型', async () => {
    wrapper = mountPanel()
    await flushPromises()

    const select = wrapper.find('select[aria-label="按类型筛选"]')
    expect((select.element as HTMLSelectElement).value).toBe('webhook.receive')
    expect(select.findAll('option').map((o) => o.attributes('value'))).toEqual([
      'webhook.receive', '', 'stage.post', 'stage.notify', 'run.terminal.dispatch', 'run.notify',
      'notification.delivery', 'run.pr_status', 'run.chain', 'run.diagnose', 'deploy.diagnose',
      'approval.gate', 'approval.notify', 'mesh.trigger', 'mesh.shared_build',
    ])

    await select.setValue('')
    await flushPromises()
    expect(vi.mocked(listHooks).mock.lastCall![1]).toMatchObject({ type: undefined })
    expect(wrapper.find('.card-title').text()).toBe('Hook 调用记录')
    expect(headers()).toEqual(['时间', '类型', '状态', '结果', '阶段 / 任务', '运行', '耗时', '请求体'])

    await select.setValue('run.notify')
    await flushPromises()
    expect(vi.mocked(listHooks).mock.lastCall![1]).toMatchObject({ type: 'run.notify' })
  })

  it('结果列:各处理结果显示对应说明,未知结果码原样显示', async () => {
    vi.mocked(listHooks).mockResolvedValue({
      items: [
        hook({ id: 'a' }),
        hook({ id: 'd', status: 'skipped', runId: null, outcome: 'duplicate' }),
        hook({ id: 'n', status: 'skipped', runId: null, outcome: 'no_branch_match', webhook: { branch: 'dev/x' } }),
        hook({ id: 'u', status: 'failed', runId: null, outcome: 'unauthorized', webhook: undefined, context: {} }),
        hook({ id: 'z', outcome: 'brand_new_code' }),
      ],
      nextBefore: null,
    })
    wrapper = mountPanel()
    await flushPromises()

    expect(wrapper.findAll('.cell-result').map((td) => td.text()))
      .toEqual(['已触发运行', '重复投递', '分支不匹配', '验签失败', 'brand_new_code'])
    // 结果文本限宽省略(诊断类 Hook 的 reason 是人读长句);这几条都放得下,不挂 title
    const resultTexts = wrapper.findAll('.cell-result-text')
    expect(resultTexts.map((s) => s.attributes('title')))
      .toEqual([undefined, undefined, undefined, undefined, undefined])
    // 被拒的请求没有事件/分支可显示:退为 —,也没有关联运行
    const rejected = wrapper.findAll('.hook-row')[3]!
    expect(rejected.find('.cell-stage').text()).toBe('—')
    expect(rejected.find('.run-link').exists()).toBe(false)
  })

  it('结果文本长到可能被限宽省略时才挂 title,完整值可悬停查看', async () => {
    const longReason = '构建阶段失败:npm install 连接注册表超时,请检查网络代理与镜像源配置后重试'
    vi.mocked(listHooks).mockResolvedValue({
      items: [
        internalHook({ id: 'diag-1', type: 'run.diagnose', status: 'success', outcome: longReason }),
        internalHook({ id: 'chain-1' }),
      ],
      nextBefore: null,
    })
    wrapper = mountPanel()
    await flushPromises()
    await wrapper.find('select[aria-label="按类型筛选"]').setValue('')
    await flushPromises()

    const texts = wrapper.findAll('.cell-result-text')
    expect(texts[0]!.text()).toBe(longReason)
    expect(texts[0]!.attributes('title')).toBe(longReason)
    // 拉丁字符较窄:no_enabled_targets 这类短结果码放得下,不挂 title
    expect(texts[1]!.attributes('title')).toBeUndefined()
  })

  it('「全部类型」视图:其余 Hook 的已跳过行显示原因码,Webhook 行仍显示结果', async () => {
    vi.mocked(listHooks).mockResolvedValue({
      items: [internalHook({ id: 'chain-1' }), hook({ id: 'wh-1' })],
      nextBefore: null,
    })
    wrapper = mountPanel()
    await flushPromises()
    await wrapper.find('select[aria-label="按类型筛选"]').setValue('')
    await flushPromises()

    const rows = wrapper.findAll('.hook-row')
    expect(rows[0]!.text()).toContain('下游链式触发')
    expect(rows[0]!.find('.cell-result').text()).toBe('no_enabled_targets')
    expect(rows[1]!.find('.cell-result').text()).toBe('已触发运行')
  })

  it('切换项目后类型筛选回到 Webhook 接收', async () => {
    wrapper = mountPanel()
    await flushPromises()
    await wrapper.find('select[aria-label="按类型筛选"]').setValue('')
    await flushPromises()
    expect(vi.mocked(listHooks).mock.lastCall![1]).toMatchObject({ type: undefined })

    await wrapper.setProps({ projectId: 'p2' })
    await flushPromises()
    expect(vi.mocked(listHooks).mock.lastCall)
      .toEqual(['p2', { type: 'webhook.receive', status: undefined, runId: undefined, before: undefined, limit: 50 }])
  })

  it('Webhook 视图的空态提示指向接收端点', async () => {
    vi.mocked(listHooks).mockResolvedValue({ items: [], nextBefore: null })
    wrapper = mountPanel()
    await flushPromises()
    expect(wrapper.find('.empty-hint').text()).toBe('代码平台向接收端点投递 Webhook 后,这里会出现记录。')
  })
})

describe('HookCallsPanel — 行交互', () => {
  it('行点击打开详情抽屉;切走 tab 收起抽屉', async () => {
    wrapper = mountPanel()
    await flushPromises()
    expect(wrapper.findComponent(HookCallDetailDrawerStub).exists()).toBe(false)

    await wrapper.find('.hook-row').trigger('click')
    const drawer = wrapper.findComponent(HookCallDetailDrawerStub)
    expect(drawer.exists()).toBe(true)
    expect(drawer.props('invocationId')).toBe('inv-1')

    await wrapper.setProps({ active: false })
    expect(wrapper.findComponent(HookCallDetailDrawerStub).exists()).toBe(false)
  })

  it('运行链接点击跳运行详情且不冒泡触发抽屉', async () => {
    wrapper = mountPanel()
    await flushPromises()
    await wrapper.find('.run-link').trigger('click')
    expect(routerPush).toHaveBeenCalledWith('/runs/run-1')
    expect(wrapper.findComponent(HookCallDetailDrawerStub).exists()).toBe(false)
  })

  it('截断请求体显示「已截断」标记与字节数', async () => {
    vi.mocked(listHooks).mockResolvedValue({ items: [hook({ rawBodyTruncated: true, rawBodySize: 2048 })], nextBefore: null })
    wrapper = mountPanel()
    await flushPromises()
    expect(wrapper.find('.trunc-chip').exists()).toBe(true)
    expect(wrapper.text()).toContain('2.0 KB')
  })
})
