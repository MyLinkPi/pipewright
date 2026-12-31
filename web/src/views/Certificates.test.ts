import { afterEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import Certificates from './Certificates.vue'
import type { Cert } from '../api/certMgmt'

const api = vi.hoisted(() => ({
  listCerts: vi.fn(),
  getCertEngine: vi.fn(),
  deployCertEngine: vi.fn(),
  createCert: vi.fn(),
  importCert: vi.fn(),
  updateCert: vi.fn(),
  renewCert: vi.fn(),
  addCertDomains: vi.fn(),
  deleteCert: vi.fn(),
  setCertAutoRenew: vi.fn(),
  listDnsProviders: vi.fn(),
}))

const toastFns = vi.hoisted(() => ({ success: vi.fn(), error: vi.fn() }))

vi.mock('../api/certMgmt', () => ({
  listCerts: api.listCerts,
  getCertEngine: api.getCertEngine,
  deployCertEngine: api.deployCertEngine,
  createCert: api.createCert,
  importCert: api.importCert,
  updateCert: api.updateCert,
  renewCert: api.renewCert,
  addCertDomains: api.addCertDomains,
  deleteCert: api.deleteCert,
  setCertAutoRenew: api.setCertAutoRenew,
}))
vi.mock('../api/dnsProviders', () => ({ listDnsProviders: api.listDnsProviders }))
vi.mock('../composables/useToast', () => ({ useToast: () => toastFns }))

let w: VueWrapper | undefined
afterEach(() => {
  w?.unmount()
  vi.clearAllMocks()
})

function makeCert(id: string, source: 'manual' | 'acme', primaryDomain: string): Cert {
  return {
    id,
    primaryDomain,
    domains: [primaryDomain],
    source,
    ca: source === 'acme' ? 'letsencrypt' : '',
    validation: source === 'acme' ? 'dns' : 'manual',
    dnsProviderId: source === 'acme' ? 'prov-1' : '',
    keyType: 'ec-256',
    autoRenew: source === 'acme',
    status: 'issued',
    statusDetail: '',
    subject: `CN=${primaryDomain}`,
    issuer: 'TestCA',
    notBefore: '2026-12-01T00:00:00Z',
    notAfter: '2027-01-01T00:00:00Z',
    lastIssuedAt: '2026-12-01T00:00:00Z',
    createdAt: '2026-12-01T00:00:00Z',
    updatedAt: '2026-12-01T00:00:00Z',
  }
}

async function mountPage(certs: Cert[]): Promise<VueWrapper> {
  api.listCerts.mockResolvedValue({ items: certs })
  api.getCertEngine.mockResolvedValue({ installed: true, ready: true, version: 'v3.1.1' })
  api.listDnsProviders.mockResolvedValue([])
  w = mount(Certificates, { global: { stubs: { Teleport: true } } })
  await flushPromises()
  return w
}

async function fillPemAndSubmit(wrapper: VueWrapper, submitText: string, certPem: string, keyPem: string): Promise<void> {
  const areas = wrapper.findAll('textarea')
  await areas[0]!.setValue(certPem)
  await areas[1]!.setValue(keyPem)
  const btn = wrapper.findAll('.modal__foot button').find((b) => b.text().trim() === submitText)
  expect(btn, `找不到提交按钮「${submitText}」`).toBeTruthy()
  await btn!.trigger('click')
  await flushPromises()
}

describe('Certificates — 导入证书上传新证书更新', () => {
  it('仅导入(manual)证书显示「上传新证书更新」按钮,acme 证书不显示', async () => {
    const wrapper = await mountPage([
      makeCert('c-manual', 'manual', '*.zhejianglab.com'),
      makeCert('c-acme', 'acme', 'a.example.com'),
    ])
    const rows = wrapper.findAll('tbody tr.datarow')
    expect(rows).toHaveLength(2)
    expect(rows[0]!.find('[data-testid="cert-replace"]').exists()).toBe(true)
    expect(rows[0]!.find('[data-testid="cert-replace"]').attributes('title')).toBe('上传新证书更新')
    expect(rows[1]!.find('[data-testid="cert-replace"]').exists()).toBe(false)
  })

  it('点更新按钮打开「更新证书」弹窗,提交调用 updateCert 而非 importCert', async () => {
    api.updateCert.mockResolvedValue({ ...makeCert('c-manual', 'manual', '*.zhejianglab.com'), statusDetail: '证书已更新' })
    const wrapper = await mountPage([makeCert('c-manual', 'manual', '*.zhejianglab.com')])

    await wrapper.get('[data-testid="cert-replace"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('.modal__title').text()).toBe('更新证书')
    expect(wrapper.text()).toContain('当前证书域名')

    await fillPemAndSubmit(wrapper, '更新', '-----BEGIN CERTIFICATE-----\nNEW\n-----END CERTIFICATE-----', '-----BEGIN PRIVATE KEY-----\nK\n-----END PRIVATE KEY-----')

    expect(api.updateCert).toHaveBeenCalledTimes(1)
    expect(api.updateCert).toHaveBeenCalledWith('c-manual', {
      certPem: '-----BEGIN CERTIFICATE-----\nNEW\n-----END CERTIFICATE-----',
      keyPem: '-----BEGIN PRIVATE KEY-----\nK\n-----END PRIVATE KEY-----',
    })
    expect(api.importCert).not.toHaveBeenCalled()
    expect(toastFns.success).toHaveBeenCalledWith('证书已更新', { detail: '*.zhejianglab.com' })
    // 成功后关闭弹窗并刷新列表
    expect(wrapper.find('.modal').exists()).toBe(false)
    expect(api.listCerts).toHaveBeenCalledTimes(2)
  })

  it('更新接口报错时弹出失败提示并保留弹窗', async () => {
    api.updateCert.mockRejectedValue(new Error('boom'))
    const wrapper = await mountPage([makeCert('c-manual', 'manual', '*.zhejianglab.com')])

    await wrapper.get('[data-testid="cert-replace"]').trigger('click')
    await flushPromises()
    await fillPemAndSubmit(wrapper, '更新', 'CERT', 'KEY')

    expect(toastFns.error).toHaveBeenCalledWith('更新证书失败')
    expect(wrapper.find('.modal').exists()).toBe(true)
  })

  it('页头「导入证书」仍是新增导入(importCert),不显示只读的当前域名字段', async () => {
    api.importCert.mockResolvedValue(makeCert('c-new', 'manual', 'new.example.com'))
    const wrapper = await mountPage([makeCert('c-manual', 'manual', '*.zhejianglab.com')])

    const headerBtn = wrapper.findAll('.certs__actions button').find((b) => b.text().includes('导入证书'))
    await headerBtn!.trigger('click')
    await flushPromises()

    expect(wrapper.get('.modal__title').text()).toBe('导入证书')
    expect(wrapper.text()).not.toContain('当前证书域名')

    await fillPemAndSubmit(wrapper, '导入', 'CERT', 'KEY')
    expect(api.importCert).toHaveBeenCalledWith({ certPem: 'CERT', keyPem: 'KEY' })
    expect(api.updateCert).not.toHaveBeenCalled()
  })
})

describe('Certificates — 单域名证书升级双域名', () => {
  it('仅单域名 acme 证书显示「升级双域名」按钮:manual 与已有多域名证书不显示', async () => {
    const dual = { ...makeCert('c-dual', 'acme', 'b.example.com'), domains: ['b.example.com', 'www.b.example.com'] }
    const wrapper = await mountPage([
      makeCert('c-single', 'acme', 'a.example.com'),
      makeCert('c-manual', 'manual', '*.zhejianglab.com'),
      dual,
    ])
    const rows = wrapper.findAll('tbody tr.datarow')
    expect(rows).toHaveLength(3)
    expect(rows[0]!.find('[data-testid="cert-upgrade-dual"]').exists()).toBe(true)
    expect(rows[0]!.find('[data-testid="cert-upgrade-dual"]').attributes('title')).toBe('升级双域名')
    expect(rows[1]!.find('[data-testid="cert-upgrade-dual"]').exists()).toBe(false)
    expect(rows[2]!.find('[data-testid="cert-upgrade-dual"]').exists()).toBe(false)
  })

  it('点按钮打开「升级双域名」弹窗,填第二域名提交调用 addCertDomains 并提示成功', async () => {
    api.addCertDomains.mockResolvedValue({
      ...makeCert('c-single', 'acme', 'a.example.com'),
      domains: ['a.example.com', 'www.a.example.com'],
    })
    const wrapper = await mountPage([makeCert('c-single', 'acme', 'a.example.com')])

    await wrapper.get('[data-testid="cert-upgrade-dual"]').trigger('click')
    await flushPromises()
    expect(wrapper.get('.modal__title').text()).toBe('升级双域名')
    expect(wrapper.text()).toContain('当前主域名')

    await wrapper.get('[data-testid="upgrade-second-domain"]').setValue('  www.a-example.com ')
    const btn = wrapper.findAll('.modal__foot button').find((b) => b.text().trim() === '升级并重新签发')
    expect(btn, '找不到提交按钮「升级并重新签发」').toBeTruthy()
    await btn!.trigger('click')
    await flushPromises()

    expect(api.addCertDomains).toHaveBeenCalledTimes(1)
    // 前端只 trim,小写归一在后端完成。
    expect(api.addCertDomains).toHaveBeenCalledWith('c-single', ['www.a-example.com'])
    expect(toastFns.success).toHaveBeenCalledWith('已提交升级,签发进行中', { detail: 'a.example.com' })
    // 成功后关闭弹窗并刷新列表
    expect(wrapper.find('.modal').exists()).toBe(false)
    expect(api.listCerts).toHaveBeenCalledTimes(2)
  })

  it('升级接口报错时弹出失败提示并保留弹窗', async () => {
    api.addCertDomains.mockRejectedValue(new Error('boom'))
    const wrapper = await mountPage([makeCert('c-single', 'acme', 'a.example.com')])

    await wrapper.get('[data-testid="cert-upgrade-dual"]').trigger('click')
    await flushPromises()
    await wrapper.get('[data-testid="upgrade-second-domain"]').setValue('www.a.example.com')
    const btn = wrapper.findAll('.modal__foot button').find((b) => b.text().trim() === '升级并重新签发')
    await btn!.trigger('click')
    await flushPromises()

    expect(toastFns.error).toHaveBeenCalledWith('升级双域名失败', { detail: 'a.example.com' })
    expect(wrapper.find('.modal').exists()).toBe(true)
  })
})

describe('Certificates — 导入证书供应商与算法展示', () => {
  it('manual 证书展示供应商 ca 与公钥算法 keyType;ca 缺失时回退 issuer,未知算法不显示标签', async () => {
    const withMeta = { ...makeCert('c-meta', 'manual', 'meta.example.com'), ca: 'DigiCert', keyType: 'rsa-2048' }
    const legacy = { ...makeCert('c-legacy', 'manual', 'legacy.example.com'), ca: '', keyType: '', issuer: 'Legacy CA' }
    const acme = makeCert('c-acme', 'acme', 'a.example.com')
    const wrapper = await mountPage([withMeta, legacy, acme])
    const rows = wrapper.findAll('tbody tr.datarow')

    expect(rows[0]!.find('.tag--ca').text()).toBe('DigiCert')
    expect(rows[0]!.find('.tag--key').text()).toBe('rsa-2048')
    // 老存量行尚无 ca/keyType:供应商回退展示 issuer CN,算法无值则不渲染标签。
    expect(rows[1]!.find('.tag--ca').text()).toBe('Legacy CA')
    expect(rows[1]!.find('.tag--key').exists()).toBe(false)
    // acme 证书语义不变:ca 为平台枚举,keyType 为平台算法枚举。
    expect(rows[2]!.find('.tag--ca').text()).toBe('letsencrypt')
    expect(rows[2]!.find('.tag--key').text()).toBe('ec-256')
  })
})
