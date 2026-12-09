/**
 * 数据库复制/同步 API 客户端回归:端点形状、JSON body 与 ID 编码。
 */
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { createDBCopy, listDBCopies, syncDBCopy, deleteDBCopy } from './dbCopy'

function jsonResponse(status: number, body: unknown, ok = status < 400): Response {
  return {
    status,
    ok,
    headers: new Headers({ 'content-type': 'application/json' }),
    json: async () => body,
    text: async () => JSON.stringify(body),
  } as unknown as Response
}

describe('dbCopy api client', () => {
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

  it('createDBCopy POSTs the copy pair and table selection as JSON', async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, { id: 'dbc-1', status: 'running' }))
    await createDBCopy({
      sourceInstanceId: 'src', sourceDatabase: 'app',
      targetInstanceId: 'tgt', targetDatabase: 'app_copy', tables: ['users'],
    })

    const [url, init] = fetchMock.mock.calls[0]
    expect(url).toBe('/api/db-copies')
    expect(init.method).toBe('POST')
    expect(JSON.parse(init.body as string)).toEqual({
      sourceInstanceId: 'src', sourceDatabase: 'app',
      targetInstanceId: 'tgt', targetDatabase: 'app_copy', tables: ['users'],
    })
  })

  it('listDBCopies returns the array body directly', async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, [{ id: 'dbc-1', status: 'completed' }]))
    const jobs = await listDBCopies()
    expect(fetchMock.mock.calls[0][0]).toBe('/api/db-copies')
    expect(jobs).toHaveLength(1)
    expect(jobs[0].id).toBe('dbc-1')
  })

  it('syncDBCopy POSTs to the /sync sub-resource with encoded id', async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, { id: 'dbc/1', status: 'running' }))
    await syncDBCopy('dbc/1')
    const [url, init] = fetchMock.mock.calls[0]
    expect(url).toBe('/api/db-copies/dbc%2F1/sync')
    expect(init.method).toBe('POST')
  })

  it('deleteDBCopy issues DELETE on the record', async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, { ok: true }))
    await deleteDBCopy('dbc-2')
    const [url, init] = fetchMock.mock.calls[0]
    expect(url).toBe('/api/db-copies/dbc-2')
    expect(init.method).toBe('DELETE')
  })
})