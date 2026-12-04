/**
 * 平台备份恢复 API 客户端回归:
 *  - 本地上传恢复必须是 multipart(FormData 原样发出、不写 JSON Content-Type),
 *    否则后端会落进对象存储 JSON 分支报 "providerId 与 objectKey 必填";
 *  - 对象存储恢复走 JSON {providerId, objectKey}。
 */
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { stageRestore, stageRestoreFromCloud } from './platformBackup'

function jsonResponse(status: number, body: unknown, ok = status < 400): Response {
  return {
    status,
    ok,
    headers: new Headers({ 'content-type': 'application/json' }),
    json: async () => body,
    text: async () => JSON.stringify(body),
  } as unknown as Response
}

describe('platformBackup api client', () => {
  let fetchMock: ReturnType<typeof vi.fn>

  beforeEach(() => {
    fetchMock = vi.fn()
    vi.stubGlobal('fetch', fetchMock)
    document.cookie.split(';').forEach((c) => {
      const name = c.split('=')[0].trim()
      if (name) document.cookie = `${name}=; expires=Thu, 01 Jan 1970 00:00:00 GMT`
    })
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('stageRestore uploads the archive as multipart/form-data', async () => {
    document.cookie = 'pipewright_csrf=tok1'
    fetchMock.mockResolvedValue(jsonResponse(200, { status: 'deferred', message: 'ok' }))
    const file = new File(['archive-bytes'], 'pw-backup-test.pwb')

    await stageRestore(file, { passphrase: 's3cret', adminPasswordPolicy: 'keep' })

    const [url, init] = fetchMock.mock.calls[0]
    expect(url).toBe('/api/backup/restore')
    expect(init.body).toBeInstanceOf(FormData)
    const form = init.body as FormData
    expect(form.get('file')).toBe(file)
    expect(form.get('passphrase')).toBe('s3cret')
    expect(form.get('adminPasswordPolicy')).toBe('keep')
    // boundary 由浏览器生成;wrapper 不能抢着写 application/json。
    expect((init.headers as Headers).get('Content-Type')).toBeNull()
    expect((init.headers as Headers).get('X-CSRF-Token')).toBe('tok1')
  })

  it('stageRestore omits the passphrase field when not provided', async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, { status: 'deferred', message: 'ok' }))
    await stageRestore(new File(['x'], 'a.pwb'), { adminPasswordPolicy: 'restore' })

    const form = fetchMock.mock.calls[0][1].body as FormData
    expect(form.get('passphrase')).toBeNull()
    expect(form.get('force')).toBeNull()
    // 策略必须始终随表单发送,后端不提供默认值。
    expect(form.get('adminPasswordPolicy')).toBe('restore')
  })

  it('stageRestoreFromCloud posts JSON source coordinates', async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, { status: 'restarting', message: 'ok' }))
    await stageRestoreFromCloud('prov-1', 'platform-backups/a.pwb', {
      passphrase: 'pw',
      adminPasswordPolicy: 'restore',
    })

    const [url, init] = fetchMock.mock.calls[0]
    expect(url).toBe('/api/backup/restore')
    expect((init.headers as Headers).get('Content-Type')).toBe('application/json')
    expect(JSON.parse(init.body as string)).toEqual({
      providerId: 'prov-1',
      objectKey: 'platform-backups/a.pwb',
      adminPasswordPolicy: 'restore',
      passphrase: 'pw',
    })
  })
})
