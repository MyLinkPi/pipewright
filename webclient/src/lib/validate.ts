// 纯函数校验:前端即时提示,后端 config.Normalize 仍会兜底并返回更精确的错误。
import type { AliyunGroupConfig, ProxyConfig } from '../api/types'

export function isIP(value: string): boolean {
  const v = value.trim()
  if (v === '') return false
  if (v.includes(':')) {
    // 粗略 IPv6:十六进制/冒号/点/百分号,且至少两个冒号分组。
    return /^[0-9a-fA-F:.%]+$/.test(v) && v.split(':').length >= 3
  }
  const parts = v.split('.')
  if (parts.length !== 4) return false
  return parts.every((p) => /^\d{1,3}$/.test(p) && Number(p) <= 255)
}

export function isCIDR(value: string): boolean {
  const v = value.trim()
  if (v === '') return false
  const pieces = v.split('/')
  if (pieces.length !== 2) return false
  const [addr, bits] = pieces
  if (!isIP(addr) || bits === '') return false
  const n = Number(bits)
  const max = addr.includes(':') ? 128 : 32
  return Number.isInteger(n) && n >= 0 && n <= max
}

// RouteNet 是网段解析结果:同族(bits 相同)才能比较,start/end 为闭区间地址值。
interface RouteNet {
  bits: 32 | 128
  start: bigint
  end: bigint
}

function ipv4ToBigInt(value: string): bigint | null {
  const parts = value.split('.')
  if (parts.length !== 4) return null
  let num = 0n
  for (const part of parts) {
    if (!/^\d{1,3}$/.test(part)) return null
    const octet = Number(part)
    if (octet > 255) return null
    num = (num << 8n) | BigInt(octet)
  }
  return num
}

function ipv6ToBigInt(value: string): bigint | null {
  let v = value.trim()
  if (!/^[0-9a-fA-F:.]+$/.test(v)) return null
  if (v.includes('.')) {
    // 内嵌 IPv4(如 ::ffff:192.168.0.1):换算成最后两组十六进制。
    const idx = v.lastIndexOf(':')
    const v4 = idx >= 0 ? ipv4ToBigInt(v.slice(idx + 1)) : null
    if (v4 === null) return null
    const high = ((v4 >> 16n) & 0xffffn).toString(16)
    const low = (v4 & 0xffffn).toString(16)
    v = `${v.slice(0, idx + 1)}${high}:${low}`
  }
  const halves = v.split('::')
  if (halves.length > 2) return null
  const parseGroups = (part: string): string[] | null => {
    if (part === '') return []
    const groups = part.split(':')
    return groups.every((g) => /^[0-9a-fA-F]{1,4}$/.test(g)) ? groups : null
  }
  const left = parseGroups(halves[0])
  const right = halves.length === 2 ? parseGroups(halves[1]) : []
  if (left === null || right === null) return null
  const given = left.length + right.length
  // 「::」至少压缩一组;无「::」时须恰好 8 组。
  if (halves.length === 2 ? given > 7 : given !== 8) return null
  const groups = [...left, ...new Array<string>(8 - given).fill('0'), ...right]
  let num = 0n
  for (const g of groups) num = (num << 16n) | BigInt(parseInt(g, 16))
  return num
}

function parseRouteNet(value: string): RouteNet | null {
  const v = value.trim()
  const pieces = v.split('/')
  if (pieces.length !== 2) return null
  const [addr, bitText] = pieces
  if (!/^\d{1,3}$/.test(bitText)) return null
  const bits = Number(bitText)
  const maxBits = addr.includes(':') ? 128 : 32
  if (bits > maxBits) return null
  const num = maxBits === 128 ? ipv6ToBigInt(addr) : ipv4ToBigInt(addr)
  if (num === null) return null
  const hostMask = (1n << BigInt(maxBits - bits)) - 1n
  const mask = ((1n << BigInt(maxBits)) - 1n) ^ hostMask
  const start = num & mask
  return { bits: maxBits, start, end: start | hostMask }
}

// normalizeCIDR 归一化网段写法:裸 IP 补全为 /32(IPv6 为 /128),已是合法 CIDR 时
// 原样返回;非法返回 null。EasyTier 路由表把 /32 主机路由输出成裸 IP(如 192.168.69.6),
// 直接存入 routes 会被后端 Normalize 判成非法 CIDR。
export function normalizeCIDR(value: string): string | null {
  const v = value.trim()
  if (v === '') return null
  const cidr = v.includes('/') ? v : `${v}/${v.includes(':') ? 128 : 32}`
  return parseRouteNet(cidr) === null ? null : cidr
}

// routeConflict 返回 selected 中与 candidate 重叠的第一个网段(归一化后比较;自身不计)。
// 重叠 = 同族且地址区间相交 —— 同时启用会让同一段地址经两个前缀路由,须二选一。
export function routeConflict(candidate: string, selected: string[]): string | null {
  const normalized = normalizeCIDR(candidate)
  const a = normalized === null ? null : parseRouteNet(normalized)
  if (a === null) return null
  for (const raw of selected) {
    const other = normalizeCIDR(raw)
    if (other === null || other === normalized) continue
    const b = parseRouteNet(other)
    if (b === null || b.bits !== a.bits) continue
    if (a.start <= b.end && b.start <= a.end) return other
  }
  return null
}

// isPeerAddress 接受 EasyTier 的 peer 形式(tcp://host:port、udp://、ws://、wss://、quic://)
// 或裸 host:port。
export function isPeerAddress(value: string): boolean {
  const v = value.trim()
  if (v === '') return false
  const matched = v.match(/^([a-zA-Z]+):\/\/(.+)$/)
  if (matched) {
    return /^(tcp|udp|ws|wss|quic)$/i.test(matched[1]) && matched[2].length > 0
  }
  return v.includes(':')
}

export function validateVirtualIP(value: string): string | null {
  const v = value.trim()
  if (v === '') return null // 空 = DHCP 自动分配
  return isIP(v) ? null : '虚拟 IP 不是合法地址(留空 = 自动分配)'
}

export function validatePeers(peers: string[]): string | null {
  for (const raw of peers) {
    const peer = raw.trim()
    if (peer === '') continue
    if (!isPeerAddress(peer)) {
      return `对端地址「${peer}」格式无效(形如 tcp://1.2.3.4:11010)`
    }
  }
  return null
}

export function validateRoutes(routes: string[]): string | null {
  for (const raw of routes) {
    const cidr = raw.trim()
    if (cidr === '') continue
    if (!isCIDR(cidr)) {
      return `网段「${cidr}」不是合法 CIDR(形如 192.168.30.0/24)`
    }
  }
  return null
}

export function validateProxies(
  socks5Enabled: boolean,
  socks5Port: number,
  proxies: ProxyConfig[],
): string | null {
  const seen = new Set<number>()
  for (const p of proxies) {
    if (!Number.isInteger(p.port) || p.port < 1 || p.port > 65535) {
      return `多出口代理端口 ${p.port} 超出范围(1-65535)`
    }
    if (seen.has(p.port)) return `多出口代理端口 ${p.port} 重复`
    if (socks5Enabled && p.port === socks5Port) {
      return `多出口代理端口 ${p.port} 与主 SOCKS5 端口冲突`
    }
    seen.add(p.port)
    for (const exit of p.exitNodes) {
      if (exit.trim() !== '' && !isIP(exit)) {
        return `代理 ${p.port} 的出口节点「${exit}」不是合法 IP`
      }
    }
  }
  if (socks5Enabled && (!Number.isInteger(socks5Port) || socks5Port < 1 || socks5Port > 65535)) {
    return `SOCKS5 端口 ${socks5Port} 超出范围(1-65535)`
  }
  return null
}

export function validateSecGroups(groups: AliyunGroupConfig[]): string | null {
  for (const g of groups) {
    const region = g.regionId.trim()
    const id = g.securityGroupId.trim()
    const desc = g.description.trim()
    if (region === '' || id === '' || desc === '') {
      return '安全组每行须填「地域 安全组ID 规则描述」三段'
    }
  }
  return null
}

/** 身份组行的校验输入:hasSecret = 该组已有已存密钥(密钥可留空保持)。 */
export interface GroupRowInput {
  name: string
  secret: string
  hasSecret: boolean
}

// validateGroups 与后端归一化同款规则:组名必填且不含空白、不超长;组密钥必填(已有
// 已存密钥的行可留空)且不少于 4 位。全空行跳过(保存时丢弃)。
export function validateGroups(rows: GroupRowInput[]): string | null {
  for (const row of rows) {
    const name = row.name.trim()
    const secret = row.secret.trim()
    if (name === '' && secret === '') continue
    if (name === '') return '身份组每行须填写组名'
    if (/\s/.test(name) || [...name].length > 64) {
      return `组名「${name}」不合法(不含空白,最多 64 个字符)`
    }
    if (secret === '' && !row.hasSecret) return `组「${name}」缺少组密钥`
    if (secret !== '' && [...secret].length < 4) return `组「${name}」的密钥至少 4 个字符`
  }
  return null
}
