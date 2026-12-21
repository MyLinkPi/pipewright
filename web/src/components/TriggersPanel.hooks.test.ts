/**
 * TriggersPanel「接收记录」入口回归:
 *  Webhook 卡片头右侧入口按钮存在,点击 emit openHooks(导航语义由宿主决定:
 *  流水线编辑器切 hooks tab / 独立触发页跳深链)。
 * 面板的配置加载与保存逻辑不属于本 spec,API 层 vi.mock,子面板全部 stub。
 */
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { mount, flushPromises, type VueWrapper } from '@vue/test-utils'

vi.mock('../api/triggers', () => ({
  getTrigger: vi.fn().mockResolvedValue({
    webhookUrl: '/api/webhooks/tok',
    webhookSecretMasked: 'whsec_••••a91f',
    events: { push: true, tag: false, pullRequest: false, release: false },
    branchFilters: [],
    pathFilters: [],
  }),
  saveTrigger: vi.fn(),
  resetSecret: vi.fn(),
  getWebhookEndpoints: vi.fn().mockResolvedValue({ items: [] }),
}))

import TriggersPanel from './TriggersPanel.vue'

let wrapper: VueWrapper | undefined

function mountPanel() {
  return mount(TriggersPanel, {
    props: { projectId: 'p1' },
    global: {
      stubs: {
        CronPanel: true,
        ConcurrencyPanel: true,
        ParametersPanel: true,
        ChainPanel: true,
      },
    },
  })
}

beforeEach(() => {
  vi.clearAllMocks()
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = undefined
  document.body.replaceChildren()
})

describe('TriggersPanel — Webhook 卡片「接收记录」入口', () => {
  it('入口按钮在 Webhook 卡片内,点击 emit openHooks', async () => {
    wrapper = mountPanel()
    await flushPromises()

    const card = wrapper.find('section[aria-labelledby="tp-webhook-heading"]')
    expect(card.exists()).toBe(true)
    const btn = card.find('.hooks-entry-btn')
    expect(btn.exists()).toBe(true)
    expect(btn.text()).toContain('接收记录')
    expect(btn.attributes('aria-label')).toBe('查看 Webhook 接收记录')

    await btn.trigger('click')
    expect(wrapper.emitted('openHooks')).toHaveLength(1)
  })
})
