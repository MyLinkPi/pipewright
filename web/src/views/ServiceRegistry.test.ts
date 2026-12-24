import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { ref } from 'vue'
import ServiceRegistry from './ServiceRegistry.vue'
import type { RegisteredService } from '../api/servicereg'

const api = vi.hoisted(() => ({
  getServiceRegSettings: vi.fn(),
  updateServiceRegSettings: vi.fn(),
  getGateway: vi.fn(),
  getGatewayConfig: vi.fn(),
  deployGateway: vi.fn(),
  upgradeGatewayImage: vi.fn(),
  removeGateway: vi.fn(),
  listDomains: vi.fn(),
  createDomain: vi.fn(),
  deleteDomain: vi.fn(),
  listServices: vi.fn(),
  createService: vi.fn(),
  updateService: vi.fn(),
  deleteService: vi.fn(),
  setServiceEnabled: vi.fn(),
  applyServiceReg: vi.fn(),
  listInstances: vi.fn(),
  addInstance: vi.fn(),
  removeInstance: vi.fn(),
  setInstanceAttached: vi.fn(),
  listForwardPeers: vi.fn(),
  listServers: vi.fn(),
  getLocalNode: vi.fn(),
}))

vi.mock('../api/servicereg', () => api)
vi.mock('../api/servers', () => ({ listServers: api.listServers, LOCAL_HOST_ID: '__local__' }))
vi.mock('../api/localNode', () => ({ getLocalNode: api.getLocalNode }))
vi.mock('vue-router', () => ({ useRouter: () => ({ push: vi.fn() }) }))
vi.mock('../composables/useToast', () => ({
  useToast: () => ({ success: vi.fn(), error: vi.fn(), info: vi.fn() }),
}))
vi.mock('../composables/useConfirm', () => ({
  useConfirm: () => ({ open: vi.fn().mockResolvedValue(false) }),
}))
vi.mock('../composables/useServerCapacity', () => ({
  useServerCapacity: () => ({ loaded: ref(false), load: vi.fn().mockResolvedValue(undefined), capacityLine: () => '' }),
}))

let w: VueWrapper | undefined
afterEach(() => {
  w?.unmount()
  vi.clearAllMocks()
})

function makeService(): RegisteredService {
  return {
    id: 's1',
    domainId: 'd1',
    baseDomain: 'efg.com',
    name: 'events',
    fqdn: 'events.efg.com',
    aliases: [],
    fqdns: ['events.efg.com'],
    path: '',
    protocol: 'http',
    upstreamKind: 'address',
    upstream: '10.0.0.5',
    upstreamPort: 8080,
    upstreamPath: '',
    tcpListenPort: 0,
    peerNodeId: '',
    peerServiceId: '',
    stripPathPrefix: false,
    disableBuffering: true,
    clientMaxBodySize: '2g',
    edgeHttps: false,
    enabled: true,
    instanceCount: 0,
    createdAt: '2026-12-23T00:00:00Z',
    updatedAt: '2026-12-23T00:00:00Z',
  }
}

describe('ServiceRegistry — 页面挂载与端口跟随', () => {
  it('setup 同步挂载无 TDZ 报错,编辑面板回显免缓冲并支持地址端口自动跟随', async () => {
    api.getServiceRegSettings.mockResolvedValue({
      serverIds: [], serverId: '', httpPort: 80, httpsPort: 443,
      localHttpPort: 18080, localHttpsPort: 18443,
      image: 'nginx:1.27-alpine', network: 'pw-sreg', containerName: 'pw-sreg', volumeName: 'pw-sreg',
      staticRoot: '/opt/pw/static', clientMaxBodySize: '512m', lastApplyAt: '', lastApplyError: '', lastApplyErrors: null,
    })
    api.getGateway.mockResolvedValue({ configured: false, installed: false, running: false, servers: [] })
    api.listDomains.mockResolvedValue({
      items: [{ id: 'd1', baseDomain: 'efg.com', hasCert: false, certSubject: '', certExpiresAt: '', createdAt: '', updatedAt: '' }],
    })
    api.listServices.mockResolvedValue({ items: [makeService()] })
    api.listServers.mockResolvedValue([])
    api.getLocalNode.mockResolvedValue({ gatewayEnabled: false })
    api.listForwardPeers.mockResolvedValue({ items: [] })

    w = mount(ServiceRegistry, { global: { stubs: { Teleport: true } } })
    await flushPromises()

    expect(w.text()).not.toContain('无法加载服务注册数据')
    expect(w.text()).toContain('events.efg.com')
    expect(w.text()).toContain('免缓冲')
    expect(w.text()).toContain('请求体 2g')

    const editBtn = w.find('li.sreg__svc').findAll('button').find((b) => b.text().trim() === '编辑')
    expect(editBtn).toBeTruthy()
    await editBtn!.trigger('click')
    await flushPromises()

    const editForm = w.find('li.sreg__svc form.sreg__inst')
    expect(editForm.exists()).toBe(true)
    const labels = editForm.findAll('label.sreg__strip')
    const nobufLabel = labels.find((l) => l.text().includes('忽略响应缓冲'))
    expect(nobufLabel).toBeTruthy()
    const checkbox = nobufLabel!.find('input[type="checkbox"]')
    expect((checkbox.element as HTMLInputElement).checked).toBe(true)

    const bodySizeInput = editForm.find('input[placeholder*="跟随网关默认"]')
    expect(bodySizeInput.exists()).toBe(true)
    expect((bodySizeInput.element as HTMLInputElement).value).toBe('2g')
    await bodySizeInput.setValue('3g')
    expect((bodySizeInput.element as HTMLInputElement).value).toBe('3g')

    // 地址上游端口自动跟随(此前 watch 在 svcEditForm 声明前同步求值导致 TDZ)。
    const addrInput = editForm.find('input[placeholder*="http://10.0.0.5"]')
    expect(addrInput.exists()).toBe(true)
    await addrInput.setValue('10.0.0.6:19090')
    const portInput = editForm.find('input[type="number"][min="1"]')
    expect((portInput.element as HTMLInputElement).value).toBe('19090')
  })
})
