/**
 * stageDefaultName.ts — 新增阶段的默认名:按阶段类型取名,而不是清一色「阶段 {n}」。
 *
 * build/deploy/notify 用类型名(构建/部署/通知)作基底,与现有阶段名去重后顺延编号
 * (构建 → 构建 2 → 构建 3 …)。去重比较基于 localizeName 后的**展示名**:后端种子
 * 阶段存的是中文「构建」,英文界面展示为 Build,同样占住 Build 这个名字,不会生成
 * 第二个裸 Build。custom 无类型语义,维持全局序号「阶段 {n}」(序号 = 非源阶段数 + 1,
 * 表示该阶段在流水线中的位置)。
 */
import { t } from '../../i18n'
import type { PipelineStage, StageKind } from '../../api/pipeline'
import { localizeName } from '../../lib/pipelineLabels'

const KIND_BASE_KEY: Partial<Record<StageKind, string>> = {
  build:  'pipelineCanvas.stageBuild',
  deploy: 'pipelineCanvas.stageDeploy',
  notify: 'pipelineCanvas.stageNotify',
}

/** 生成 kind 类型新阶段的默认名(去重规则见文件头注释)。 */
export function defaultStageName(kind: StageKind, stages: PipelineStage[]): string {
  const baseKey = KIND_BASE_KEY[kind]
  if (!baseKey) {
    const n = stages.filter((s) => s.kind !== 'source').length + 1
    return t('pipelineCanvas.stageDefaultN', { n })
  }
  const base = t(baseKey)
  const taken = new Set(stages.map((s) => localizeName(s.name)))
  if (!taken.has(base)) return base
  for (let n = 2; ; n++) {
    const candidate = t('pipelineCanvas.stageNumberedN', { name: base, n })
    if (!taken.has(candidate)) return candidate
  }
}
