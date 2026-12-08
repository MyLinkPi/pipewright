/**
 * 数据库实例备份恢复 API 客户端回归:本地上传恢复必须是 multipart,
 * 与平台恢复同因(误用 JSON 会把 FormData 序列化成 "{}")。
 */
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { restoreDBBackupUpload, setDBBackupConfig } from './dbBackup'

function jsonResponse(status: number, body: unknown, ok = status < 400): Response {
  return {
    status,
    ok,
    headers: new Headers({ 'content-type': 'application/json' }),
    json: async () => body,
    text: async () => JSON.stringify(body),
  } as unknown as Response
}

describe('dbBackup api client', () => {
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

  it('restoreDBBackupUpload sends the dump as multipart/form-data', async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, { ok: true }))
    const file = new File(['INSERT INTO t VALUES (1);'], 'dump.sql')

    await restoreDBBackupUpload('postgres', 'inst-1', file)

    const [url, init] = fetchMock.mock.calls[0]
    expect(url).toBe('/api/db-instances/inst-1/restore')
    expect(init.body).toBeInstanceOf(FormData)
    expect((init.body as FormData).get('file')).toBe(file)
    expect((init.headers as Headers).get('Content-Type')).toBeNull()
  })

  it('restoreDBBackupUpload targets the redis instance group for redis backups', async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, { ok: true }))
    await restoreDBBackupUpload('redis', 'inst-2', new File(['x'], 'dump.rdb'))

    expect(fetchMock.mock.calls[0][0]).toBe('/api/redis-instances/inst-2/restore')
  })

  it('setDBBackupConfig sends the compression choice in the PUT body', async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, {}))
    await setDBBackupConfig('mysql', 'inst-3', { intervalHours: 0, retention: 7, compression: 'zstd' })

    const [url, init] = fetchMock.mock.calls[0]
    expect(url).toBe('/api/db-instances/inst-3/backup-config')
    expect(init.method).toBe('PUT')
    expect(JSON.parse(init.body as string)).toMatchObject({ intervalHours: 0, retention: 7, compression: 'zstd' })
  })
})
