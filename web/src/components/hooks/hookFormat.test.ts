/**
 * hookFormat 展示格式化工具回归:耗时 / 字节数 / 时间 / 状态视觉分类 / 文本宽度估算。
 * 时间用本地 Date 构造,断言与实现同一时区,保持确定性。
 */
import { describe, it, expect } from 'vitest'
import { formatHookTime, formatHookDuration, formatHookBytes, hookStatusTone, estimateTextUnits } from './hookFormat'

describe('formatHookDuration', () => {
  it('formats sub-second values as ms', () => {
    expect(formatHookDuration(0)).toBe('0ms')
    expect(formatHookDuration(350)).toBe('350ms')
    expect(formatHookDuration(999)).toBe('999ms')
  })
  it('formats seconds with one decimal below a minute', () => {
    expect(formatHookDuration(1000)).toBe('1.0s')
    expect(formatHookDuration(2400)).toBe('2.4s')
    expect(formatHookDuration(59500)).toBe('59.5s')
  })
  it('formats minutes and seconds above a minute', () => {
    expect(formatHookDuration(72000)).toBe('1m 12s')
    expect(formatHookDuration(60000)).toBe('1m')
    expect(formatHookDuration(125000)).toBe('2m 5s')
  })
  it('renders null/undefined/non-finite as the unavailable placeholder', () => {
    expect(formatHookDuration(null)).toBe('—')
    expect(formatHookDuration(undefined)).toBe('—')
    expect(formatHookDuration(Number.NaN)).toBe('—')
  })
})

describe('formatHookBytes', () => {
  it('formats sub-KB values in bytes', () => {
    expect(formatHookBytes(0)).toBe('0 B')
    expect(formatHookBytes(512)).toBe('512 B')
    expect(formatHookBytes(1023)).toBe('1023 B')
  })
  it('scales KB/MB/GB with one decimal', () => {
    expect(formatHookBytes(1024)).toBe('1.0 KB')
    expect(formatHookBytes(2048)).toBe('2.0 KB')
    expect(formatHookBytes(5 * 1024 * 1024)).toBe('5.0 MB')
    expect(formatHookBytes(1536 * 1024 * 1024)).toBe('1.5 GB')
  })
  it('renders null/negative as the unavailable placeholder', () => {
    expect(formatHookBytes(null)).toBe('—')
    expect(formatHookBytes(-1)).toBe('—')
  })
})

describe('formatHookTime', () => {
  it('formats ISO timestamps as local YYYY-MM-DD HH:mm:ss', () => {
    // 同一时区内构造与断言,避免依赖运行环境的 TZ。
    const d = new Date(2026, 0, 2, 15, 4, 5)
    expect(formatHookTime(d.toISOString())).toBe('2026-01-02 15:04:05')
  })
  it('pads single-digit months, days, hours', () => {
    const d = new Date(2026, 2, 5, 7, 8, 9)
    expect(formatHookTime(d.toISOString())).toBe('2026-03-05 07:08:09')
  })
  it('returns the placeholder for null and passes through unparseable strings', () => {
    expect(formatHookTime(null)).toBe('—')
    expect(formatHookTime('')).toBe('—')
    expect(formatHookTime('not-a-date')).toBe('not-a-date')
  })
})

describe('hookStatusTone', () => {
  it('maps contract statuses onto the four-tone chip vocabulary', () => {
    expect(hookStatusTone('running')).toBe('running')
    expect(hookStatusTone('success')).toBe('success')
    expect(hookStatusTone('failed')).toBe('failed')
    expect(hookStatusTone('partial_failed')).toBe('partial')
  })
  it('maps skipped/unknown onto the neutral tone', () => {
    expect(hookStatusTone('skipped')).toBe('neutral')
    expect(hookStatusTone('unknown')).toBe('neutral')
  })
})

describe('estimateTextUnits', () => {
  it('counts full-width characters as 1 unit and the rest as 0.55', () => {
    expect(estimateTextUnits('已触发运行')).toBe(5)
    expect(estimateTextUnits('no_enabled_targets')).toBeCloseTo(18 * 0.55)
    expect(estimateTextUnits('AI 未配置,无法生成诊断')).toBeCloseTo(4 * 0.55 + 9)
  })
})
