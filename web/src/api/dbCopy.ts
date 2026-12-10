/**
 * Database copy & sync API(功能长在 /databases 页的复制页签)。
 *
 * 复制 = 源库 → 新库(同/跨实例,同引擎);同步 = 对已有复制对重新全量同步
 * (清空目标库后按源库重建)。异步任务:创建/同步立即返回 running 记录,前端轮询。
 */

import { http } from './http'

export interface DBCopyJob {
  id: string
  sourceInstanceId: string
  sourceDatabase: string
  targetInstanceId: string
  targetDatabase: string
  /** 空 = 整库;非空 = 仅这些基表(MySQL 裸名;PG schema.name)。 */
  tables: string[]
  status: string // running|completed|failed
  phase: string // preparing|clearing|dumping|replaying(终态空)
  error: string
  createdAt: string
  finishedAt: string
}

export interface DBCopyInput {
  sourceInstanceId: string
  sourceDatabase: string
  targetInstanceId: string
  targetDatabase: string
  tables?: string[]
  /** 目标库已存在时清空重建(前端危险确认后置 true;未确认由后端返回 dbcopy_target_exists)。 */
  overwrite?: boolean
}

export async function createDBCopy(input: DBCopyInput): Promise<DBCopyJob> {
  return http.post<DBCopyJob>('/api/db-copies', input)
}

export async function listDBCopies(): Promise<DBCopyJob[]> {
  return http.get<DBCopyJob[]>('/api/db-copies')
}

export async function getDBCopy(id: string): Promise<DBCopyJob> {
  return http.get<DBCopyJob>(`/api/db-copies/${encodeURIComponent(id)}`)
}

export async function syncDBCopy(id: string): Promise<DBCopyJob> {
  return http.post<DBCopyJob>(`/api/db-copies/${encodeURIComponent(id)}/sync`)
}

export async function deleteDBCopy(id: string): Promise<void> {
  await http.delete(`/api/db-copies/${encodeURIComponent(id)}`)
}