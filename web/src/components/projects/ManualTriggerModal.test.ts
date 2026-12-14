/**
 * ManualTriggerModal 回归:项目卡片「运行」与流水线编辑器「保存并运行」共用的触发弹窗。
 * 覆盖:git / 被推送源两种表单、提交入参裁剪、triggered / close 事件、失败横幅、
 * 类型化参数校验、前提说明条、改动后关闭需先确认。
 * 弹窗 Teleport 到 body → 按既有约定 attachTo document 后在 document 上断言;API 层 vi.mock。
 */
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { nextTick } from 'vue'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'

import type { Project } from '../../api/projects'
import type { ParamDef } from '../../api/parameters'
import type { PushedRevision } from '../../api/mesh'
import type { RunDetail } from '../../api/runs'
import { HttpError } from '../../api/http'
import ManualTriggerModal from './ManualTriggerModal.vue'
import RunParamsEditor from '../RunParamsEditor.vue'
import TypedRunParams from '../TypedRunParams.vue'
import ConfirmDialog from '../ui/ConfirmDialog.vue'

// ─── API mocks ───────────────────────────────────────────────────────────────

const triggerManualMock = vi.fn()
const listRefsMock = vi.fn()
const listCommitsMock = vi.fn()
const listPushedRevisionsMock = vi.fn()
const getParametersMock = vi.fn()

vi.mock('../../api/runs', () => ({
  triggerManual: (...args: unknown[]) => triggerManualMock(...args),
}))
vi.mock('../../api/refs', () => ({
  listRefs: (...args: unknown[]) => listRefsMock(...args),
  listCommits: (...args: unknown[]) => listCommitsMock(...args),
}))
vi.mock('../../api/mesh', () => ({
  listPushedRevisions: (...args: unknown[]) => listPushedRevisionsMock(...args),
}))
// validateParamValues 用真实实现:提交前校验正是本测试要守的行为。
vi.mock('../../api/parameters', async (importOriginal) => {
  const actual = await importOriginal<typeof import('../../api/parameters')>()
  return { ...actual, getParameters: (...args: unknown[]) => getParametersMock(...args) }
})

// ─── Fixtures ────────────────────────────────────────────────────────────────

function project(over: Partial<Project> = {}): Project {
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
    ...over,
  }
}

/** 弹窗只把 run 原样交给父级;其余字段与本测试无关,用最小对象。 */
function run(id: string): RunDetail {
  return { id, projectId: 'p-1', status: 'queued' } as RunDetail
}

/** 被推送源项目:对端首次推送时自动创建,无仓库、无默认分支(后端 CreatePushed)。 */
function pushedProject(): Project {
  return project({ sourceType: 'pushed', repoUrl: '', defaultBranch: '' })
}

const REVISIONS: PushedRevision[] = [
  { id: 'r-1', label: 'v1.0.0', items: ['web', 'api'], originNode: 'n-1', createdAt: '2026-01-01T00:00:00Z' },
  { id: 'r-2', label: 'v1.1.0', items: ['web'], originNode: 'n-1', createdAt: '2026-01-02T00:00:00Z' },
]

const ENV: ParamDef = { key: 'ENV', label: '环境', type: 'choice', default: '', options: ['staging', 'prod'], required: true }

// ─── Mount helpers ───────────────────────────────────────────────────────────

let wrapper: VueWrapper | undefined
let confirmWrapper: VueWrapper | undefined

afterEach(() => {
  wrapper?.unmount()
  confirmWrapper?.unmount()
  wrapper = undefined
  confirmWrapper = undefined
  document.body.replaceChildren()
})

beforeEach(() => {
  vi.clearAllMocks()
  listRefsMock.mockResolvedValue({ branches: [], tags: [] })
  listCommitsMock.mockResolvedValue([])
  listPushedRevisionsMock.mockResolvedValue({ items: REVISIONS })
  getParametersMock.mockResolvedValue([])
  triggerManualMock.mockResolvedValue(run('run-1'))
})

async function open(p: Project = project(), note?: string) {
  wrapper = mount(ManualTriggerModal, {
    attachTo: document.body,
    props: note === undefined ? { project: p } : { project: p, note },
  })
  await flushPromises()
  return document.body.querySelector('.modal-scrim') as HTMLElement
}

/** 驱动 v-model:文本走 input,下拉走 change。 */
function setValue(el: HTMLInputElement | HTMLSelectElement, value: string): void {
  el.value = value
  el.dispatchEvent(new Event(el.tagName === 'SELECT' ? 'change' : 'input', { bubbles: true }))
}

function submit(dialog: HTMLElement): void {
  dialog.querySelector('form')!.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
}

function alertText(dialog: HTMLElement): string {
  return dialog.querySelector('[role="alert"]')?.textContent?.trim() ?? ''
}

function itemNames(dialog: HTMLElement): Array<string | undefined> {
  return [...dialog.querySelectorAll('.pushed-item')].map((el) => el.textContent?.trim())
}

// ─── git 项目 ────────────────────────────────────────────────────────────────

describe('ManualTriggerModal — git 项目', () => {
  it('默认分支预填;提交 → triggerManual 只带已填项,并 emit triggered', async () => {
    listRefsMock.mockResolvedValue({
      branches: [{ name: 'main', commit: 'a1' }, { name: 'dev', commit: 'b2' }],
      tags: [{ name: 'v1.0.0', commit: 'c3' }],
    })
    const dialog = await open()

    expect((dialog.querySelector('#trigger-branch') as HTMLInputElement).value).toBe('main')
    // 分支 / tag 建议来自代码管理区(datalist);commit 建议按当前分支拉取
    expect(dialog.querySelector('#trigger-branch-options')!.children).toHaveLength(3)
    expect(listCommitsMock).toHaveBeenCalledWith('p-1', 'main', 30)
    // 无类型化参数定义 → 自由 KV
    expect(wrapper!.findComponent(RunParamsEditor).exists()).toBe(true)

    submit(dialog)
    await flushPromises()

    expect(triggerManualMock).toHaveBeenCalledTimes(1)
    expect(triggerManualMock).toHaveBeenCalledWith('p-1', { branch: 'main' })
    expect(wrapper!.emitted('triggered')).toEqual([[run('run-1')]])
    expect(wrapper!.emitted('close')).toBeUndefined()
  })

  it('分支留空不传(后端取项目默认分支);commit 去空白后随包', async () => {
    const dialog = await open()
    setValue(dialog.querySelector('#trigger-branch') as HTMLInputElement, '  ')
    setValue(dialog.querySelector('#trigger-commit') as HTMLInputElement, ' a3f1c2d ')
    await nextTick()
    submit(dialog)
    await flushPromises()

    expect(triggerManualMock).toHaveBeenCalledWith('p-1', { commit: 'a3f1c2d' })
  })

  it('触发失败 → 错误横幅(服务端原因),不 emit triggered,且可改了再试', async () => {
    triggerManualMock.mockRejectedValue(
      new HttpError(422, { code: 'invalid_parameter', message: '参数 ENV 不在可选项中' }, 'Unprocessable Entity'),
    )
    const dialog = await open()
    submit(dialog)
    await flushPromises()

    expect(alertText(dialog)).toContain('参数 ENV 不在可选项中')
    expect(wrapper!.emitted('triggered')).toBeUndefined()
    expect((dialog.querySelector('.btn-run') as HTMLButtonElement).disabled).toBe(false)
  })
})

// ─── 被推送源项目 ────────────────────────────────────────────────────────────

describe('ManualTriggerModal — 被推送源项目', () => {
  it('不出分支 / commit(也不拉 refs),改为修订 + 条目;未选修订 = 最新修订的条目', async () => {
    const dialog = await open(pushedProject())

    expect(dialog.querySelector('#trigger-branch')).toBeNull()
    expect(dialog.querySelector('#trigger-commit')).toBeNull()
    expect(listRefsMock).not.toHaveBeenCalled()
    expect((dialog.querySelector('#trigger-revision') as HTMLSelectElement).value).toBe('')
    expect(itemNames(dialog)).toEqual(['web', 'api'])
  })

  it('选修订并勾选条目 → revision / items 随包(条目候选随修订切换)', async () => {
    const dialog = await open(pushedProject())
    setValue(dialog.querySelector('#trigger-revision') as HTMLSelectElement, 'v1.1.0')
    await nextTick()
    expect(itemNames(dialog)).toEqual(['web'])

    ;(dialog.querySelector('.pushed-item input') as HTMLInputElement).click()
    await nextTick()
    submit(dialog)
    await flushPromises()

    expect(triggerManualMock).toHaveBeenCalledWith('p-1', { revision: 'v1.1.0', items: ['web'] })
  })

  it('修订 / 条目都不选 → 不带 revision / items(最新修订 + 全部条目)', async () => {
    const dialog = await open(pushedProject())
    submit(dialog)
    await flushPromises()

    expect(triggerManualMock).toHaveBeenCalledWith('p-1', {})
  })
})

// ─── 类型化参数 ──────────────────────────────────────────────────────────────

describe('ManualTriggerModal — 类型化参数', () => {
  it('有定义 → 渲染类型化控件;必填缺失 → 横幅、不发请求', async () => {
    getParametersMock.mockResolvedValue([ENV])
    const dialog = await open()
    expect(wrapper!.findComponent(TypedRunParams).exists()).toBe(true)
    expect(wrapper!.findComponent(RunParamsEditor).exists()).toBe(false)

    submit(dialog)
    await flushPromises()

    expect(triggerManualMock).not.toHaveBeenCalled()
    expect(alertText(dialog)).toContain('环境')
  })

  it('补齐必填项 → params 随包', async () => {
    getParametersMock.mockResolvedValue([ENV])
    const dialog = await open()
    setValue(dialog.querySelector('#tp-ENV') as HTMLSelectElement, 'prod')
    await nextTick()
    submit(dialog)
    await flushPromises()

    expect(triggerManualMock).toHaveBeenCalledWith('p-1', { branch: 'main', params: { ENV: 'prod' } })
  })
})

// ─── 说明条与关闭 ────────────────────────────────────────────────────────────

describe('ManualTriggerModal — 说明条与关闭', () => {
  it('note:渲染为前提说明条;未传不渲染', async () => {
    const withNote = await open(project(), '已开启「流水线即代码」:本次运行读仓库文件。')
    expect(withNote.querySelector('.banner--info')?.textContent).toContain('流水线即代码')

    wrapper!.unmount()
    wrapper = undefined
    document.body.replaceChildren()
    const without = await open()
    expect(without.querySelector('.banner--info')).toBeNull()
  })

  it('未改动直接关闭:emit close,不创建运行', async () => {
    const dialog = await open()
    ;(dialog.querySelector('.btn-secondary') as HTMLButtonElement).click()
    await flushPromises()

    expect(wrapper!.emitted('close')).toHaveLength(1)
    expect(triggerManualMock).not.toHaveBeenCalled()
  })

  it('改过分支后关闭:先确认丢弃,未确认前不 emit close', async () => {
    confirmWrapper = mount(ConfirmDialog, { attachTo: document.body })
    const dialog = await open()
    setValue(dialog.querySelector('#trigger-branch') as HTMLInputElement, 'release')
    await nextTick()
    ;(dialog.querySelector('.btn-secondary') as HTMLButtonElement).click()
    await flushPromises()

    expect(document.body.querySelector('.cfm-dialog')).not.toBeNull()
    expect(wrapper!.emitted('close')).toBeUndefined()

    ;(document.body.querySelector('.cfm-dialog__confirm') as HTMLButtonElement).click()
    await flushPromises()

    expect(wrapper!.emitted('close')).toHaveLength(1)
  })
})
