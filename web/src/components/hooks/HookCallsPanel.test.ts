/**
 * HookCallsPanel 组件回归:
 *  ① 加载门控:仅 active(tab 激活)且页面可见时拉取/轮询;挂载即 inactive 不发包,
 *     active 变 true / 页面重新可见后补拉;切走 / 卸载 / 页面隐藏后轮询停止。
 *  ② 稳定游标翻页:加载更多用上一页 nextBefore 作 before、按页追加;轮询只替换第一页,
 *     已加载的更早页原位不动;手动刷新按各页游标并行重取。
 *  ③ 交互:筛选重查、行点击开详情抽屉(切走 tab 收起)、运行链接跳 /runs/{id}。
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

function hook(over: Partial<HookSummary> = {}): HookSummary {
  return {
    id: 'inv-1',
    parentId: null,
    runId: 'run-1',
    stageId: 'stg-1',
    stageName: '构建',
    jobId: 'job-1',
    type: 'webhook.receive',
    status: 'success',
    correlationId: 'corr-1',
    attempt: 1,
    context: { event: 'push' },
    error: null,
    startedAt: '2026-01-02T07:04:05Z',
    finishedAt: '2026-01-02T07:04:06Z',
    durationMs: 950,
    rawBodySize: 512,
    rawBodyTruncated: false,
    ...over,
  }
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
    expect(listHooks).toHaveBeenCalledWith('p1', { type: undefined, status: undefined, runId: undefined, before: undefined, limit: 50 })
    await flushPromises()
    expect(wrapper.findAll('.hook-row')).toHaveLength(1)
    expect(wrapper.text()).toContain('构建')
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
      .mockResolvedValueOnce({ items: [hook({ id: 'inv-1', stageName: '构建-first' })], nextBefore: 'cur-1' })
      .mockResolvedValueOnce({ items: [hook({ id: 'inv-0', stageName: '构建-older' })], nextBefore: null })
      .mockResolvedValue({ items: [hook({ id: 'inv-new', stageName: '构建-new' })], nextBefore: 'cur-1' })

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
    expect(rows[0].text()).toContain('构建-new')
    expect(rows[1].text()).toContain('构建-older')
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

    vi.mocked(listHooks).mockResolvedValueOnce({ items: [hook({ id: 'inv-2', stageName: '构建-recovered' })], nextBefore: null })
    await vi.advanceTimersByTimeAsync(5000)
    await flushPromises()
    expect(wrapper.find('.banner--warn').exists()).toBe(false)
    expect(wrapper.text()).toContain('构建-recovered')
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
      .mockResolvedValueOnce({ items: [hook({ id: 'inv-1', stageName: '构建-1' })], nextBefore: 'cur-1' })
      .mockResolvedValueOnce({ items: [hook({ id: 'inv-0', stageName: '构建-0' })], nextBefore: null })

    wrapper = mountPanel()
    await flushPromises()
    await wrapper.find('.load-more').trigger('click')
    await flushPromises()
    expect(wrapper.findAll('.hook-row')).toHaveLength(2)

    vi.mocked(listHooks)
      .mockResolvedValueOnce({ items: [hook({ id: 'inv-1b', stageName: '构建-1b' })], nextBefore: 'cur-2' })
      .mockResolvedValueOnce({ items: [hook({ id: 'inv-0b', stageName: '构建-0b' })], nextBefore: null })

    await wrapper.find('.refresh-btn').trigger('click')
    await flushPromises()
    const calls = vi.mocked(listHooks).mock.calls
    expect(calls[calls.length - 2]![1]).toMatchObject({ before: undefined })
    expect(calls[calls.length - 1]![1]).toMatchObject({ before: 'cur-1' })
    const rows = wrapper.findAll('.hook-row')
    expect(rows).toHaveLength(2)
    expect(rows[0].text()).toContain('构建-1b')
    expect(rows[1].text()).toContain('构建-0b')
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
