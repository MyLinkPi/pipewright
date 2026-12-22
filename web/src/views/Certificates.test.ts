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
