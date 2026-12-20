/**
 * ObjectStorage.test.ts — 对象存储浏览页（实例 → 桶 两级选择）。
 *
 * 覆盖:同一账户的多份配置折叠为单个「实例」选项;桶下拉合并账户桶与已登记桶(已登记桶
 * 附 pathPrefix);已登记桶用其自身配置浏览且不带 bucket 覆盖,未登记桶用实例代表配置 +
 * bucket 覆盖并从桶根浏览;列桶失败回退已登记桶并给出错误提示。
 */
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'

const h = vi.hoisted(() => ({
  listObjectStores: vi.fn(),
  listObjectStoreBuckets: vi.fn(),
  browseObjectStore: vi.fn(),
  createObjectStoreBucket: vi.fn(),
  toast: { success: vi.fn(), error: vi.fn(), info: vi.fn(), warn: vi.fn() },
}))

vi.mock('../api/objectStores', () => ({
  listObjectStores: (...a: unknown[]) => h.listObjectStores(...a),
  listObjectStoreBuckets: (...a: unknown[]) => h.listObjectStoreBuckets(...a),
  browseObjectStore: (...a: unknown[]) => h.browseObjectStore(...a),
  createObjectStoreBucket: (...a: unknown[]) => h.createObjectStoreBucket(...a),
}))
vi.mock('vue-router', () => ({ useRoute: () => ({ query: {} }) }))
vi.mock('../composables/useToast', () => ({
  useToast: () => ({ ...h.toast, toasts: { value: [] }, dismiss: vi.fn(), clear: vi.fn() }),
}))

import ObjectStorage from './ObjectStorage.vue'
import type { ObjectStore } from '../api/objectStores'

function mkStore(over: Partial<ObjectStore> = {}): ObjectStore {
  return {
    id: 'os-a',
    type: 'aliyun_oss',
    name: 'prod',
    endpoint: 'oss-cn-hangzhou.aliyuncs.com',
    useSSL: true,
    bucket: 'alpha',
    pathPrefix: '',
    accessKeyId: 'AK',
    credentialConfigured: true,
    createdAt: '',
    ...over,
  }
}

const emptyPage = { prefixes: [], objects: [], nextMarker: '', truncated: false }

function mountView() {
  return mount(ObjectStorage, { global: { stubs: { 'router-link': true } } })
}

beforeEach(() => {
  vi.clearAllMocks()
  h.browseObjectStore.mockResolvedValue(emptyPage)
})

describe('ObjectStorage view', () => {
  it('folds one account into a single instance and browses its registered bucket', async () => {
    h.listObjectStores.mockResolvedValue([
      mkStore({ id: 'os-a', bucket: 'alpha', pathPrefix: 'ci/prod', credentialConfigured: false }),
      // endpoint 大小写不同仍属同一账户接入 → 折叠为同一实例;该条有凭据,充当代表配置。
      mkStore({ id: 'os-b', endpoint: 'OSS-CN-HANGZHOU.aliyuncs.com', bucket: 'beta' }),
    ])
    h.listObjectStoreBuckets.mockResolvedValue({
      buckets: [
        { name: 'alpha', createdAt: '' },
        { name: 'beta', createdAt: '' },
        { name: 'gamma', createdAt: '' },
      ],
      truncated: false,
    })

    const w = mountView()
    await flushPromises()

    const selects = w.findAll('select.store-select')
    expect(selects).toHaveLength(2) // 实例 + 桶
    const instanceOpts = selects[0].findAll('option')
    expect(instanceOpts).toHaveLength(1)
    expect(instanceOpts[0].text()).toBe('OSS · oss-cn-hangzhou.aliyuncs.com')

    const bucketOpts = selects[1].findAll('option')
    expect(bucketOpts.map((o) => o.text())).toEqual(['alpha /ci/prod', 'beta', 'gamma'])

    // 默认选中代表配置(有凭据的 os-b)的桶;已登记桶用其自身配置浏览,且不传 bucket 覆盖。
    expect((selects[1].element as HTMLSelectElement).value).toBe('beta')
    expect(h.browseObjectStore).toHaveBeenCalledTimes(1)
    expect(h.browseObjectStore.mock.calls[0][0]).toBe('os-b')
    expect(h.browseObjectStore.mock.calls[0][1]).not.toHaveProperty('bucket')
  })

  it('browses an unregistered bucket through the instance credential with bucket override', async () => {
    h.listObjectStores.mockResolvedValue([mkStore({ id: 'os-a', bucket: 'alpha' })])
    h.listObjectStoreBuckets.mockResolvedValue({
      buckets: [
        { name: 'alpha', createdAt: '' },
        { name: 'gamma', createdAt: '' },
      ],
      truncated: false,
    })

    const w = mountView()
    await flushPromises()
    h.browseObjectStore.mockClear()

    await w.findAll('select.store-select')[1].setValue('gamma')
    await flushPromises()

    expect(h.browseObjectStore).toHaveBeenCalledTimes(1)
    expect(h.browseObjectStore.mock.calls[0][0]).toBe('os-a')
    // 未登记桶:带 bucket 覆盖,浏览根即桶根(前端 prefix 为空)。
    expect(h.browseObjectStore.mock.calls[0][1]).toMatchObject({ bucket: 'gamma', prefix: '' })
    expect(w.text()).toContain('该桶未登记为对象存储配置')
  })

  it('falls back to registered buckets when listing fails and still browses them', async () => {
    h.listObjectStores.mockResolvedValue([mkStore({ id: 'os-a', bucket: 'alpha' })])
    h.listObjectStoreBuckets.mockRejectedValue(new Error('boom'))

    const w = mountView()
    await flushPromises()

    const bucketOpts = w.findAll('select.store-select')[1].findAll('option')
    expect(bucketOpts.map((o) => o.text())).toEqual(['alpha'])
    expect(w.text()).toContain('加载桶列表失败')
    // 回退的已登记桶仍可浏览:用自身配置且不带 bucket 覆盖。
    expect(h.browseObjectStore).toHaveBeenCalledTimes(1)
    expect(h.browseObjectStore.mock.calls[0][1]).not.toHaveProperty('bucket')
  })
})
