/**
 * hooks API 客户端回归(冻结契约):
 *  - GET /api/projects/{id}/hooks 的查询串组装(空参数跳过、limit 序列化);
 *  - 契约规范化:items / children 缺失(null)时归一为 [],nextBefore 非字符串归 null;
 *  - GET /api/projects/{id}/hooks/{invocationId} 的路径编码。
 * 照 objectStores.test.ts 的 fetch stub 模式。
 */
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { listHooks, getHook, HOOK_TYPES, HOOK_STATUSES } from './hooks'

function jsonResponse(status: number, body: unknown, ok = status < 400): Response {
  return {
    status,
    ok,
    headers: new Headers({ 'content-type': 'application/json' }),
    json: async () => body,
    text: async () => JSON.stringify(body),
  } as unknown as Response
}

/** 相对 URL → 可断言的 searchParams(避免手写 +/%20 编码差异)。 */
function queryOf(url: string): URLSearchParams {
  return new URL(url, 'http://localhost').searchParams
}

describe('hooks api client', () => {
  let fetchMock: ReturnType<typeof vi.fn>

  beforeEach(() => {
    fetchMock = vi.fn()
    vi.stubGlobal('fetch', fetchMock)
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('listHooks GETs /api/projects/{id}/hooks without CSRF and normalizes the result', async () => {
    const page = {
      items: [{ id: 'inv-1', type: 'webhook.receive', status: 'success' }],
      nextBefore: 'cur-1',
    }
    fetchMock.mockResolvedValue(jsonResponse(200, page))
    const res = await listHooks('p1', { limit: 50 })
    expect(res).toEqual(page)
    const [url, init] = fetchMock.mock.calls[0]
    expect(url).toBe('/api/projects/p1/hooks?limit=50')
    expect(init.method).toBe('GET')
    expect((init.headers as Headers).get('X-CSRF-Token')).toBeNull()
  })

  it('listHooks omits empty filters and encodes provided ones', async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, { items: [], nextBefore: null }))
    await listHooks('p1', { type: 'stage.post', status: '', runId: '  ', before: 'cur 1', limit: 25 })
    const q = queryOf(fetchMock.mock.calls[0][0] as string)
    expect(q.get('type')).toBe('stage.post')
    expect(q.get('status')).toBeNull()
    expect(q.get('runId')).toBeNull()
    expect(q.get('before')).toBe('cur 1')
    expect(q.get('limit')).toBe('25')
  })

  it('listHooks without params issues a bare URL', async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, { items: [], nextBefore: null }))
    await listHooks('p1')
    expect(fetchMock.mock.calls[0][0]).toBe('/api/projects/p1/hooks')
  })

  it('listHooks normalizes a missing/null items and nextBefore to the contract shape', async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, {}))
    expect(await listHooks('p1')).toEqual({ items: [], nextBefore: null })
    fetchMock.mockResolvedValue(jsonResponse(200, { items: null, nextBefore: 42 }))
    const res = await listHooks('p1')
    expect(res.items).toEqual([])
    expect(res.nextBefore).toBeNull()
  })

  it('getHook GETs the encoded invocation path and defaults children to []', async () => {
    fetchMock.mockResolvedValue(jsonResponse(200, { item: { id: 'inv/1', type: 'run.chain', status: 'failed' }, children: null }))
    const res = await getHook('p1', 'inv/1')
    expect(fetchMock.mock.calls[0][0]).toBe('/api/projects/p1/hooks/inv%2F1')
    expect(res.item).toMatchObject({ id: 'inv/1' })
    expect(res.children).toEqual([])
  })

  it('exposes the frozen type/status enums for filter dropdowns', () => {
    expect(HOOK_TYPES).toContain('webhook.receive')
    expect(HOOK_TYPES).toContain('run.terminal.dispatch')
    expect(HOOK_TYPES).toContain('mesh.shared_build')
    expect(HOOK_TYPES).toHaveLength(14)
    expect(HOOK_STATUSES).toEqual(['running', 'success', 'failed', 'partial_failed', 'skipped', 'unknown'])
  })
})
