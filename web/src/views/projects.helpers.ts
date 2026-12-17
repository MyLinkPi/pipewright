/**
 * projects.helpers.ts — 项目创建页的纯逻辑:仓库地址解析 + 「凭据被远端拒绝」提示分类。
 *
 * 抽离动机:这两件事都必须与后端 internal/gitauth.ParseRepoURL 同语义(先看 "://",
 * 再回退 SCP 风格 [user@]host:path),且直接决定用户看到的排障方向(换令牌 / 补公钥 /
 * 换凭据类型)。写在 .vue 里无法被 vitest 直接覆盖,故独立成模块。
 */
import type { CredentialType } from '../api/credentials'
import type { PurgeOptions, PurgePreview } from '../api/projects'

/** SSH 系凭据:走 SSH 传输层认证,只能配 ssh:// 或 git@host:path 地址。 */
const SSH_CRED_TYPES: readonly CredentialType[] = ['ssh_key', 'ssh_password']

/** 从仓库地址解析 host(http(s)/ssh scheme 或 git@host:path SCP 风格);解析不出返回空串。 */
export function repoHost(repoUrl: string): string {
  const s = repoUrl.trim()
  const schemeIdx = s.indexOf('://')
  if (schemeIdx > 0) {
    try {
      return new URL(s).hostname
    } catch {
      return ''
    }
  }
  // SCP 风格:冒号必须在首个斜杠之前(path 可含 /),与后端 scpLikeRe 同语义。
  const scp = s.match(/^(?:[^@/]+@)?([^/:]+):/)
  return scp ? scp[1] : ''
}

/** 仓库地址是否 SSH 协议:显式 ssh:// scheme,或无 scheme 的 [user@]host:path SCP 风格。 */
export function isSSHRepoUrl(repoUrl: string): boolean {
  const s = repoUrl.trim()
  const i = s.indexOf('://')
  if (i >= 0) return s.slice(0, i).toLowerCase() === 'ssh'
  return repoHost(s) !== ''
}

/**
 * credential_error 的提示分类。后端把「协议与凭据类型错配」(gitauth.ErrSchemeMismatch)
 * 与「服务端拒绝认证」都映射为 project.ErrCredentialError → HTTP code credential_error,
 * 前端只能靠 (地址协议 × 凭据类型) 自行区分:
 *
 *   unknown          地址解析不出 host → 无法定向,回退后端消息
 *   mismatchSshUrl   SSH 地址 + 令牌/密码凭据 → 该换凭据类型(或换 HTTPS 地址)
 *   mismatchHttpsUrl http(s) 地址 + SSH 凭据 → 该换凭据类型(或换 SSH 地址)
 *   ssh              SSH 地址 + SSH 凭据 → 公钥未登记 / 账号无仓库权限
 *   token            http(s) 地址 + 令牌凭据 → 令牌无效 / 账号无仓库权限
 */
export type CredentialRejectKind =
  | 'unknown'
  | 'mismatchSshUrl'
  | 'mismatchHttpsUrl'
  | 'ssh'
  | 'token'

/**
 * 按仓库地址协议与凭据类型分类凭据被拒原因。credType 缺省(凭据不在可选列表中)时
 * 只按地址协议给出 ssh/token 两类提示。
 */
export function classifyCredentialReject(
  repoUrl: string,
  credType?: CredentialType,
): CredentialRejectKind {
  if (!repoHost(repoUrl)) return 'unknown'
  const sshUrl = isSSHRepoUrl(repoUrl)
  if (!credType) return sshUrl ? 'ssh' : 'token'
  const sshCred = SSH_CRED_TYPES.includes(credType)
  if (sshUrl !== sshCred) return sshUrl ? 'mismatchSshUrl' : 'mismatchHttpsUrl'
  return sshUrl ? 'ssh' : 'token'
}

// ─── 删除项目的清理项 ────────────────────────────────────────────────────────────

/** 清理项 key;platform 为必清项(不可取消),其余默认不勾。 */
export type PurgeItemKey =
  | 'platform'
  | 'repoMirror'
  | 'services'
  | 'containers'
  | 'anonymousVolumes'
  | 'notifications'
  | 'artifacts'

/** 一条可勾选的清理项(纯数据,便于 vitest 覆盖)。 */
export interface PurgeItem {
  key: PurgeItemKey
  /** i18n key(projects.*)。 */
  labelKey: string
  /** 影响数量(0 = 展示用「无」)。 */
  count: number
  checked: boolean
  /** 必清项:恒 true,不可取消。 */
  locked: boolean
  /** 依赖的其它清理项 key(未勾依赖项时本项禁用);如 containers 依赖 services。 */
  requires?: PurgeItemKey
  /** 可选提示的 i18n key(如「部分服务被其它项目引用,将被跳过」)。 */
  hintKey?: string
}

/**
 * 由影响预览生成勾选项列表:
 *   - 平台数据恒存在、恒勾选且锁定;
 *   - 其余项默认不勾(用户主动选择),数量为 0 的项不展示(除镜像外恒展示);
 *   - 容器项声明 requires='services'(网关不能指向已删端点)。
 */
export function buildPurgeItems(pv: PurgePreview | null): PurgeItem[] {
  const platform: PurgeItem = {
    key: 'platform',
    labelKey: 'projects.purgeItemPlatform',
    count: pv?.platform.runs ?? 0,
    checked: true,
    locked: true,
  }
  if (!pv) return [platform]

  const items: PurgeItem[] = [platform]

  items.push({
    key: 'repoMirror',
    labelKey: 'projects.purgeItemRepoMirror',
    count: 1,
    checked: false,
    locked: false,
    hintKey: pv.repoMirror.shared ? 'projects.purgeMirrorShared' : undefined,
  })

  if (pv.services.length > 0) {
    const hasShared = pv.services.some((s) => !s.exclusive)
    items.push({
      key: 'services',
      labelKey: 'projects.purgeItemServices',
      count: pv.services.length,
      checked: false,
      locked: false,
      hintKey: hasShared ? 'projects.purgeSharedSkip' : undefined,
    })
  }

  if (pv.containers.length > 0) {
    items.push({
      key: 'containers',
      labelKey: 'projects.purgeItemContainers',
      count: pv.containers.length,
      checked: false,
      locked: false,
      requires: 'services',
      hintKey: 'projects.purgeRequiresServices',
    })
    items.push({
      key: 'anonymousVolumes',
      labelKey: 'projects.purgeItemAnonymousVolumes',
      // 匿名卷无法仅凭平台数据精确计数,这里展示涉及的容器数(随这些容器的删除一并清理)。
      count: pv.containers.length,
      checked: false,
      locked: false,
      requires: 'containers',
      hintKey: 'projects.purgeAnonymousVolumesHint',
    })
  }

  const notifyCount = pv.platform.routes + pv.platform.templates
  if (notifyCount > 0) {
    items.push({
      key: 'notifications',
      labelKey: 'projects.purgeItemNotifications',
      count: notifyCount,
      checked: false,
      locked: false,
    })
  }

  if (pv.platform.artifacts > 0) {
    items.push({
      key: 'artifacts',
      labelKey: 'projects.purgeItemArtifacts',
      count: pv.platform.artifacts,
      checked: false,
      locked: false,
    })
  }

  return items
}

/** 把勾选状态转成请求体;全未勾(除平台数据)时返回 undefined → 走后端 204 旧契约。 */
export function purgeOptionsFrom(checked: Partial<Record<PurgeItemKey, boolean>>): PurgeOptions | undefined {
  const opt: PurgeOptions = {
    repoMirror: !!checked.repoMirror,
    services: !!checked.services,
    containers: !!checked.containers,
    anonymousVolumes: !!checked.anonymousVolumes,
    notifications: !!checked.notifications,
    artifacts: !!checked.artifacts,
  }
  const any =
    opt.repoMirror || opt.services || opt.containers || opt.anonymousVolumes || opt.notifications || opt.artifacts
  return any ? opt : undefined
}
