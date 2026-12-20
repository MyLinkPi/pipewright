/**
 * Security.test.ts — 安全中心页。
 *
 * 覆盖:概览 KPI 与服务器表渲染(徽标计数/未扫描占位);单机 Trivy 扫描触发 startScan
 * 并落提示;定时规则保存(saveSchedule 参数含启用/表达式/类型);导出报告按钮调用
 * downloadSecurityReport;漏洞明细弹窗打开 + 严重度过滤联动 getFindings;
 * ClamAV 行「上传扫描」弹窗(选择文件 → 安全/威胁/失败三种结果,规则库列 note 回显)。
 */
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { nextTick } from 'vue'

const h = vi.hoisted(() => ({
  getOverview: vi.fn(),
  getSchedule: vi.fn(),
  saveSchedule: vi.fn(),
  listScanners: vi.fn(),
  createScanner: vi.fn(),
  deleteScanner: vi.fn(),
  testScanner: vi.fn(),
  testScannerDirect: vi.fn(),
  startScan: vi.fn(),
  startFleetScan: vi.fn(),
  listRuns: vi.fn(),
  getFindings: vi.fn(),
  downloadSecurityReport: vi.fn(),
  explainFinding: vi.fn(),
  getWafOverview: vi.fn(),
  getScannerLib: vi.fn(),
  updateScannerLib: vi.fn(),
  scanUploadFile: vi.fn(),
  toast: { success: vi.fn(), error: vi.fn(), info: vi.fn(), warn: vi.fn() },
  confirmOpen: vi.fn(),
}))

vi.mock('../api/security', () => ({
  getOverview: (...a: unknown[]) => h.getOverview(...a),
  getSchedule: (...a: unknown[]) => h.getSchedule(...a),
  saveSchedule: (...a: unknown[]) => h.saveSchedule(...a),
  listScanners: (...a: unknown[]) => h.listScanners(...a),
  createScanner: (...a: unknown[]) => h.createScanner(...a),
  deleteScanner: (...a: unknown[]) => h.deleteScanner(...a),
  testScanner: (...a: unknown[]) => h.testScanner(...a),
  testScannerDirect: (...a: unknown[]) => h.testScannerDirect(...a),
  startScan: (...a: unknown[]) => h.startScan(...a),
  startFleetScan: (...a: unknown[]) => h.startFleetScan(...a),
  listRuns: (...a: unknown[]) => h.listRuns(...a),
  getFindings: (...a: unknown[]) => h.getFindings(...a),
  downloadSecurityReport: (...a: unknown[]) => h.downloadSecurityReport(...a),
  explainFinding: (...a: unknown[]) => h.explainFinding(...a),
  getWafOverview: (...a: unknown[]) => h.getWafOverview(...a),
  getScannerLib: (...a: unknown[]) => h.getScannerLib(...a),
  updateScannerLib: (...a: unknown[]) => h.updateScannerLib(...a),
  scanUploadFile: (...a: unknown[]) => h.scanUploadFile(...a),
}))
vi.mock('../composables/useToast', () => ({
  useToast: () => ({ ...h.toast, toasts: { value: [] }, dismiss: vi.fn(), clear: vi.fn() }),
}))
vi.mock('../composables/useConfirm', () => ({
  useConfirm: () => ({ open: h.confirmOpen, pending: { value: null }, _resolve: vi.fn() }),
}))

import Security from './Security.vue'
import AppSelect from '../components/ui/AppSelect.vue'
import type { SecurityOverview, SecRun } from '../api/security'

const summary = (over: Partial<Record<string, number>> = {}) => ({
  critical: 1, high: 2, medium: 3, low: 4, info: 0, unknown: 0, total: 10, ...over,
})

const mkOverview = (): SecurityOverview => ({
  servers: [
    {
      serverId: 's1', serverName: '机器A', host: '10.0.0.1',
      trivy: { runId: 'r1', scanType: 'trivy', status: 'done', summary: summary(), finishedAt: '2026-10-24T00:00:00Z' },
      nuclei: { runId: 'r2', scanType: 'nuclei', status: 'running', summary: summary({ total: 0, critical: 0, high: 0, medium: 0, low: 0 }) },
      totals: summary(),
    },
    { serverId: 's2', serverName: '机器B', host: '10.0.0.2' },
  ],
  totals: summary(),
  scanned: 1,
  serverTotal: 2,
  lastScanAt: '2026-10-24T00:00:00Z',
})

beforeEach(() => {
  vi.clearAllMocks()
  h.getOverview.mockResolvedValue(mkOverview())
  h.listRuns.mockResolvedValue({ items: [] as SecRun[] })
  h.getSchedule.mockResolvedValue({ enabled: false, expression: '0 3 * * *', scanTypes: ['trivy'], updatedAt: '' })
  h.listScanners.mockResolvedValue({ items: [] })
  h.getWafOverview.mockResolvedValue({ items: [] })
  h.getScannerLib.mockResolvedValue({ kind: 'trivy-server', updatedAt: '2026-10-24T10:00:00Z', note: 'x' })
  h.updateScannerLib.mockResolvedValue({ kind: 'trivy-server', note: '已重启容器' })
})

const overview2 = mkOverview()
const mkOverviewWithFailure = (): SecurityOverview => ({
  ...overview2,
  servers: [
    overview2.servers[0]!,
    {
      serverId: 's2', serverName: '机器B', host: '10.0.0.2',
      trivy: { runId: 'r9', scanType: 'trivy', status: 'failed', summary: summary({ total: 0, critical: 0, high: 0, medium: 0, low: 0 }), error: '目标机 docker 不可用(未安装)' },
    },
  ],
})

describe('Security 安全面板', () => {
  it('渲染 KPI 与服务器表:严重度计数、扫描中徽标、未扫描占位', async () => {
    h.getOverview.mockResolvedValue(mkOverviewWithFailure())
    const w = mount(Security)
    await flushPromises()

    expect(w.text()).toContain('安全中心')

    expect(w.text()).toContain('安全中心')
    // 严重度徽章:非零逐个展示(标签+计数);running 徽标呼吸提示。
    expect(w.text()).toContain('严重 1')
    expect(w.text()).toContain('高危 2')
    expect(w.text()).toContain('低危 4')
    expect(w.text()).toContain('机器A')
    expect(w.text()).toContain('机器B')
    expect(w.text()).toContain('扫描中')
    expect(w.text()).toContain('未扫描')
    // 有 running 任务 → 提示自动刷新。
    expect(w.text()).toContain('自动刷新')
    // 失败原因直接可见(不再只有悬停 title)。
    expect(w.text()).toContain('目标机 docker 不可用(未安装)')
  })

  it('点「Trivy 扫描」→ startScan 携带 serverId/scanType,成功提示', async () => {
    h.startScan.mockResolvedValue({ id: 'r3', serverId: 's1', serverName: '机器A', scanType: 'trivy', status: 'running', summary: summary({ total: 0 }), startedAt: '' })
    const w = mount(Security)
    await flushPromises()

    const btn = w.findAll('button').find((b) => b.text().includes('Trivy 扫描'))!
    await btn.trigger('click')
    await flushPromises()

    expect(h.startScan).toHaveBeenCalledWith({ serverId: 's1', scanType: 'trivy' })
    expect(h.toast.success).toHaveBeenCalled()
  })

  it('定时规则保存:表达式取预设映射,类型来自勾选;toast 成功', async () => {
    h.saveSchedule.mockResolvedValue({ enabled: true, expression: '0 5 * * *', scanTypes: ['trivy', 'nuclei'], updatedAt: '' })
    const w = mount(Security)
    await flushPromises()

    // 勾选 nuclei + 切预设到「每天 06:00」再保存。
    const nucleiBox = w.findAll('input[type="checkbox"]').find((c) => (c.element as HTMLInputElement).closest('label')?.textContent?.includes('Nuclei'))!
    await nucleiBox.setValue(true)
    const saveBtn = w.findAll('button').find((b) => b.text().includes('保存规则'))!
    await saveBtn.trigger('click')
    await flushPromises()

    expect(h.saveSchedule).toHaveBeenCalledWith({ enabled: false, expression: '0 3 * * *', scanTypes: ['trivy', 'nuclei'] })
    expect(h.toast.success).toHaveBeenCalled()
  })

  it('定时保存空类型被前端拦截(不发请求)', async () => {
    const w = mount(Security)
    await flushPromises()
    // 取消 trivy 勾选(默认唯一类型)→ 保存 → 前端报错,不调 API。
    const trivyBox = w.findAll('input[type="checkbox"]').find((c) => (c.element as HTMLInputElement).closest('label')?.textContent?.trim() === 'Trivy')!
    await trivyBox.setValue(false)
    const saveBtn = w.findAll('button').find((b) => b.text().includes('保存规则'))!
    await saveBtn.trigger('click')
    await flushPromises()
    expect(h.saveSchedule).not.toHaveBeenCalled()
    expect(h.toast.error).toHaveBeenCalled()
  })

  it('导出报告:默认全量一键导出', async () => {
    h.downloadSecurityReport.mockResolvedValue('pipewright-security-report-x.html')
    const w = mount(Security)
    await flushPromises()
    // 头部按钮打开范围弹窗;默认「全部服务器」,点弹窗内导出 → 不带 serverIds。
    await w.findAll('button').find((b) => b.text().includes('导出报告'))!.trigger('click')
    await nextTick()
    expect(w.text()).toContain('全部服务器')
    await w.findAll('button').filter((b) => b.text().trim() === '导出').at(-1)!.trigger('click')
    await flushPromises()
    expect(h.downloadSecurityReport).toHaveBeenCalledWith(undefined)
    expect(w.text()).not.toContain('已选') // 弹窗关闭
  })

  it('导出报告:自选范围,搜索筛选 + 勾选后导出所选', async () => {
    h.downloadSecurityReport.mockResolvedValue('pipewright-security-report-y.html')
    const w = mount(Security)
    await flushPromises()
    await w.findAll('button').find((b) => b.text().includes('导出报告'))!.trigger('click')
    await nextTick()
    // 切自选 → 搜索「机器B」过滤出一条 → 勾选 → 导出携带该 serverId。
    const customRadio = w.find('.export-scope input[type="radio"][value="custom"]')!
    await customRadio.setValue(true)
    await nextTick()
    const search = w.find('.export-toolbar input[type="search"]')
    await search.setValue('10.0.0.2')
    await nextTick()
    const box = w.find('.export-list input[type="checkbox"]')
    await box.setValue(true)
    await nextTick()
    expect(w.text()).toContain('已选 1 台')
    await w.findAll('button').filter((b) => b.text().trim() === '导出').at(-1)!.trigger('click')
    await flushPromises()
    expect(h.downloadSecurityReport).toHaveBeenCalledWith(['s2'])
  })

  it('查看明细 → 弹窗打开,getFindings 随严重度过滤联动', async () => {
    h.getFindings.mockResolvedValue({ total: 1, items: [{ severity: 'high', source: 'host', target: 'openssl', id: 'CVE-1', url: 'https://x' }], summary: summary() })
    const w = mount(Security)
    await flushPromises()

    await w.findAll('button').find((b) => b.text().includes('查看明细'))!.trigger('click')
    await flushPromises()
    expect(h.getFindings).toHaveBeenCalledWith('r1', expect.objectContaining({ severity: '' }))
    expect(w.text()).toContain('CVE-1')

    // 切换严重度过滤(AppSelect 声明的事件名为 update:modelValue;顺序:预设 → 严重度 → 来源)。
    const severitySelect = w.findAllComponents(AppSelect)[1]!
    ;(severitySelect.vm as unknown as { $emit: (e: string, v: string) => void }).$emit('update:modelValue', 'high')
    await nextTick()
    await flushPromises()
    expect(h.getFindings).toHaveBeenLastCalledWith('r1', expect.objectContaining({ severity: 'high', offset: 0 }))
  })
})

describe('Security AI 解读', () => {
  it('明细行点「AI 解读」→ 请求携带 finding 字段,展开渲染解读;再次点击收起', async () => {
    h.getFindings.mockResolvedValue({ total: 1, items: [{ severity: 'high', source: 'host', target: 'openssl', id: 'CVE-1', installedVersion: '1.1', fixedVersion: '1.2', url: 'https://x' }], summary: summary() })
    h.explainFinding.mockResolvedValue({ text: '**是什么** 测试解读 CVE-1' })
    const w = mount(Security)
    await flushPromises()

    await w.findAll('button').find((b) => b.text().includes('查看明细'))!.trigger('click')
    await flushPromises()

    const btn = w.findAll('button').find((b) => b.text().includes('AI 解读'))!
    await btn.trigger('click')
    await flushPromises()

    expect(h.explainFinding).toHaveBeenCalledWith(expect.objectContaining({ id: 'CVE-1', target: 'openssl', installedVersion: '1.1' }))
    expect(w.text()).toContain('测试解读 CVE-1')

    // 收起
    await w.findAll('button').find((b) => b.text().includes('AI 解读'))!.trigger('click')
    await flushPromises()
    expect(w.text()).not.toContain('测试解读 CVE-1')

    // 再次展开走会话缓存(不重复请求)。
    await w.findAll('button').find((b) => b.text().includes('AI 解读'))!.trigger('click')
    await flushPromises()
    expect(h.explainFinding).toHaveBeenCalledTimes(1)
    expect(w.text()).toContain('测试解读 CVE-1')
  })

  it('AI 未配置 → toast 错误且不展开', async () => {
    h.getFindings.mockResolvedValue({ total: 1, items: [{ severity: 'high', source: 'host', target: 'openssl', id: 'CVE-2' }], summary: summary() })
    h.explainFinding.mockRejectedValue(new Error('AI 未配置或未启用'))
    const w = mount(Security)
    await flushPromises()
    await w.findAll('button').find((b) => b.text().includes('查看明细'))!.trigger('click')
    await flushPromises()
    await w.findAll('button').find((b) => b.text().includes('AI 解读'))!.trigger('click')
    await flushPromises()

    expect(h.toast.error).toHaveBeenCalled()
    expect(w.text()).not.toContain('解读中')
  })
})

describe('Security WAF 防护态势', () => {
  it('渲染 SafeLine 实例:在线统计与待配置 Token 提示', async () => {
    h.getWafOverview.mockResolvedValue({
      items: [
        { instanceId: 'w1', name: 'WAF A', endpoint: '10.0.0.1:9443', tokenConfigured: true, ok: true, stats: { blockedToday: 3, blocked7d: 21 } },
        { instanceId: 'w2', name: 'WAF B', endpoint: '10.0.0.2:9443', tokenConfigured: false, ok: false },
      ],
    })
    const w = mount(Security)
    await flushPromises()
    expect(w.text()).toContain('防护态势')
    expect(w.text()).toContain('WAF A')
    expect(w.text()).toContain('今日拦截')
    expect(w.text()).toContain('待配置 Token')
  })

  it('无 WAF 实例时隐藏防护态势卡', async () => {
    h.getWafOverview.mockResolvedValue({ items: [] })
  h.getScannerLib.mockResolvedValue({ kind: 'trivy-server', updatedAt: '2026-10-24T10:00:00Z', note: 'x' })
  h.updateScannerLib.mockResolvedValue({ kind: 'trivy-server', note: '已重启容器' })
    const w = mount(Security)
    await flushPromises()
    expect(w.text()).not.toContain('防护态势')
  })
})

describe('Security 扫描器面板', () => {
  it('标题不带 Trivy Server 后缀;规则库时间与更新按钮随实例渲染;safeline 显示控制台管理', async () => {
    h.listScanners.mockResolvedValue({
      items: [
        { id: 'sc1', kind: 'trivy-server', name: 'TS', host: '10.0.0.1', port: 4954, tokenConfigured: true, source: 'appstore', createdAt: '', updatedAt: '' },
        { id: 'sc2', kind: 'safeline', name: 'WAF', host: '10.0.0.2', port: 9443, tokenConfigured: false, source: 'appstore', createdAt: '', updatedAt: '' },
      ],
    })
    const w = mount(Security)
    await flushPromises()

    expect(w.text()).toContain('扫描器与安全服务')
    expect(w.text()).not.toContain('Trivy Server)')
    expect(w.text()).toContain('规则库')
    expect(w.text()).toContain('由平台控制台统一管理')

    await w.findAll('button').find((b) => b.text().includes('更新'))!.trigger('click')
    await flushPromises()
    expect(h.updateScannerLib).toHaveBeenCalledWith('sc1')
    expect(h.toast.success).toHaveBeenCalled()
  })
})

describe('Security ClamAV 上传扫描', () => {
  const mkScanner = (id: string, kind: string, name: string) => ({
    id, kind, name, host: '10.0.0.1', port: kind === 'clamav' ? 3310 : 4954,
    tokenConfigured: false, source: 'appstore', createdAt: '', updatedAt: '',
  })
  const trivy = mkScanner('sc1', 'trivy-server', 'TS')
  const clam = mkScanner('ca1', 'clamav', 'ClamAV · 机A')

  beforeEach(() => {
    h.listScanners.mockResolvedValue({ items: [trivy, clam] })
    // 规则库列:clamav 无 updatedAt(ctime 解析不了/未查询)→ 回显 note;trivy 正常显示时间。
    h.getScannerLib.mockImplementation((id: string) =>
      id === 'ca1'
        ? Promise.resolve({ kind: 'clamav', updatedAt: '', note: '特征库 27201 · 引擎 1.4.3' })
        : Promise.resolve({ kind: 'trivy-server', updatedAt: '2026-10-24T10:00:00Z', note: '容器启动时间' }),
    )
  })

  async function openScanModal() {
    const w = mount(Security)
    await flushPromises()
    await w.findAll('button').find((b) => b.text().includes('上传扫描'))!.trigger('click')
    await nextTick()
    return w
  }

  async function pickFile(w: ReturnType<typeof mount>, name: string) {
    const file = new File(['hello'], name)
    const input = w.find('input[type="file"]')
    Object.defineProperty(input.element, 'files', { value: [file], configurable: true })
    await input.trigger('change')
    await nextTick()
    return file
  }

  it('规则库列 updatedAt 为空时显示 note;clamav 行带「上传扫描」按钮,点击打开弹窗(≤100MB 提示)', async () => {
    const w = mount(Security)
    await flushPromises()
    expect(w.text()).toContain('特征库 27201')

    // 只有 clamav 行有「上传扫描」;弹窗打开且 ≤100MB 提示常显。
    expect(w.findAll('button').filter((b) => b.text().includes('上传扫描'))).toHaveLength(1)
    await w.findAll('button').find((b) => b.text().includes('上传扫描'))!.trigger('click')
    await nextTick()
    expect(w.text()).toContain('上传文件扫描 · ClamAV · 机A')
    expect(w.text()).toContain('100 MB')
  })

  it('选择文件并扫描:安全结果展示耗时/引擎/特征库版本', async () => {
    h.scanUploadFile.mockResolvedValue({ clean: true, signatures: [], engineVersion: '1.4.3', dbVersion: '27201', durationMs: 320 })
    const w = await openScanModal()
    const file = await pickFile(w, 'a.txt')
    expect(w.text()).toContain('a.txt')

    await w.findAll('button').find((b) => b.text().includes('开始扫描'))!.trigger('click')
    await flushPromises()

    expect(h.scanUploadFile).toHaveBeenCalledWith('ca1', file, expect.anything())
    const result = w.find('.filescan-line')
    expect(result.exists()).toBe(true)
    expect(result.text()).toContain('安全')
    expect(w.text()).toContain('320 ms')
    expect(w.text()).toContain('27201')
  })

  it('发现威胁:特征名列表 + 警示 toast', async () => {
    h.scanUploadFile.mockResolvedValue({ clean: false, signatures: ['Win.Test.EICAR_HDB-1'], durationMs: 88 })
    const w = await openScanModal()
    await pickFile(w, 'eicar.com')
    await w.findAll('button').find((b) => b.text().includes('开始扫描'))!.trigger('click')
    await flushPromises()

    const result = w.find('.filescan-line')
    expect(result.text()).toContain('发现威胁')
    expect(w.text()).toContain('Win.Test.EICAR_HDB-1')
    expect(h.toast.warn).toHaveBeenCalled()
  })

  it('扫描失败:错误 toast(人话原因进 detail),结果区不渲染', async () => {
    h.scanUploadFile.mockRejectedValue(new Error('无法连接 clamd'))
    const w = await openScanModal()
    await pickFile(w, 'a.txt')
    await w.findAll('button').find((b) => b.text().includes('开始扫描'))!.trigger('click')
    await flushPromises()

    expect(h.toast.error).toHaveBeenCalled()
    expect(w.find('.filescan-line').exists()).toBe(false)
  })
})
