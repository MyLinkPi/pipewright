/**
 * 路由层标签页标题拼接。
 *
 * setDocumentTitle(part) → 「part · 后缀」;后缀默认产品名,集群启用后由
 * setAppTitleSuffix 换成节点名(传空/空白回退产品名),且立即重刷当前标题,
 * 不必等下一次导航。
 */
import { beforeEach, describe, expect, it } from 'vitest'
import { APP_TITLE, setAppTitleSuffix, setDocumentTitle } from './index'

describe('标签页标题', () => {
  beforeEach(() => {
    setAppTitleSuffix(undefined)
    setDocumentTitle(undefined)
  })

  it('未设置前缀时只显示产品名', () => {
    expect(document.title).toBe(APP_TITLE)
  })

  it('传前缀时拼成「前缀 · 产品名」', () => {
    setDocumentTitle('概览')
    expect(document.title).toBe(`概览 · ${APP_TITLE}`)
  })

  it('集群启用后换成节点名后缀,并立即重刷当前标题', () => {
    setDocumentTitle('概览')
    setAppTitleSuffix('node-a')
    expect(document.title).toBe('概览 · node-a')
  })

  it('后缀为空或空白时回退产品名', () => {
    setDocumentTitle('概览')
    setAppTitleSuffix('node-a')
    setAppTitleSuffix('   ')
    expect(document.title).toBe(`概览 · ${APP_TITLE}`)
  })
})
