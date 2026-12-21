/**
 * Hook 调用记录的展示格式化工具(列表与详情抽屉共用)。
 * 全部为纯函数、locale 无关:时间用本地时区的固定 `YYYY-MM-DD HH:mm:ss` 排布,
 * 耗时/字节数用简写单位,便于表格内扫读与测试断言。
 */

import type { HookStatus } from '../../api/hooks'

/** epoch → 本地时间 `YYYY-MM-DD HH:mm:ss`;解析失败原样返回(后端异常值不吞)。 */
export function formatHookTime(iso: string | null | undefined): string {
  if (!iso) return '—'
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  const p = (n: number): string => String(n).padStart(2, '0')
  return (
    `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ` +
    `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
  )
}

/** 毫秒耗时:`350ms` / `2.4s` / `1m 12s`;null/undefined → `—`(进行中)。 */
export function formatHookDuration(ms: number | null | undefined): string {
  if (ms === null || ms === undefined || !Number.isFinite(ms)) return '—'
  if (ms < 1000) return `${Math.round(ms)}ms`
  const totalSec = ms / 1000
  if (totalSec < 60) return `${totalSec.toFixed(1)}s`
  const m = Math.floor(totalSec / 60)
  const s = Math.round(totalSec - m * 60)
  return s > 0 ? `${m}m ${s}s` : `${m}m`
}

/** 字节数:`0 B` / `512 B` / `2.0 KB` / `5.0 MB`(≥1 GB 继续进位)。 */
export function formatHookBytes(bytes: number | null | undefined): string {
  if (bytes === null || bytes === undefined || !Number.isFinite(bytes) || bytes < 0) return '—'
  if (bytes < 1024) return `${bytes} B`
  const units = ['KB', 'MB', 'GB', 'TB']
  let value = bytes / 1024
  let unit = 0
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024
    unit++
  }
  return `${value.toFixed(1)} ${units[unit]}`
}

/**
 * 状态 → 视觉分类。running/failed/success/partial_failed 直接映射既有
 * 状态 chip 的四色系;skipped/unknown 是 Hook 独有的中性灰系,
 * 由组件的 scoped 样式按同构 dot+label 结构渲染(不Colour-alone)。
 */
export type HookStatusTone = 'running' | 'success' | 'failed' | 'partial' | 'neutral'

export function hookStatusTone(status: HookStatus): HookStatusTone {
  switch (status) {
    case 'running':        return 'running'
    case 'success':        return 'success'
    case 'failed':         return 'failed'
    case 'partial_failed': return 'partial'
    default:               return 'neutral' // skipped / unknown
  }
}

/**
 * 估算文本占多少个中文字宽:全角字符记 1,其余记 0.55(拉丁字符的平均宽度)。
 * 只用于判断限宽省略的单元格要不要挂 title,不做精确排版测量。
 */
export function estimateTextUnits(text: string): number {
  let units = 0
  for (const ch of text) units += ch.charCodeAt(0) > 0x2e7f ? 1 : 0.55
  return units
}
