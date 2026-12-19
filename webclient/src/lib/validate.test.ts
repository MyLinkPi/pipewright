import { describe, expect, it } from 'vitest'
import {
  isCIDR,
  isIP,
  isPeerAddress,
  normalizeCIDR,
  routeConflict,
  validateGroups,
  validateProxies,
  validateRoutes,
  validateSecGroups,
  validateVirtualIP,
} from './validate'

describe('isIP', () => {
  it('接受合法 IPv4 与 IPv6', () => {
    expect(isIP('127.0.0.1')).toBe(true)
    expect(isIP('10.126.14.2')).toBe(true)
    expect(isIP('::1')).toBe(true)
  })

  it('拒绝越界/畸形地址', () => {
    expect(isIP('256.1.1.1')).toBe(false)
    expect(isIP('1.2.3')).toBe(false)
    expect(isIP('abc')).toBe(false)
    expect(isIP('')).toBe(false)
  })
})

describe('isCIDR', () => {
  it('接受合法 CIDR', () => {
    expect(isCIDR('192.168.30.0/24')).toBe(true)
    expect(isCIDR('10.0.0.0/8')).toBe(true)
    expect(isCIDR('fd00::/64')).toBe(true)
  })

  it('拒绝非法 CIDR', () => {
    expect(isCIDR('192.168.30.0')).toBe(false)
    expect(isCIDR('192.168.30.0/33')).toBe(false)
    expect(isCIDR('300.1.0.0/16')).toBe(false)
  })
})

describe('isPeerAddress', () => {
  it('接受协议前缀与裸 host:port', () => {
    expect(isPeerAddress('tcp://1.2.3.4:11010')).toBe(true)
    expect(isPeerAddress('ws://peer.example:11011')).toBe(true)
    expect(isPeerAddress('1.2.3.4:11010')).toBe(true)
  })

  it('拒绝空值与未知协议', () => {
    expect(isPeerAddress('')).toBe(false)
    expect(isPeerAddress('http://x')).toBe(false)
    expect(isPeerAddress('peer')).toBe(false)
  })
})

describe('validateVirtualIP', () => {
  it('空值表示自动分配', () => {
    expect(validateVirtualIP('')).toBeNull()
    expect(validateVirtualIP('10.126.14.9')).toBeNull()
    expect(validateVirtualIP('999.1.1.1')).toContain('不是合法地址')
  })
})

describe('validateRoutes', () => {
  it('跳过空行并校验每一项', () => {
    expect(validateRoutes(['', '  '])).toBeNull()
    expect(validateRoutes(['10.0.0.0/8'])).toBeNull()
    expect(validateRoutes(['10.0.0.0/8', 'bad'])).toContain('bad')
  })
})

describe('normalizeCIDR', () => {
  it('裸 IP 补全为 /32(IPv6 为 /128),CIDR 原样返回', () => {
    expect(normalizeCIDR('192.168.69.6')).toBe('192.168.69.6/32')
    expect(normalizeCIDR(' fd00::1 ')).toBe('fd00::1/128')
    expect(normalizeCIDR('192.168.30.0/24')).toBe('192.168.30.0/24')
    expect(normalizeCIDR('fd00::/64')).toBe('fd00::/64')
  })

  it('非法值返回 null', () => {
    expect(normalizeCIDR('')).toBeNull()
    expect(normalizeCIDR('bad')).toBeNull()
    expect(normalizeCIDR('192.168.30.0/33')).toBeNull()
    expect(normalizeCIDR('300.1.0.0/16')).toBeNull()
  })
})

describe('routeConflict', () => {
  it('包含关系(大网段覆盖小网段/主机路由)判为重叠', () => {
    expect(routeConflict('192.168.69.6', ['192.168.64.0/21'])).toBe('192.168.64.0/21')
    expect(routeConflict('192.168.64.0/21', ['192.168.69.6/32'])).toBe('192.168.69.6/32')
    expect(routeConflict('10.0.0.0/8', ['10.1.0.0/16'])).toBe('10.1.0.0/16')
  })

  it('相邻/不相交网段不重叠', () => {
    expect(routeConflict('192.168.63.0/24', ['192.168.64.0/21'])).toBeNull()
    expect(routeConflict('192.168.72.0/24', ['192.168.64.0/21'])).toBeNull()
    expect(routeConflict('192.168.1.0/24', ['192.168.2.0/24'])).toBeNull()
  })

  it('同一网段自身不计;不同地址族不比较;非法输入不误判', () => {
    expect(routeConflict('10.0.0.0/8', ['10.0.0.0/8'])).toBeNull()
    expect(routeConflict('10.0.0.0/8', ['fd00::/64'])).toBeNull()
    expect(routeConflict('bad', ['10.0.0.0/8'])).toBeNull()
    expect(routeConflict('10.0.0.0/8', ['bad'])).toBeNull()
  })

  it('IPv6 重叠同样识别', () => {
    expect(routeConflict('fd00::1', ['fd00::/64'])).toBe('fd00::/64')
    expect(routeConflict('fd00:1::/64', ['fd00::/64'])).toBeNull()
  })
})

describe('validateProxies', () => {
  it('端口必须唯一且范围合法', () => {
    expect(validateProxies(false, 1080, [{ port: 1081, exitNodes: [] }])).toBeNull()
    expect(validateProxies(false, 1080, [{ port: 0, exitNodes: [] }])).toContain('超出范围')
    expect(
      validateProxies(false, 1080, [
        { port: 1081, exitNodes: [] },
        { port: 1081, exitNodes: [] },
      ]),
    ).toContain('重复')
  })

  it('启用主代理时端口不得与其冲突', () => {
    expect(validateProxies(true, 1080, [{ port: 1080, exitNodes: [] }])).toContain('冲突')
    expect(validateProxies(false, 1080, [{ port: 1080, exitNodes: [] }])).toBeNull()
  })

  it('出口节点必须是合法 IP', () => {
    expect(validateProxies(false, 1080, [{ port: 1081, exitNodes: ['10.0.0.1'] }])).toBeNull()
    expect(validateProxies(false, 1080, [{ port: 1081, exitNodes: ['bad'] }])).toContain('不是合法 IP')
  })
})

describe('validateSecGroups', () => {
  it('三段必填', () => {
    expect(
      validateSecGroups([{ regionId: 'cn-hangzhou', securityGroupId: 'sg-1', description: 'pw' }]),
    ).toBeNull()
    expect(
      validateSecGroups([{ regionId: 'cn-hangzhou', securityGroupId: '', description: 'pw' }]),
    ).toContain('三段')
  })
})

describe('validateGroups', () => {
  it('新组必须填密钥;已有已存密钥的组可留空', () => {
    expect(validateGroups([{ name: 'admin', secret: 'admin-pw', hasSecret: false }])).toBeNull()
    expect(validateGroups([{ name: 'admin', secret: '', hasSecret: true }])).toBeNull()
    expect(validateGroups([{ name: 'dev', secret: '', hasSecret: false }])).toContain(
      '组「dev」缺少组密钥',
    )
  })

  it('空行跳过;缺组名、组名含空白或超长、密钥过短均报错', () => {
    expect(validateGroups([{ name: '  ', secret: '', hasSecret: false }])).toBeNull()
    expect(validateGroups([{ name: '', secret: 'admin-pw', hasSecret: false }])).toContain('组名')
    expect(validateGroups([{ name: 'ad min', secret: 'admin-pw', hasSecret: false }])).toContain('不合法')
    expect(validateGroups([{ name: 'a'.repeat(65), secret: 'admin-pw', hasSecret: false }])).toContain('不合法')
    expect(validateGroups([{ name: 'admin', secret: 'abc', hasSecret: false }])).toContain('至少 4 个字符')
  })
})
