import { describe, it, expect } from 'vitest'
import {
  JOB_TYPE_SPECS,
  JOB_TYPE_OPTIONS,
  PICKABLE_TYPES,
  RUNNER_FIELD_KEY,
  getJobTypeSpec,
  jobTypeLabel,
  jobTypeAccent,
  groupedJobTypes,
  isScriptClassType,
  supportsRunnerField,
  schemaKeys,
  splitConfig,
} from './jobConfigSchema'

describe('jobConfigSchema', () => {
  it('exposes a typed spec for every dropdown option', () => {
    for (const opt of JOB_TYPE_OPTIONS) {
      const spec = getJobTypeSpec(opt.value)
      expect(spec, `spec for ${opt.value}`).not.toBeNull()
      expect(spec!.fields.length).toBeGreaterThan(0)
      expect(opt.label).toContain(spec!.label)
    }
  })

  it('returns null for an unknown type and falls back to the raw token label', () => {
    expect(getJobTypeSpec('totally_unknown')).toBeNull()
    expect(jobTypeLabel('totally_unknown')).toBe('totally_unknown')
    expect(jobTypeLabel('build_image')).toBe('构建')
  })

  it('every spec has a valid accent and category', () => {
    const accents = ['cyan', 'primary', 'green', 'amber', 'red', 'violet', 'neutral']
    for (const spec of Object.values(JOB_TYPE_SPECS)) {
      expect(accents, `${spec.type} accent`).toContain(spec.accent)
      expect(typeof spec.category).toBe('string')
    }
  })

  describe('groupedJobTypes', () => {
    it('covers every pickable type exactly once across groups', () => {
      const grouped = groupedJobTypes()
      const flat = grouped.flatMap((g) => g.specs.map((s) => s.type))
      expect(flat.slice().sort()).toEqual([...PICKABLE_TYPES].sort())
      expect(new Set(flat).size).toBe(PICKABLE_TYPES.length)
    })

    it('omits empty groups and keeps display order', () => {
      const grouped = groupedJobTypes()
      for (const g of grouped) expect(g.specs.length).toBeGreaterThan(0)
      // source group comes before custom group
      const ids = grouped.map((g) => g.id)
      expect(ids.indexOf('source')).toBeLessThan(ids.indexOf('custom'))
    })

    it('never lists the custom alias as a pickable type', () => {
      expect(PICKABLE_TYPES).not.toContain('custom')
    })
  })

  it('jobTypeAccent falls back to neutral for unknown types', () => {
    expect(jobTypeAccent('build_image')).toBe('primary')
    expect(jobTypeAccent('totally_unknown')).toBe('neutral')
  })

  it('every field key is unique within a type', () => {
    for (const spec of Object.values(JOB_TYPE_SPECS)) {
      const keys = spec.fields.map((f) => f.key)
      expect(new Set(keys).size, `duplicate key in ${spec.type}`).toBe(keys.length)
    }
  })

  it('select/credential fields are well-formed', () => {
    for (const spec of Object.values(JOB_TYPE_SPECS)) {
      for (const f of spec.fields) {
        if (f.kind === 'select') {
          expect(f.options && f.options.length > 0, `${spec.type}.${f.key} needs options`).toBe(
            true,
          )
        }
        if (f.kind === 'credential') {
          expect(
            typeof f.credentialType === 'string' ||
              Array.isArray(f.credentialType) ||
              f.credentialType === undefined,
          ).toBe(true)
        }
      }
    }
  })

  describe('build_image conditional fields', () => {
    const fields = JOB_TYPE_SPECS.build_image.fields

    function visible(config: Record<string, string>): string[] {
      return fields.filter((f) => !f.when || f.when(config)).map((f) => f.key)
    }

    it('shows Dockerfile fields by default (no model set)', () => {
      const keys = visible({})
      expect(keys).toContain('dockerfilePath')
      expect(keys).toContain('context')
      expect(keys).toContain('buildTarget')
      expect(keys).not.toContain('toolchainLanguage')
    })

    it('shows toolchain fields when model = toolchain', () => {
      const keys = visible({ buildModel: 'toolchain' })
      expect(keys).toContain('toolchainLanguage')
      expect(keys).toContain('buildCommand')
      expect(keys).not.toContain('dockerfilePath')
      expect(keys).not.toContain('buildTarget')
    })
  })

  describe('schemaKeys / splitConfig', () => {
    it('owns its declared keys', () => {
      const keys = schemaKeys('push_image')
      expect(keys.has('registry')).toBe(true)
      expect(keys.has('tag')).toBe(true)
      expect(keys.has('nonexistent')).toBe(false)
    })

    it('returns an empty key set for unknown types', () => {
      expect(schemaKeys('unknown').size).toBe(0)
    })

    it('splits owned keys out and keeps unknown keys as extras', () => {
      const config = { registry: 'r', tag: 'v1', myCustomFlag: 'x', another: 'y' }
      const { extras } = splitConfig('push_image', config)
      const extraKeys = extras.map(([k]) => k)
      expect(extraKeys).toEqual(['myCustomFlag', 'another'])
    })

    it('treats every key as an extra for an unknown type', () => {
      const config = { a: '1', b: '2' }
      const { extras } = splitConfig('unknown', config)
      expect(extras.map(([k]) => k)).toEqual(['a', 'b'])
    })
  })

  describe('runner 键归属(脚本类节点构建机选择 · FR-8-19)', () => {
    it('every script-class type owns runner (even without a declared RUNNER_FIELD)', () => {
      // templated 的字段清单是内联数组、不含 RUNNER_FIELD —— 靠 schemaKeys 强制登记兜底。
      expect(JOB_TYPE_SPECS.templated.fields.some((f) => f.key === RUNNER_FIELD_KEY)).toBe(false)
      for (const type of Object.keys(JOB_TYPE_SPECS)) {
        if (!isScriptClassType(type)) continue
        expect(schemaKeys(type).has(RUNNER_FIELD_KEY), `${type} owns runner`).toBe(true)
      }
    })

    it('templated 类型下 runner 不落入 extras(原始参数高级区)', () => {
      const { extras } = splitConfig('templated', {
        image: 'node:20',
        commandTemplate: 'npm run build',
        runner: 'server:srv-1',
      })
      expect(extras.map(([k]) => k)).not.toContain('runner')
      expect(extras.length).toBe(0)
    })

    it('build_image(镜像构建)owns runner:字段清单未声明,靠 supportsRunnerField 兜底', () => {
      // build_image 走镜像构建路径、不是脚本类,但同样由构建机执行 —— 抽屉有「构建机」区块,
      // 键归属必须跟上,否则 config.runner 落 extras、区块回显弹回「跟随项目默认」。
      expect(JOB_TYPE_SPECS.build_image.fields.some((f) => f.key === RUNNER_FIELD_KEY)).toBe(false)
      expect(schemaKeys('build_image').has(RUNNER_FIELD_KEY)).toBe(true)
      const { extras } = splitConfig('build_image', {
        dockerfilePath: 'Dockerfile',
        runner: 'server:srv-1',
      })
      expect(extras.map(([k]) => k)).not.toContain('runner')
    })

    it('supportsRunnerField: 脚本类 + build_image 为真,其余类型为假', () => {
      expect(supportsRunnerField('script')).toBe(true)
      expect(supportsRunnerField('build_nodejs')).toBe(true)
      expect(supportsRunnerField('templated')).toBe(true)
      expect(supportsRunnerField('build_image')).toBe(true)
      expect(supportsRunnerField('deploy_ssh')).toBe(false)
      expect(supportsRunnerField('deploy_static')).toBe(false)
      expect(supportsRunnerField('git_source')).toBe(false)
    })

    it('non-script types do not own runner', () => {
      expect(schemaKeys('deploy_ssh').has(RUNNER_FIELD_KEY)).toBe(false)
      expect(schemaKeys('git_source').has(RUNNER_FIELD_KEY)).toBe(false)
      const { extras } = splitConfig('deploy_ssh', { runner: 'server:srv-1' })
      expect(extras.map(([k]) => k)).toContain('runner')
    })
  })

  describe('部署 strategy 隐藏键(统一滚动部署后无用户语义)', () => {
    const DEPLOY_TYPES = ['deploy_ssh', 'deploy_frontend', 'deploy_container', 'deploy_static']

    it('部署类类型 owns strategy:存量节点 / YAML 携带的值不落「原始参数」extras', () => {
      for (const t of DEPLOY_TYPES) {
        expect(schemaKeys(t).has('strategy'), `${t} owns strategy`).toBe(true)
        const { extras } = splitConfig(t, { strategy: 'rolling' })
        expect(extras.map(([k]) => k), `${t} keeps strategy out of extras`).not.toContain('strategy')
      }
    })

    it('strategy 对所有部署类类型都是隐藏字段(when:false,不进常规字段循环)', () => {
      for (const t of DEPLOY_TYPES) {
        const f = JOB_TYPE_SPECS[t].fields.find((x) => x.key === 'strategy')
        expect(f, `${t} declares strategy hidden`).toBeTruthy()
        expect(f!.when!({ strategy: 'rolling' })).toBe(false)
      }
    })

    it('模板 defaultConfig 不再预填 strategy(新建节点不带死键)', () => {
      expect(JOB_TYPE_SPECS.deploy_static.defaultConfig?.strategy).toBeUndefined()
      expect(JOB_TYPE_SPECS.deploy_frontend.defaultConfig?.strategy).toBeUndefined()
    })

    it('非部署类型不 owns strategy(schema 未声明的键照旧进 extras 兜底)', () => {
      expect(schemaKeys('script').has('strategy')).toBe(false)
    })
  })

  describe('defaultConfig 键归属防护(模板预填键不得漏进「原始参数」高级区)', () => {
    it('容器部署节点新建时预填 restartPolicy=unless-stopped(容器默认重启策略)', () => {
      // 只影响新建节点:存量节点 config 为空仍是不设置(docker 默认 no),运行语义不变。
      // deploy_ssh(主机部署)无容器参数字段,不预填。
      expect(JOB_TYPE_SPECS.deploy_container.defaultConfig?.restartPolicy).toBe('unless-stopped')
      expect(JOB_TYPE_SPECS.deploy_ssh.defaultConfig?.restartPolicy).toBeUndefined()
    })

    it('every type: defaultConfig 的每个键都被 schemaKeys 拥有', () => {
      // 回归背景:deploy_static 曾预填 strategy 而 fields 未声明,新建节点即出现
      // 「高级 · 原始参数」噪音行。此断言把同类问题永久挡在测试层。
      for (const spec of Object.values(JOB_TYPE_SPECS)) {
        const owned = schemaKeys(spec.type)
        for (const [k] of Object.entries(spec.defaultConfig ?? {})) {
          expect(owned.has(k), `${spec.type} defaultConfig key "${k}" must be schema-owned`).toBe(true)
        }
      }
    })
  })

  describe('build cache fields (build cache · P0)', () => {
    // 脚本类节点(后端 isScriptJob 路径)都暴露 cachePaths/cacheKey 表单字段。
    const SCRIPT_CLASS = ['script', 'custom', 'build_frontend', 'build_backend', 'templated']

    it('script-class types expose cachePaths/cacheKey fields', () => {
      for (const t of SCRIPT_CLASS) {
        const keys = JOB_TYPE_SPECS[t].fields.map((f) => f.key)
        expect(keys, `${t} should offer cachePaths`).toContain('cachePaths')
        expect(keys, `${t} should offer cacheKey`).toContain('cacheKey')
      }
    })

    it('owns cache keys (not dropped as raw extras)', () => {
      for (const t of SCRIPT_CLASS) {
        const keys = schemaKeys(t)
        expect(keys.has('cachePaths'), `${t} owns cachePaths`).toBe(true)
        expect(keys.has('cacheKey'), `${t} owns cacheKey`).toBe(true)
        const { extras } = splitConfig(t, { cachePaths: 'node_modules', cacheKey: 'k' })
        expect(extras.length, `${t} keeps cache keys typed, not extras`).toBe(0)
      }
    })

    it('non-script types do not gain cache fields', () => {
      const keys = JOB_TYPE_SPECS.git_source.fields.map((f) => f.key)
      expect(keys).not.toContain('cachePaths')
    })
  })

  describe('deploy_container registry fields (docker login · registryUrl)', () => {
    const fields = JOB_TYPE_SPECS.deploy_container.fields

    it('exposes registryUrl ahead of the registry credential picker', () => {
      const keys = fields.map((f) => f.key)
      expect(keys).toContain('registryUrl')
      expect(keys.indexOf('registryUrl')).toBeLessThan(keys.indexOf('registryCredentialId'))
    })

    it('registryUrl is a monospace text field with a host[:port] placeholder and copy', () => {
      const f = fields.find((x) => x.key === 'registryUrl')!
      expect(f.kind).toBe('text')
      expect(f.monospace).toBe(true)
      expect(f.placeholder).toBe('registry.example.com:5000')
      expect(f.label.trim()).not.toBe('')
      expect(f.hint!.trim()).not.toBe('')
    })

    it('owns registryUrl so it stays typed instead of falling into raw extras', () => {
      expect(schemaKeys('deploy_container').has('registryUrl')).toBe(true)
      const { extras } = splitConfig('deploy_container', {
        registryUrl: 'registry.example.com:5000',
      })
      expect(extras.length).toBe(0)
    })

    it('never offers registryUrl on non-container types', () => {
      expect(schemaKeys('push_image').has('registryUrl')).toBe(false)
      expect(schemaKeys('deploy_ssh').has('registryUrl')).toBe(false)
    })
  })

  describe('deploy_container structured container params (cpu/memory/restart/env)', () => {
    const fields = JOB_TYPE_SPECS.deploy_container.fields
    const keys = fields.map((f) => f.key)

    it('exposes cpuLimit/memoryLimit/restartPolicy/envVars ahead of runArgs', () => {
      for (const k of ['cpuLimit', 'memoryLimit', 'restartPolicy', 'envVars']) {
        expect(keys).toContain(k)
        expect(keys.indexOf(k), `${k} before runArgs`).toBeLessThan(keys.indexOf('runArgs'))
      }
    })

    it('restartPolicy is a select with an empty "unset" first option', () => {
      const f = fields.find((x) => x.key === 'restartPolicy')!
      expect(f.kind).toBe('select')
      expect(f.options![0].value).toBe('')
    })

    it('envVars is a multiline field (one KEY=value per line)', () => {
      expect(fields.find((x) => x.key === 'envVars')!.kind).toBe('textarea')
    })

    it('exposes volumes (multiline, one mount per line) ahead of runArgs', () => {
      expect(keys).toContain('volumes')
      expect(keys.indexOf('volumes'), 'volumes before runArgs').toBeLessThan(keys.indexOf('runArgs'))
      expect(fields.find((x) => x.key === 'volumes')!.kind).toBe('textarea')
    })

    it('owns the new keys so they stay typed instead of falling into raw extras', () => {
      const { extras } = splitConfig('deploy_container', {
        cpuLimit: '1.0',
        memoryLimit: '512m',
        restartPolicy: 'always',
        envVars: 'KEY=value',
        volumes: '/var/lib/mysql',
      })
      expect(extras.length).toBe(0)
    })
  })

  describe('deploy_ssh restartCommand visibility (regression: tautological `when` removed)', () => {
    const field = JOB_TYPE_SPECS.deploy_ssh.fields.find((f) => f.key === 'restartCommand')!

    it('carries no conditional visibility', () => {
      expect(field.when).toBeUndefined()
    })

    it('stays visible for artifact and command deploy modes alike', () => {
      for (const deployMode of ['', 'artifact', 'command']) {
        const visible = !field.when || field.when({ deployMode })
        expect(visible, `restartCommand visible when deployMode='${deployMode}'`).toBe(true)
      }
    })
  })

  describe('oss_upload(OSS 上传节点)', () => {
    const spec = JOB_TYPE_SPECS.oss_upload

    it('可被选用且归入 deploy 分类', () => {
      expect(PICKABLE_TYPES).toContain('oss_upload')
      expect(spec.category).toBe('deploy')
    })

    it('声明 storageId / artifactJob / artifactName / prefix 四个字段', () => {
      expect(spec.fields.map((f) => f.key)).toEqual([
        'storageId',
        'artifactJob',
        'artifactName',
        'prefix',
      ])
      expect(spec.fields.find((f) => f.key === 'storageId')!.kind).toBe('objectStore')
      expect(spec.fields.find((f) => f.key === 'artifactJob')!.kind).toBe('producer')
    })

    it('未选产物来源节点时隐藏 artifactName', () => {
      const nameField = spec.fields.find((f) => f.key === 'artifactName')!
      expect(nameField.when!({})).toBe(false)
      expect(nameField.when!({ artifactJob: '构建' })).toBe(true)
    })

    it('其字段键归属 schema,不落入「原始参数」高级区', () => {
      const { extras } = splitConfig('oss_upload', {
        storageId: 'os-1',
        artifactJob: '构建',
        artifactName: 'app-*.jar',
        prefix: 'releases/{{runId}}',
      })
      expect(extras.length).toBe(0)
    })

    it('不是脚本类节点(无步骤构建器 / 构建机区块)', () => {
      expect(isScriptClassType('oss_upload')).toBe(false)
      expect(schemaKeys('oss_upload').has(RUNNER_FIELD_KEY)).toBe(false)
    })
  })

  describe('push_image(推送镜像节点)', () => {
    const spec = JOB_TYPE_SPECS.push_image

    it('可被选用且归入 build 分类', () => {
      expect(PICKABLE_TYPES).toContain('push_image')
      expect(spec.category).toBe('build')
    })

    it('声明 artifactJob / registry / imageName / tag / credentialId 五个字段', () => {
      expect(spec.fields.map((f) => f.key)).toEqual([
        'artifactJob',
        'registry',
        'imageName',
        'tag',
        'credentialId',
      ])
    })

    it('artifactJob 是 producer,限定同阶段 build_image', () => {
      const f = spec.fields.find((x) => x.key === 'artifactJob')!
      expect(f.kind).toBe('producer')
      expect(f.producerKinds).toEqual(['build_image'])
      expect(f.producerSameStage).toBe(true)
    })

    it('未选产物来源节点时隐藏目标覆盖字段', () => {
      for (const key of ['registry', 'imageName', 'tag', 'credentialId']) {
        const f = spec.fields.find((x) => x.key === key)!
        expect(f.when!({}), `${key} hidden without artifactJob`).toBe(false)
        expect(f.when!({ artifactJob: '构建镜像' }), `${key} shown with artifactJob`).toBe(true)
      }
    })

    it('其字段键归属 schema,不落入「原始参数」高级区', () => {
      const { extras } = splitConfig('push_image', {
        artifactJob: '构建镜像',
        registry: 'registry.cn-hangzhou.aliyuncs.com',
        imageName: 'org/app',
        tag: '{{commit}}',
        credentialId: 'cred-1',
      })
      expect(extras.length).toBe(0)
    })

    it('不是脚本类节点(无步骤构建器 / 构建机区块)', () => {
      expect(isScriptClassType('push_image')).toBe(false)
      expect(schemaKeys('push_image').has(RUNNER_FIELD_KEY)).toBe(false)
    })
  })
})
