/**
 * projects.helpers.test.ts — 仓库地址解析与「凭据被拒」提示分类的回归。
 *
 * 关键回归点:SSH 地址配了令牌凭据(或反之)时,后端返回的 code 也是 credential_error,
 * 前端必须提示「换凭据类型」而不是「轮换令牌 / 补登记公钥」——否则用户会在错误方向
 * 上反复排查(实测 Codeup SSH 场景)。
 */
import { describe, it, expect } from 'vitest'
import {
  repoHost,
  isSSHRepoUrl,
  classifyCredentialReject,
  buildPurgeItems,
  purgeOptionsFrom,
} from './projects.helpers'
import type { PurgePreview } from '../api/projects'

/** 一份最小的影响预览;按需覆盖字段。 */
function preview(over: Partial<PurgePreview> = {}): PurgePreview {
  return {
    projectId: 'p1',
    projectName: 'shop',
    platform: { pipelineConfigs: 1, runs: 3, deployTargets: 2, runLogs: 10, artifacts: 0, routes: 0, templates: 0 },
    repoMirror: { shared: false, sharedWith: [] },
    services: [],
    containers: [],
    warnings: [],
    ...over,
  }
}

describe('buildPurgeItems', () => {
  it('平台数据恒存在、恒勾选且锁定;其余项默认不勾', () => {
    const items = buildPurgeItems(preview())
    const platform = items.find((i) => i.key === 'platform')
    expect(platform).toBeDefined()
    expect(platform?.checked).toBe(true)
    expect(platform?.locked).toBe(true)
    expect(platform?.count).toBe(3)
    for (const item of items) {
      if (item.key !== 'platform') {
        expect(item.checked).toBe(false)
        expect(item.locked).toBe(false)
      }
    }
  })

  it('数量为 0 的项不展示(仅平台数据 + 镜像)', () => {
    const keys = buildPurgeItems(preview()).map((i) => i.key)
    expect(keys).toEqual(['platform', 'repoMirror'])
  })

  it('有服务/容器/通知/制品时展示对应项,容器依赖 services,匿名卷依赖 containers', () => {
    const items = buildPurgeItems(
      preview({
        platform: { pipelineConfigs: 1, runs: 1, deployTargets: 1, runLogs: 5, artifacts: 4, routes: 1, templates: 2 },
        services: [
          {
            id: 'svc-1',
            name: 'shop',
            fqdn: 'shop.example.com',
            exclusive: true,
            referencedBy: [],
            instanceCount: 1,
            containerCount: 1,
          },
        ],
        containers: [
          { serverId: 'srv-1', serverName: 'web-1', container: 'web-1', serviceId: 'svc-1', serviceName: 'shop.example.com' },
        ],
      }),
    )
    const byKey = Object.fromEntries(items.map((i) => [i.key, i]))
    expect(Object.keys(byKey).sort()).toEqual(
      ['anonymousVolumes', 'artifacts', 'containers', 'notifications', 'platform', 'repoMirror', 'services'].sort(),
    )
    expect(byKey.services.count).toBe(1)
    expect(byKey.containers.count).toBe(1)
    expect(byKey.containers.requires).toBe('services')
    expect(byKey.anonymousVolumes.count).toBe(1)
    expect(byKey.anonymousVolumes.requires).toBe('containers')
    expect(byKey.anonymousVolumes.hintKey).toBe('projects.purgeAnonymousVolumesHint')
    expect(byKey.notifications.count).toBe(3)
    expect(byKey.artifacts.count).toBe(4)
    expect(byKey.services.hintKey).toBeUndefined()
  })

  it('存在共用服务 / 共用镜像时给出提示 key', () => {
    const items = buildPurgeItems(
      preview({
        repoMirror: { shared: true, sharedWith: [{ id: 'p2', name: 'other' }] },
        services: [
          {
            id: 'svc-2',
            name: 'api',
            fqdn: 'api.example.com',
            exclusive: false,
            referencedBy: [{ id: 'p2', name: 'other' }],
            instanceCount: 1,
            containerCount: 1,
          },
        ],
      }),
    )
    const byKey = Object.fromEntries(items.map((i) => [i.key, i]))
    expect(byKey.repoMirror.hintKey).toBe('projects.purgeMirrorShared')
    expect(byKey.services.hintKey).toBe('projects.purgeSharedSkip')
  })

  it('预览缺失(加载失败)时只给必清的平台数据项', () => {
    const items = buildPurgeItems(null)
    expect(items).toHaveLength(1)
    expect(items[0].key).toBe('platform')
    expect(items[0].locked).toBe(true)
  })
})

describe('purgeOptionsFrom', () => {
  it('全未勾选时返回 undefined(走后端 204 旧契约,只删平台数据)', () => {
    expect(purgeOptionsFrom({})).toBeUndefined()
    expect(purgeOptionsFrom({ platform: true })).toBeUndefined()
  })

  it('有任一勾选时返回完整选项对象', () => {
    expect(purgeOptionsFrom({ services: true, containers: true })).toEqual({
      repoMirror: false,
      services: true,
      containers: true,
      anonymousVolumes: false,
      notifications: false,
      artifacts: false,
    })
  })

  it('勾选容器匿名卷时选项对象携带 anonymousVolumes', () => {
    expect(purgeOptionsFrom({ services: true, containers: true, anonymousVolumes: true })).toEqual({
      repoMirror: false,
      services: true,
      containers: true,
      anonymousVolumes: true,
      notifications: false,
      artifacts: false,
    })
  })
})

describe('repoHost', () => {
  it('解析 http(s)/ssh scheme 地址的 host(不含端口与用户段)', () => {
    expect(repoHost('https://gitee.com/a/b.git')).toBe('gitee.com')
    expect(repoHost('https://user:token@gitee.com/a/b.git')).toBe('gitee.com')
    expect(repoHost('https://gitee.com:8443/a/b.git')).toBe('gitee.com')
    expect(repoHost('ssh://git@gitee.com/a/b.git')).toBe('gitee.com')
  })

  it('解析 SCP 风格地址的 host(冒号在首个斜杠前)', () => {
    expect(repoHost('git@gitee.com:a/b.git')).toBe('gitee.com')
    expect(repoHost('gitee.com:a/b.git')).toBe('gitee.com')
    expect(repoHost('git@localhost:8080/x')).toBe('localhost')
  })

  it('解析不出 host 时返回空串(前后空白先裁剪)', () => {
    expect(repoHost('  git@gitee.com:a/b.git  ')).toBe('gitee.com')
    expect(repoHost('')).toBe('')
    expect(repoHost('gitee.com/a/b.git')).toBe('')
    expect(repoHost('https://')).toBe('')
  })
})

describe('isSSHRepoUrl', () => {
  it('ssh:// 与 SCP 风格均为 SSH', () => {
    expect(isSSHRepoUrl('ssh://git@gitee.com/a/b.git')).toBe(true)
    expect(isSSHRepoUrl('SSH://gitee.com/a/b.git')).toBe(true)
    expect(isSSHRepoUrl('git@gitee.com:a/b.git')).toBe(true)
  })

  it('http(s) 与不可解析地址不是 SSH', () => {
    expect(isSSHRepoUrl('https://gitee.com/a/b.git')).toBe(false)
    expect(isSSHRepoUrl('http://gitee.com/a/b.git')).toBe(false)
    expect(isSSHRepoUrl('git://gitee.com/a/b.git')).toBe(false)
    expect(isSSHRepoUrl('gitee.com/a/b.git')).toBe(false)
    expect(isSSHRepoUrl('')).toBe(false)
  })
})

describe('classifyCredentialReject', () => {
  it('host 解析不出 → unknown(回退后端消息)', () => {
    expect(classifyCredentialReject('', 'git_token')).toBe('unknown')
    expect(classifyCredentialReject('gitee.com/a/b.git', 'ssh_key')).toBe('unknown')
  })

  it('SSH 地址 + SSH 凭据 → ssh(提示补登记公钥/权限)', () => {
    expect(classifyCredentialReject('git@gitee.com:a/b.git', 'ssh_key')).toBe('ssh')
    expect(classifyCredentialReject('ssh://gitee.com/a/b.git', 'ssh_password')).toBe('ssh')
  })

  it('http(s) 地址 + 令牌凭据 → token(提示令牌/权限)', () => {
    expect(classifyCredentialReject('https://gitee.com/a/b.git', 'git_token')).toBe('token')
    expect(classifyCredentialReject('https://gitee.com/a/b.git', 'git_http')).toBe('token')
  })

  it('SSH 地址 + 令牌凭据 → mismatchSshUrl(协议错配,不是令牌失效)', () => {
    expect(classifyCredentialReject('git@gitee.com:a/b.git', 'git_token')).toBe('mismatchSshUrl')
    expect(classifyCredentialReject('git@codeup.aliyun.com:a/b.git', 'git_http')).toBe('mismatchSshUrl')
    expect(classifyCredentialReject('ssh://gitee.com/a/b.git', 'git_token')).toBe('mismatchSshUrl')
  })

  it('http(s) 地址 + SSH 凭据 → mismatchHttpsUrl', () => {
    expect(classifyCredentialReject('https://gitee.com/a/b.git', 'ssh_key')).toBe('mismatchHttpsUrl')
    expect(classifyCredentialReject('https://gitee.com/a/b.git', 'ssh_password')).toBe('mismatchHttpsUrl')
  })

  it('凭据类型未知时只按地址协议分类', () => {
    expect(classifyCredentialReject('git@gitee.com:a/b.git')).toBe('ssh')
    expect(classifyCredentialReject('https://gitee.com/a/b.git')).toBe('token')
    expect(classifyCredentialReject('git@gitee.com:a/b.git', undefined)).toBe('ssh')
  })
})
