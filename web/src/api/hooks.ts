/**
 * Hooks API — aligns to the frozen Hook 调用记录 contract.
 *
 * GET /api/projects/{id}/hooks?type=&status=&runId=&before=&limit=
 *   → { items: HookSummary[], nextBefore: string | null }
 * GET /api/projects/{id}/hooks/{invocationId}
 *   → { item: HookDetail, children: HookSummary[] }
 *
 * Errors use the canonical { error: { code, message } } envelope (see http.ts).
 * `items` / `children` are always non-null in the parsed result: a backend that
 * omits them is normalized to [] so callers can iterate without guards.
 */

import { http } from './http'

// ─── Domain types ─────────────────────────────────────────────────────────────

/** 全量 Hook 类型枚举(冻结契约;新增须与后端同步)。 */
export type HookType =
  | 'webhook.receive'
  | 'stage.post'
  | 'stage.notify'
  | 'run.terminal.dispatch'
  | 'run.notify'
  | 'notification.delivery'
  | 'run.pr_status'
  | 'run.chain'
  | 'run.diagnose'
  | 'deploy.diagnose'
  | 'approval.gate'
  | 'approval.notify'
  | 'mesh.trigger'
  | 'mesh.shared_build'

/** Hook 调用状态枚举(冻结契约)。 */
export type HookStatus =
  | 'running'
  | 'success'
  | 'failed'
  | 'partial_failed'
  | 'skipped'
  | 'unknown'

export const HOOK_TYPES: readonly HookType[] = [
  'webhook.receive',
  'stage.post',
  'stage.notify',
  'run.terminal.dispatch',
  'run.notify',
  'notification.delivery',
  'run.pr_status',
  'run.chain',
  'run.diagnose',
  'deploy.diagnose',
  'approval.gate',
  'approval.notify',
  'mesh.trigger',
  'mesh.shared_build',
]

export const HOOK_STATUSES: readonly HookStatus[] = [
  'running',
  'success',
  'failed',
  'partial_failed',
  'skipped',
  'unknown',
]

/** 列表/子调用共用的摘要条目。 */
export interface HookSummary {
  id: string
  /** 父调用 id(子调用才有;根调用为 null)。 */
  parentId: string | null
  /** 关联运行 id(可空:如 webhook 校验失败尚未建 run)。 */
  runId: string | null
  stageId: string | null
  stageName: string | null
  jobId: string | null
  type: HookType
  status: HookStatus
  correlationId: string | null
  attempt: number
  /** 结构化上下文(阶段/运行元信息等,后端产出;前端只读展示)。 */
  context: Record<string, unknown>
  /** 失败原因(成功时为 null/空)。 */
  error: string | null
  startedAt: string
  finishedAt: string | null
  durationMs: number | null
  /** 原始请求体字节数(截断前)。 */
  rawBodySize: number
  /** 请求体超过保存上限被截断时为 true。 */
  rawBodyTruncated: boolean
  /** 处理结果码,仅后端写明了结果时下发:webhook.receive 为 accepted / duplicate / no_branch_match …
   *  (失败时为错误码 unauthorized / webhook_token_not_found / internal);其它类型为显式跳过的原因。 */
  outcome?: string
  /** 仅 webhook.receive:触发分支与提交。 */
  webhook?: HookWebhookSummary
}

/** webhook.receive 的触发引用;完整 response 只在详情下发。 */
export interface HookWebhookSummary {
  branch?: string
  commit?: string
}

/** 详情 = 摘要 + 请求/响应/原始体。headers 等敏感字段由后端脱敏后才下发。 */
export interface HookDetail extends HookSummary {
  request: Record<string, unknown>
  response: Record<string, unknown>
  /** 文本型请求体(后端可直接还原为文本时有值)。 */
  rawBodyText?: string
  /** 二进制/超大请求体的 Base64 编码(与 rawBodyText 互斥或互补)。 */
  rawBodyBase64?: string
  /** 原始体的编码标识(如 utf-8 / binary)。 */
  rawBodyEncoding: string
}

export interface HookListResult {
  items: HookSummary[]
  /** 稳定游标:下一页取「更早」记录的 before 值;null = 没有更早数据。 */
  nextBefore: string | null
}

export interface HookDetailResult {
  item: HookDetail
  children: HookSummary[]
}

export interface ListHooksParams {
  type?: string
  status?: string
  runId?: string
  /** 稳定游标翻页:取早于该游标的记录。 */
  before?: string
  limit?: number
}

// ─── API functions ────────────────────────────────────────────────────────────

export async function listHooks(
  projectId: string,
  params: ListHooksParams = {},
): Promise<HookListResult> {
  const qs = new URLSearchParams()
  if (params.type) qs.set('type', params.type)
  if (params.status) qs.set('status', params.status)
  const runId = params.runId?.trim()
  if (runId) qs.set('runId', runId)
  if (params.before) qs.set('before', params.before)
  if (params.limit !== undefined) qs.set('limit', String(params.limit))
  const q = qs.toString()
  const res = await http.get<Partial<HookListResult>>(
    `/api/projects/${projectId}/hooks${q ? `?${q}` : ''}`,
  )
  return {
    items: Array.isArray(res.items) ? res.items : [],
    nextBefore: typeof res.nextBefore === 'string' ? res.nextBefore : null,
  }
}

export async function getHook(
  projectId: string,
  invocationId: string,
): Promise<HookDetailResult> {
  const res = await http.get<Partial<HookDetailResult>>(
    `/api/projects/${projectId}/hooks/${encodeURIComponent(invocationId)}`,
  )
  return {
    // 契约保证 item 必在;异常响应交由调用方按 HttpError/渲染兜底处理。
    item: res.item as HookDetail,
    children: Array.isArray(res.children) ? res.children : [],
  }
}
