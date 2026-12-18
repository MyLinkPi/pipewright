/**
 * HookCallDetailDrawer 组件回归:
 *  ① 详情加载与区块渲染:基本信息 / 错误 / context-request-response 的 pretty JSON /
 *     脱敏请求头 / 原始体(text 优先,二进制走 Base64 + 编码标注)/ truncated 标记。
 *  ② 子调用与父调用导航经 navigate 事件交由父面板;invocationId 变化重新拉取。
 *  ③ 复制:Clipboard API 成功时写入剪贴板并即时反馈;不可用且降级失败时回退
 *     CopyTextDialog 手动复制。Escape 关闭。
 */
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { mount, flushPromises, type VueWrapper } from '@vue/test-utils'

import { getHook } from '../../api/hooks'
import type { HookDetail, HookSummary } from '../../api/hooks'

vi.mock('../../api/hooks', () => ({ getHook: vi.fn() }))

const routerPush = vi.fn()
vi.mock('vue-router', () => ({
  useRouter: () => ({ push: (...args: unknown[]) => routerPush(...args) }),
}))

import HookCallDetailDrawer from './HookCallDetailDrawer.vue'
import CopyTextDialog from '../ops/CopyTextDialog.vue'

// ─── Fixtures ────────────────────────────────────────────────────────────────

function child(over: Partial<HookSummary> = {}): HookSummary {
  return {
    id: 'inv-child-1',
    parentId: 'inv-1',
    runId: null,
    stageId: null,
    stageName: null,
    jobId: null,
    type: 'stage.notify',
    status: 'failed',
    correlationId: 'corr-1',
    attempt: 1,
    context: {},
    error: 'boom',
    startedAt: '2026-01-02T07:04:06Z',
    finishedAt: null,
    durationMs: null,
    rawBodySize: 0,
    rawBodyTruncated: false,
    ...over,
  }
}

function detail(over: Partial<HookDetail> = {}): HookDetail {
  return {
    id: 'inv-1',
    parentId: null,
    runId: 'run-1',
    stageId: 'stg-1',
    stageName: '构建',
    jobId: 'job-1',
    type: 'webhook.receive',
    status: 'failed',
    correlationId: 'corr-1',
    attempt: 2,
    context: { event: 'push', branch: 'main' },
    error: 'signature mismatch',
    startedAt: '2026-01-02T07:04:05Z',
    finishedAt: '2026-01-02T07:04:06Z',
    durationMs: 950,
    rawBodySize: 26,
    rawBodyTruncated: false,
    request: { method: 'POST', headers: { 'X-GitHub-Signature': 'sha256=***masked***', 'Content-Type': 'application/json' } },
    response: { status: 500 },
    rawBodyText: '{"event":"push"}',
    rawBodyEncoding: 'utf-8',
    ...over,
  }
}

function mountDrawer(props: { projectId?: string; invocationId?: string } = {}) {
  return mount(HookCallDetailDrawer, {
    props: { projectId: 'p1', invocationId: 'inv-1', ...props },
    attachTo: document.body,
  })
}

let wrapper: VueWrapper | undefined

beforeEach(() => {
  vi.clearAllMocks()
  vi.mocked(getHook).mockResolvedValue({ item: detail(), children: [child()] })
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = undefined
  document.body.replaceChildren()
  vi.restoreAllMocks()
})

describe('HookCallDetailDrawer — 渲染', () => {
  it('加载后渲染基本信息与子调用列表', async () => {
    wrapper = mountDrawer()
    await flushPromises()
    expect(getHook).toHaveBeenCalledWith('p1', 'inv-1')
    expect(wrapper.text()).toContain('inv-1')
    expect(wrapper.text()).toContain('构建')
    expect(wrapper.text()).toContain('signature mismatch')
    expect(wrapper.text()).toContain('子调用(1)')
    expect(wrapper.findAll('.child-row')).toHaveLength(1)
  })

  it('context/request/response 以 pretty JSON 展示', async () => {
    wrapper = mountDrawer()
    await flushPromises()
    const pres = wrapper.findAll('pre.code-pre').map((p) => p.text())
    expect(pres.join('\n')).toContain('"event": "push"')
    expect(pres.join('\n')).toContain('"method": "POST"')
    expect(pres.join('\n')).toContain('"status": 500')
  })

  it('请求头逐条展示(后端已脱敏的值原样呈现)', async () => {
    wrapper = mountDrawer()
    await flushPromises()
    const rows = wrapper.findAll('.header-row')
    expect(rows).toHaveLength(2)
    expect(rows[0].text()).toContain('X-GitHub-Signature')
    expect(rows[0].text()).toContain('sha256=***masked***')
    expect(wrapper.text()).toContain('已脱敏')
  })

  it('rawBodyText 优先展示为文本', async () => {
    wrapper = mountDrawer()
    await flushPromises()
    expect(wrapper.text()).toContain('{"event":"push"}')
  })

  it('仅 Base64 时展示 Base64 并标注编码', async () => {
    vi.mocked(getHook).mockResolvedValue({
      item: detail({ rawBodyText: undefined, rawBodyBase64: 'eyJuYW1lIjoiY2k=', rawBodyEncoding: 'binary', rawBodyTruncated: true }),
      children: [],
    })
    wrapper = mountDrawer()
    await flushPromises()
    const pres = wrapper.findAll('pre.code-pre').map((p) => p.text())
    expect(pres.join('\n')).toContain('eyJuYW1lIjoiY2k=')
    expect(wrapper.text()).toContain('binary')
    expect(wrapper.text()).toContain('已截断')
  })

  it('无请求体时不渲染原始体区块', async () => {
    vi.mocked(getHook).mockResolvedValue({
      item: detail({ rawBodyText: undefined, rawBodyBase64: undefined }),
      children: [],
    })
    wrapper = mountDrawer()
    await flushPromises()
    const pres = wrapper.findAll('pre.code-pre')
    // 只剩 error + context/request/response 四段,无原始体
    expect(pres).toHaveLength(4)
    expect(wrapper.text()).not.toContain('原始请求体')
  })

  it('加载失败展示错误与重试', async () => {
    vi.mocked(getHook).mockRejectedValue(new Error('boom'))
    wrapper = mountDrawer()
    await flushPromises()
    expect(wrapper.find('.drawer__hint--err').exists()).toBe(true)
  })
})

describe('HookCallDetailDrawer — 导航与关闭', () => {
  it('子调用点击 emit navigate(子 id);父调用链接 emit navigate(父 id)', async () => {
    wrapper = mountDrawer()
    await flushPromises()
    await wrapper.find('.child-row').trigger('click')
    expect(wrapper.emitted('navigate')).toEqual([['inv-child-1']])

    vi.mocked(getHook).mockResolvedValue({ item: detail({ parentId: 'inv-parent' }), children: [] })
    await wrapper.setProps({ invocationId: 'inv-child-1' })
    await flushPromises()
    expect(getHook).toHaveBeenLastCalledWith('p1', 'inv-child-1')
    const parentLink = wrapper.findAll('.meta-grid .link').find((b) => b.text().includes('查看父调用'))!
    await parentLink.trigger('click')
    expect(wrapper.emitted('navigate')).toEqual([['inv-child-1'], ['inv-parent']])
  })

  it('关联运行链接跳运行详情页', async () => {
    wrapper = mountDrawer()
    await flushPromises()
    const runBtn = wrapper.findAll('.meta-grid .link').find((b) => b.text() === 'run-1')!
    await runBtn.trigger('click')
    expect(routerPush).toHaveBeenCalledWith('/runs/run-1')
  })

  it('关闭按钮与 Escape 均触发 close', async () => {
    wrapper = mountDrawer()
    await flushPromises()
    await wrapper.find('.drawer__close').trigger('click')
    expect(wrapper.emitted('close')).toHaveLength(1)
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }))
    expect(wrapper.emitted('close')).toHaveLength(2)
  })
})

describe('HookCallDetailDrawer — 复制', () => {
  const exec = vi.fn()
  beforeEach(() => {
    exec.mockReset().mockReturnValue(false)
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: undefined })
    Object.defineProperty(document, 'execCommand', { configurable: true, value: exec })
  })

  it('Clipboard API 可用时写入 pretty JSON 并即时反馈', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
    wrapper = mountDrawer()
    await flushPromises()
    const ctxBtn = wrapper.findAll('.sec__head .copy-mini')[0]
    await ctxBtn.trigger('click')
    await flushPromises()
    expect(writeText).toHaveBeenCalledWith('{\n  "event": "push",\n  "branch": "main"\n}')
    expect(ctxBtn.text()).toContain('已复制')
  })

  it('剪贴板不可用且降级失败时回退手动复制对话框', async () => {
    wrapper = mountDrawer()
    await flushPromises()
    const ctxBtn = wrapper.findAll('.sec__head .copy-mini')[0]
    await ctxBtn.trigger('click')
    await flushPromises()
    const dialog = wrapper.findComponent(CopyTextDialog)
    expect(dialog.exists()).toBe(true)
    expect(dialog.props('text')).toContain('"event": "push"')
  })

  it('原始体复制发送原始文本(Base64 时为 Base64 串)', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: { writeText } })
    wrapper = mountDrawer()
    await flushPromises()
    const rawBtn = wrapper.findAll('.sec__head .copy-mini').find((b) => b.text().includes('复制请求体'))!
    await rawBtn.trigger('click')
    await flushPromises()
    expect(writeText).toHaveBeenCalledWith('{"event":"push"}')
  })
})
