import { describe, expect, it } from 'vitest'
import type { ConfigView, StatusSnapshot } from '../api/types'
import {
  aliyunDraft,
  buildAliyunPatch,
  buildEasytierPatch,
  buildJoinPatch,
  buildRoutesPatch,
  buildSocksPatch,
  describeConfig,
  groupRowsDraft,
  joinDraft,
  socksDraft,
  type JoinDraft,
  type SocksDraft,
} from './configDraft'

function view(): ConfigView {
  return {
    enabled: true,
    join: {
      networkName: 'net-a',
      hasSecret: true,
      hasCredential: false,
      secureMode: true,
      peers: ['tcp://1.2.3.4:11010'],
      virtualIp: '',
      hostname: 'host-a',
      relayOnly: false,
      groups: ['admin'],
      groupSecrets: [
        { name: 'admin', hasSecret: true },
        { name: 'guest', hasSecret: true },
      ],
    },
    routes: ['10.0.0.0/8'],
    socks5: { enabled: true, port: 1080, exitNodes: ['10.126.14.2'] },
    proxies: [{ port: 1081, exitNodes: ['10.126.14.2'] }],
    easytier: { binDir: '', rpcAddr: '127.0.0.1:15889' },
    aliyun: {
      accessKeyId: 'LTAI-xxxx',
      hasSecret: true,
      groups: [{ regionId: 'cn-hangzhou', securityGroupId: 'sg-1', description: 'pw' }],
    },
  }
}

describe('buildJoinPatch', () => {
  it('未修改时为空补丁', () => {
    const base = joinDraft(view().join)
    expect(buildJoinPatch({ ...base, peers: [...base.peers] }, base)).toEqual({})
  })

  it('只提交变更字段', () => {
    const base = joinDraft(view().join)
    const draft: JoinDraft = { ...base, hostname: 'host-b', peers: [...base.peers] }
    expect(buildJoinPatch(draft, base)).toEqual({ hostname: 'host-b' })
  })

  it('对端地址增删按数组提交且过滤空行', () => {
    const base = joinDraft(view().join)
    const draft: JoinDraft = { ...base, peers: ['tcp://1.2.3.4:11010', 'tcp://5.6.7.8:11010', '  '] }
    expect(buildJoinPatch(draft, base)).toEqual({
      peers: ['tcp://1.2.3.4:11010', 'tcp://5.6.7.8:11010'],
    })
  })

  it('密钥/凭据只写:留空不提交,填写才提交', () => {
    const base = joinDraft(view().join)
    expect(buildJoinPatch({ ...base, networkSecret: '' }, base)).toEqual({})
    expect(buildJoinPatch({ ...base, networkSecret: 's3cret' }, base)).toEqual({ networkSecret: 's3cret' })
    expect(buildJoinPatch({ ...base, credential: 'cred' }, base)).toEqual({ credential: 'cred' })
  })

  it('中转模式翻转才提交,未变不提交', () => {
    const base = joinDraft(view().join)
    expect(buildJoinPatch({ ...base, relayOnly: false }, base)).toEqual({})
    expect(buildJoinPatch({ ...base, relayOnly: true }, base)).toEqual({ relayOnly: true })
  })

  it('身份组:行集或成员变化才提交,未变不提交', () => {
    const base = joinDraft(view().join)
    expect(
      buildJoinPatch({ ...base, groups: base.groups.map((g) => ({ ...g })) }, base),
    ).toEqual({})
    // 打开 guest 的「本机加入」:所属组与已知组密钥一起提交。
    const joined = base.groups.map((g) => (g.name === 'guest' ? { ...g, member: true } : { ...g }))
    expect(buildJoinPatch({ ...base, groups: joined }, base)).toEqual({
      groups: ['admin', 'guest'],
      groupSecrets: [
        { name: 'admin', secret: '' },
        { name: 'guest', secret: '' },
      ],
    })
  })

  it('身份组:密钥留空保持已存,填写才随行提交', () => {
    const base = joinDraft(view().join)
    const typed = base.groups.map((g) => (g.name === 'guest' ? { ...g, secret: ' guest-pw ' } : { ...g }))
    expect(buildJoinPatch({ ...base, groups: typed }, base)).toEqual({
      groups: ['admin'],
      groupSecrets: [
        { name: 'admin', secret: '' },
        { name: 'guest', secret: 'guest-pw' },
      ],
    })
  })
})

describe('groupRowsDraft', () => {
  it('已知组每行一条,所属组标记为加入', () => {
    expect(
      groupRowsDraft(
        ['admin'],
        [
          { name: 'admin', hasSecret: true },
          { name: 'guest', hasSecret: true },
        ],
      ),
    ).toEqual([
      { name: 'admin', secret: '', member: true },
      { name: 'guest', secret: '', member: false },
    ])
  })

  it('所属组没有密钥行时补一行便于修正', () => {
    expect(groupRowsDraft(['orphan'], [])).toEqual([{ name: 'orphan', secret: '', member: true }])
  })
})

describe('buildEasytierPatch', () => {
  it('只提交变化的目录/RPC', () => {
    const base = { binDir: '', rpcAddr: '127.0.0.1:15889' }
    expect(buildEasytierPatch(base, base)).toEqual({})
    expect(buildEasytierPatch({ binDir: '/opt/bin', rpcAddr: base.rpcAddr }, base)).toEqual({
      easytierBinDir: '/opt/bin',
    })
  })
})

describe('buildRoutesPatch', () => {
  it('未变化不提交;变化时提交清理后的列表', () => {
    expect(buildRoutesPatch(['10.0.0.0/8'], ['10.0.0.0/8'])).toEqual({})
    expect(buildRoutesPatch(['10.0.0.0/8', ' 192.168.1.0/24 '], ['10.0.0.0/8'])).toEqual({
      routes: ['10.0.0.0/8', '192.168.1.0/24'],
    })
    expect(buildRoutesPatch([''], ['10.0.0.0/8'])).toEqual({ routes: [] })
  })
})

describe('buildSocksPatch', () => {
  it('只提交变化字段', () => {
    const base: SocksDraft = { enabled: true, port: 1080, exitNodes: ['10.126.14.2'] }
    const baseProxies = [{ port: 1081, exitNodes: ['10.126.14.2'] }]
    expect(
      buildSocksPatch({ ...base, exitNodes: [...base.exitNodes] }, [...baseProxies], base, baseProxies),
    ).toEqual({})
    expect(
      buildSocksPatch({ ...base, port: 1082 }, [...baseProxies], base, baseProxies),
    ).toEqual({ socks5Port: 1082 })
    expect(
      buildSocksPatch({ ...base, exitNodes: [...base.exitNodes] }, [{ port: 1082, exitNodes: [] }], base, baseProxies),
    ).toEqual({ socks5Proxies: [{ port: 1082, exitNodes: [] }] })
  })
})

describe('buildAliyunPatch', () => {
  it('SK 留空不提交;AK/组变化才提交', () => {
    const base = aliyunDraft(view().aliyun)
    expect(buildAliyunPatch({ ...base, groups: base.groups.map((g) => ({ ...g })) }, base)).toEqual({})
    const draft = {
      accessKeyId: 'LTAI-new',
      accessKeySecret: 'sk',
      groups: [{ regionId: 'cn-shanghai', securityGroupId: 'sg-2', description: 'pw2' }],
    }
    expect(buildAliyunPatch(draft, base)).toEqual({
      aliyunAccessKeyId: 'LTAI-new',
      aliyunAccessKeySecret: 'sk',
      aliyunGroups: [{ regionId: 'cn-shanghai', securityGroupId: 'sg-2', description: 'pw2' }],
    })
    expect(buildAliyunPatch({ ...base, accessKeySecret: '' }, base)).toEqual({})
  })
})

describe('describeConfig', () => {
  it('区分配置虚拟 IP 与实际虚拟 IP', () => {
    const snap: StatusSnapshot = {
      configured: true,
      enabled: true,
      join: {
        networkName: 'net-a',
        hasSecret: true,
        hasCredential: false,
        secureMode: true,
        peers: [],
        virtualIp: '',
        hostname: 'actual-host',
        groups: [],
      },
      routes: ['10.0.0.0/8'],
      socks5: { enabled: true, port: 1080, exitNodes: [] },
      proxies: [],
      supervisor: { running: true, lastErr: '', restarts: 0, startedAt: '', adopted: false },
      easytier: {
        ok: true,
        err: '',
        selfIp: '10.126.14.9',
        hostname: 'actual-host',
        version: '',
        links: [],
        proxyCidrs: [],
        proxyRoutes: [],
      },
      binaries: { corePath: '/bin/core', cliPath: '', version: 'v2.6.4', downloading: false, lastErr: '' },
      service: { runningAs: 'service', pid: 1 },
      clientVersion: 'v1.6.7',
      clientPath: '',
      securityGroup: {
        configured: false,
        accessKeyId: '',
        hasSecret: false,
        groups: [],
        lastIp: '',
        lastRun: '',
        lastErr: '',
        results: [],
      },
    }
    const rows = describeConfig(view(), snap)
    const vip = rows.find((r) => r.key === 'virtualIp')
    expect(vip?.configured).toContain('自动分配')
    expect(vip?.actual).toBe('10.126.14.9')
    const host = rows.find((r) => r.key === 'hostname')
    expect(host?.configured).toBe('host-a')
    expect(host?.actual).toBe('actual-host')
  })

  it('身份组行回显组名,并如实说明配置是否随连接下发', () => {
    const snap: StatusSnapshot = {
      configured: true,
      enabled: true,
      join: {
        networkName: 'net-a',
        hasSecret: true,
        hasCredential: false,
        secureMode: true,
        peers: [],
        virtualIp: '',
        hostname: 'actual-host',
        groups: ['admin'],
      },
      routes: [],
      socks5: { enabled: false, port: 0, exitNodes: [] },
      proxies: [],
      supervisor: { running: true, lastErr: '', restarts: 0, startedAt: '', adopted: false },
      easytier: null,
      binaries: { corePath: '', cliPath: '', version: '', downloading: false, lastErr: '' },
      service: { runningAs: 'service', pid: 1 },
      clientVersion: 'v1.6.7',
      clientPath: '',
      securityGroup: {
        configured: false,
        accessKeyId: '',
        hasSecret: false,
        groups: [],
        lastIp: '',
        lastRun: '',
        lastErr: '',
        results: [],
      },
    }
    const rows = describeConfig(view(), snap)
    const groups = rows.find((r) => r.key === 'groups')
    expect(groups?.configured).toBe('admin')
    expect(groups?.actual).toBe('已随连接配置下发')
    expect(describeConfig(view(), { ...snap, enabled: false }).find((r) => r.key === 'groups')?.actual).toBe(
      '未连接（连接后生效）',
    )
    // 未加入任何组:不夸大状态。
    const none = view()
    none.join.groups = []
    const noGroups = { ...snap, join: { ...snap.join, groups: [] } }
    expect(describeConfig(none, noGroups).find((r) => r.key === 'groups')?.configured).toBe('未加入任何组')
    expect(describeConfig(none, noGroups).find((r) => r.key === 'groups')?.actual).toBe('—')
  })
})

describe('socksDraft', () => {
  it('复制出口数组避免共享引用', () => {
    const source = { enabled: true, port: 1080, exitNodes: ['10.0.0.1'] }
    const draft = socksDraft(source)
    draft.exitNodes.push('10.0.0.2')
    expect(source.exitNodes).toHaveLength(1)
  })
})
