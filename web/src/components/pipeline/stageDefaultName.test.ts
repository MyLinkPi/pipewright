/**
 * stageDefaultName.test.ts — 新增阶段默认名按类型生成(构建/部署/通知),不再清一色「阶段 {n}」。
 *
 * vitest 全局把 locale 钉在 zh-CN(src/test/setup.ts);跨语言去重用例临时切 en 后还原。
 */
import { describe, it, expect, afterEach } from 'vitest'
import { setLocale } from '../../i18n'
import type { PipelineStage } from '../../api/pipeline'
import { defaultStageName } from './stageDefaultName'

function stage(name: string, kind: PipelineStage['kind'] = 'custom'): PipelineStage {
  return { id: `stg_${name}_${Math.random().toString(36).slice(2, 6)}`, name, kind, jobs: [] }
}

afterEach(() => setLocale('zh-CN'))

describe('defaultStageName', () => {
  it('build/deploy/notify 首次添加用类型名,不带编号', () => {
    expect(defaultStageName('build', [stage('流水线源', 'source')])).toBe('构建')
    expect(defaultStageName('deploy', [stage('流水线源', 'source'), stage('构建', 'build')])).toBe('部署')
    expect(defaultStageName('notify', [])).toBe('通知')
  })

  it('与现有同名阶段去重后顺延编号(含后端种子的「构建」)', () => {
    const seeded = [stage('流水线源', 'source'), stage('构建', 'build')]
    expect(defaultStageName('build', seeded)).toBe('构建 2')
    expect(defaultStageName('build', [...seeded, stage('构建 2', 'build')])).toBe('构建 3')
  })

  it('编号补洞:缺「构建 2」时优先补上,而不是一路递增', () => {
    const stages = [stage('构建', 'build'), stage('构建 3', 'build')]
    expect(defaultStageName('build', stages)).toBe('构建 2')
  })

  it('用户自命名阶段不算占用类型名', () => {
    const stages = [stage('前端构建', 'build')]
    expect(defaultStageName('build', stages)).toBe('构建')
  })

  it('custom 维持全局序号「阶段 {n}」(n = 非源阶段数 + 1)', () => {
    const seeded = [stage('流水线源', 'source'), stage('构建', 'build')]
    expect(defaultStageName('custom', seeded)).toBe('阶段 2')
    expect(defaultStageName('custom', [...seeded, stage('构建 2', 'build')])).toBe('阶段 3')
  })

  it('英文界面:种子「构建」经 localizeName 展示为 Build,同样占住名字', () => {
    setLocale('en')
    const seeded = [stage('流水线源', 'source'), stage('构建', 'build')]
    expect(defaultStageName('build', seeded)).toBe('Build 2')
    expect(defaultStageName('deploy', seeded)).toBe('Deploy')
    expect(defaultStageName('custom', seeded)).toBe('Stage 2')
  })
})
