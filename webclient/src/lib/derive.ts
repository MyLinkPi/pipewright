// 纯函数:把状态快照派生为界面文案/行数据(可单测,不依赖 Vue)。
import type {
  EasyTierLink,
  ProxyRoute,
  StatusSnapshot,
} from '../api/types'
import { latency, orDash } from './format'
import { normalizeCIDR } from './validate'

export type ConnectionState =
  | 'service-down'
  | 'not-configured'
  | 'connecting'
  | 'connected'
  | 'disconnected'

export function connectionState(
  snap: StatusSnapshot | null,
  offline: boolean,
): ConnectionState {
  if (offline || !snap) return 'service-down'
  if (!snap.configured) return 'not-configured'
  if (snap.supervisor.running && snap.easytier && snap.easytier.selfIp !== '') {
    return 'connected'
  }
  if (snap.enabled) return 'connecting'
  return 'disconnected'
}

export interface StateMeta {
  label: string
  tone: 'ok' | 'warn' | 'idle'
  hint: string
}

export function stateMeta(state: ConnectionState, snap: StatusSnapshot | null): StateMeta {
  switch (state) {
    case 'service-down':
      return {
        label: '服务未运行',
        tone: 'warn',
        hint: '后台服务未安装或未启动；安装后组网随系统启动',
      }
    case 'not-configured':
      return {
        label: '未配置',
        tone: 'warn',
        hint: '导入平台导出配置，或在「连接参数」逐项填写',
      }
    case 'connected':
      return {
        label: '已连接',
        tone: 'ok',
        hint: `虚拟 IP ${orDash(snap?.easytier?.selfIp ?? '')}`,
      }
    case 'connecting':
      return {
        label: '连接中…',
        tone: 'idle',
        hint: firstHint(snap) ?? '正在打洞/连接对端',
      }
    default:
      return {
        label: '已断开',
        tone: 'idle',
        hint: '配置保留；可点「连接」恢复',
      }
  }
}

function firstHint(snap: StatusSnapshot | null): string | undefined {
  if (!snap) return undefined
  if (snap.binaries.corePath === '') return '等待 EasyTier 二进制就位'
  if (snap.easytier?.err) return snap.easytier.err
  if (snap.supervisor.lastErr) return snap.supervisor.lastErr
  return undefined
}

export type PrimaryActionKind =
  | 'install-service'
  | 'import'
  | 'connect'
  | 'disconnect'

export interface PrimaryAction {
  kind: PrimaryActionKind
  label: string
}

export function primaryAction(state: ConnectionState): PrimaryAction {
  switch (state) {
    case 'service-down':
      return { kind: 'install-service', label: '安装并启动服务' }
    case 'not-configured':
      return { kind: 'import', label: '导入配置' }
    case 'connected':
      return { kind: 'disconnect', label: '断开' }
    default:
      return { kind: 'connect', label: '连接' }
  }
}

export interface PeerRow {
  key: string
  virtualIp: string
  hostname: string
  latency: string
  kind: string
  version: string
}

export function peerRows(links: EasyTierLink[] | undefined): PeerRow[] {
  return (links ?? []).map((link) => ({
    key: link.peerId || `${link.virtualIp}-${link.hostname}`,
    virtualIp: orDash(link.virtualIp),
    hostname: orDash(link.hostname),
    latency: latency(link.latencyMs),
    kind: link.relay ? `中继${link.relayVia ? ` via ${link.relayVia}` : ''}` : `直连 ${orDash(link.tunnel)}`,
    version: orDash(link.version),
  }))
}

export interface RouteRow {
  cidr: string
  gateway: string
  backups: number
  enabled: boolean
}

export function routeRows(snap: StatusSnapshot | null): RouteRow[] {
  const enabled = new Set((snap?.routes ?? []).map((cidr) => normalizeCIDR(cidr) ?? cidr.trim()))
  const byCIDR = new Map<string, ProxyRoute>()
  for (const route of snap?.easytier?.proxyRoutes ?? []) {
    byCIDR.set(normalizeCIDR(route.cidr) ?? route.cidr, route)
  }
  const rows: RouteRow[] = []
  const seen = new Set<string>()
  for (const raw of snap?.easytier?.proxyCidrs ?? []) {
    // EasyTier 把 /32 主机路由输出成裸 IP:补全成 CIDR,否则勾选后保存会被判非法。
    const cidr = normalizeCIDR(raw) ?? raw
    if (seen.has(cidr)) continue
    seen.add(cidr)
    const route = byCIDR.get(cidr)
    const label = route
      ? `${orDash(route.viaName)}(${orDash(route.viaIp)})`
      : '—'
    rows.push({
      cidr,
      gateway: label,
      backups: route && route.vias.length > 1 ? route.vias.length - 1 : 0,
      enabled: enabled.has(cidr),
    })
  }
  return rows
}

export function enabledRouteSet(snap: StatusSnapshot | null): Set<string> {
  return new Set(snap?.routes ?? [])
}
