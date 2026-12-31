import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import SettingsRegistry from './SettingsRegistry.vue'
import type { RegistryHubConfig } from '../../api/registryHub'

const api = vi.hoisted(() => ({
  getRegistryHubConfig: vi.fn(),
  saveRegistryHubConfig: vi.fn(),
  deployRegistryStack: vi.fn(),
  upgradeRegistryImage: vi.fn(),
  getRegistryStatus: vi.fn(),
  pruneRegistry: vi.fn(),
  applyRegistryDaemon: vi.fn(),
  inspectRegistryDaemon: vi.fn(),
  listServers: vi.fn(),
  listCerts: vi.fn(),
}))

vi.mock('../../api/registryHub', () => ({
  getRegistryHubConfig: api.getRegistryHubConfig,
  saveRegistryHubConfig: api.saveRegistryHubConfig,
  deployRegistryStack: api.deployRegistryStack,
  upgradeRegistryImage: api.upgradeRegistryImage,
  getRegistryStatus: api.getRegistryStatus,
  pruneRegistry: api.pruneRegistry,
  applyRegistryDaemon: api.applyRegistryDaemon,
  inspectRegistryDaemon: api.inspectRegistryDaemon,
}))
vi.mock('../../api/servers', () => ({ listServers: api.listServers }))
vi.mock('../../api/certMgmt', () => ({ listCerts: api.listCerts }))
vi.mock('../../composables/useConfirm', () => ({
  useConfirm: () => ({ open: vi.fn().mockResolvedValue(false) }),
}))

let w: VueWrapper | undefined
afterEach(() => {
  w?.unmount()
  vi.clearAllMocks()
})

function makeCfg(patch: Partial<RegistryHubConfig> = {}): RegistryHubConfig {
  return {
    enabled: false,
    externalAddr: '',
    suggestedAddr: '',
    upstreamUrl: 'https://registry-1.docker.io',
    proxyUrl: '',
    artifactPort: 5000,
    cachePort: 5001,
    artifactDataDir: '',
    cacheDataDir: '',
    effectiveArtifactDataDir: '/var/lib/pw/data',
    effectiveCacheDataDir: '/var/lib/pw/cache',
    tlsCertId: '',
    keepPerProject: 0,
    maxAgeDays: 0,
    artifactAddr: '',
    cacheAddr: '',
    updatedAt: null,
    ...patch,
  }
}

async function mountWith(patch: Partial<RegistryHubConfig>): Promise<VueWrapper> {
  const cfg = makeCfg(patch)
  api.getRegistryHubConfig.mockResolvedValue(cfg)
  api.saveRegistryHubConfig.mockResolvedValue(cfg)
  api.getRegistryStatus.mockResolvedValue({
    enabled: cfg.enabled, deployed: false, artifactRunning: false, cacheRunning: false,
    artifactReachable: false, cacheReachable: false, dataDirBytes: 0, cacheDirBytes: 0,
    image: '', error: '',
  })
  api.listServers.mockResolvedValue([])
  api.listCerts.mockResolvedValue({ items: [] })
  w = mount(SettingsRegistry, { global: { stubs: { Teleport: true } } })
  await flushPromises()
  return w
}

function applyButton(wrapper: VueWrapper) {
  const btn = wrapper.findAll('button').find((b) => b.text().startsWith('下发('))
  expect(btn, '找不到「下发」按钮').toBeTruthy()
  return btn!
}

describe('SettingsRegistry — 上游 Registry 代理', () => {
  it('未启用但已配置代理:回显代理、勾选目标后可下发、提示写明代理镜像源', async () => {
    const wrapper = await mountWith({ enabled: false, proxyUrl: 'https://docker.m.daocloud.io' })
    const proxyLabel = wrapper.findAll('label').find((l) => l.text().includes('上游 Registry 代理'))
    expect(proxyLabel).toBeTruthy()
    expect((proxyLabel!.find('input').element as HTMLInputElement).value).toBe('https://docker.m.daocloud.io')
    // 未勾选目标前不可下发。
    expect(applyButton(wrapper).attributes('disabled')).toBeDefined()
    expect(wrapper.find('.reg-warn--danger').text()).toContain('registry-mirrors=https://docker.m.daocloud.io')
    await wrapper.get('.reg-targets input[type="checkbox"]').setValue(true)
    await flushPromises()
    expect(applyButton(wrapper).attributes('disabled')).toBeUndefined()
  })

  it('未启用且未配置代理:即使勾选目标也不可下发', async () => {
    const wrapper = await mountWith({ enabled: false, proxyUrl: '' })
    await wrapper.get('.reg-targets input[type="checkbox"]').setValue(true)
    await flushPromises()
    expect(applyButton(wrapper).attributes('disabled')).toBeDefined()
    expect(wrapper.text()).toContain('内置 registry 未启用')
  })

  it('启用内置镜像仓库时由缓存 registry 接管,代理不生效', async () => {
    const wrapper = await mountWith({
      enabled: true,
      externalAddr: '192.168.1.10',
      artifactAddr: '192.168.1.10:5000',
      cacheAddr: '192.168.1.10:5001',
      proxyUrl: 'https://docker.m.daocloud.io',
    })
    const warn = wrapper.find('.reg-warn--danger').text()
    expect(warn).toContain('registry-mirrors=http://192.168.1.10:5001')
    expect(warn).not.toContain('daocloud')
  })

  it('保存时提交去除首尾空白的 proxyUrl', async () => {
    const wrapper = await mountWith({ enabled: false, proxyUrl: '  https://docker.m.daocloud.io/  ' })
    const save = wrapper.findAll('button').find((b) => b.text().trim() === '保存配置')
    expect(save).toBeTruthy()
    await save!.trigger('click')
    await flushPromises()
    expect(api.saveRegistryHubConfig).toHaveBeenCalledWith(
      expect.objectContaining({ enabled: false, proxyUrl: 'https://docker.m.daocloud.io/' }),
    )
  })
})
