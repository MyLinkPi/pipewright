import { describe, it, expect, afterEach } from 'vitest'
import { defineComponent, h, nextTick, ref } from 'vue'
import { mount } from '@vue/test-utils'
import {
  computeMasonryLayout,
  masonryColumns,
  sortMasonryItems,
  useMasonryLayout,
  type MasonryItem,
} from './useMasonryLayout'

const item = (key: string, height: number, span = 1): MasonryItem => ({ key, height, span })

describe('masonryColumns', () => {
  it('matches auto-fill minmax(280px, 1fr) column counts', () => {
    expect(masonryColumns(1200).columns).toBe(4)
    expect(masonryColumns(900).columns).toBe(3)
    expect(masonryColumns(600).columns).toBe(2)
    expect(masonryColumns(400).columns).toBe(1)
    // 窄于最小列宽时单列占满(等价 CSS min(280px, 100%))。
    expect(masonryColumns(200).columns).toBe(1)
    expect(masonryColumns(200).columnWidth).toBe(200)
    expect(masonryColumns(0).columns).toBe(0)
  })
})

describe('computeMasonryLayout', () => {
  const threeCols = 896 // 3 columns of exactly 288px + 2 gaps of 16px

  it('packs single-column cards into the shortest column', () => {
    const out = computeMasonryLayout(
      [item('a', 500), item('b', 100), item('c', 100), item('d', 100)],
      threeCols,
    )
    expect(out.columns).toBe(3)
    expect(Math.round(out.columnWidth)).toBe(288)
    expect(out.positions.a).toMatchObject({ left: 0, top: 0, width: 288 })
    expect(out.positions.b).toMatchObject({ left: 304, top: 0, width: 288 })
    expect(out.positions.c).toMatchObject({ left: 608, top: 0, width: 288 })
    // d 进最矮列(b/c 列 116px < a 列 516px),并列取最左 b 列。
    expect(out.positions.d.left).toBe(304)
    expect(out.positions.d.top).toBe(116)
    // 容器高度 = 最高列内容底(500),不含末尾 gap。
    expect(out.height).toBe(500)
  })

  it('places a 2-column card in the adjacent pair with the lowest top', () => {
    const out = computeMasonryLayout([item('a', 100), item('wide', 200, 2)], threeCols)
    // pair(1,2) top=0 优于 pair(0,1) top=116。
    expect(out.positions.wide).toMatchObject({ left: 304, top: 0, width: 592 })
    expect(out.height).toBe(200)
  })

  it('prefers the fuller pair on equal tops so the free column stays open', () => {
    const out = computeMasonryLayout(
      [item('a', 100), item('b', 100), item('wide', 100, 2), item('c', 50)],
      threeCols,
    )
    // a/b 占了前两列(顶 116),wide 两对都 top=116 时选已填满的 pair(0,1) 而不是 pair(1,2),
    // 让第 3 列从 y=0 留给后续单列卡 c。
    expect(out.positions.wide.left).toBe(0)
    expect(out.positions.wide.top).toBe(116)
    expect(out.positions.c).toMatchObject({ left: 608, top: 0 })
  })

  it('clamps wide cards to one column in single-column layouts', () => {
    const out = computeMasonryLayout([item('wide', 100, 2), item('a', 50)], 200)
    expect(out.columns).toBe(1)
    expect(out.positions.wide).toMatchObject({ left: 0, top: 0, width: 200 })
    expect(out.positions.a.top).toBe(116)
  })

  it('handles empty input', () => {
    const out = computeMasonryLayout([], 900)
    expect(out.positions).toEqual({})
    expect(out.height).toBe(0)
  })
})

describe('sortMasonryItems', () => {
  it('pins the local card first and sorts the rest by height descending', () => {
    const ordered = sortMasonryItems(
      [item('a', 100), item('local', 50), item('b', 300), item('c', 200)],
      'local',
    )
    expect(ordered.map((it) => it.key)).toEqual(['local', 'b', 'c', 'a'])
  })

  it('keeps original order for equal heights', () => {
    const ordered = sortMasonryItems([item('a', 100), item('b', 100), item('c', 100)])
    expect(ordered.map((it) => it.key)).toEqual(['a', 'b', 'c'])
  })
})

describe('useMasonryLayout (DOM integration)', () => {
  const origClientWidth = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'clientWidth')
  const origRect = HTMLElement.prototype.getBoundingClientRect

  afterEach(() => {
    if (origClientWidth) Object.defineProperty(HTMLElement.prototype, 'clientWidth', origClientWidth)
    HTMLElement.prototype.getBoundingClientRect = origRect
  })

  it('measures cards, assigns absolute positions and container height', async () => {
    const heights: Record<string, number> = { a: 100, b: 100, wide: 200, c: 50 }
    Object.defineProperty(HTMLElement.prototype, 'clientWidth', {
      configurable: true,
      get() {
        return this.classList?.contains('metrics-grid') ? 896 : 0
      },
    })
    HTMLElement.prototype.getBoundingClientRect = function () {
      const h = heights[(this as HTMLElement).dataset?.masonryKey ?? ''] ?? 100
      return { x: 0, y: 0, top: 0, left: 0, right: 0, bottom: h, width: 0, height: h, toJSON: () => ({}) } as DOMRect
    }

    const devices = [
      { key: 'a', wide: false },
      { key: 'b', wide: false },
      { key: 'wide', wide: true },
      { key: 'c', wide: false },
    ]
    const Harness = defineComponent({
      setup() {
        const el = ref<HTMLElement | null>(null)
        const layout = useMasonryLayout(el, { minColumnWidth: 280, gap: 16, pinKey: 'a' })
        return () =>
          h(
            'div',
            {
              ref: el,
              class: ['metrics-grid', { 'metrics-grid--masonry': layout.laidOut.value }],
              style: layout.laidOut.value ? { height: `${layout.height.value}px` } : undefined,
            },
            devices.map((d) =>
              h('div', {
                key: d.key,
                class: ['metrics-card', d.wide ? 'metrics-card--wide' : ''],
                'data-masonry-key': d.key,
                style: layout.cardStyle(d.key),
              }),
            ),
          )
      },
    })

    const w = mount(Harness)
    await nextTick()
    await nextTick()

    const grid = w.element as HTMLElement
    expect(grid.classList.contains('metrics-grid--masonry')).toBe(true)
    // pinKey=a 固定首位,其余按高度降序(wide 200 → b/c 100/50)。
    expect(grid.style.height).toBe('266px')

    const card = (key: string) =>
      grid.querySelector<HTMLElement>(`[data-masonry-key="${key}"]`)!
    expect(card('a').style.width).toBe('288px')
    expect(card('a').style.transform).toBe('translate3d(0px, 0px, 0)')
    // wide 卡宽 = 2 列 + gap;空网格下放入相邻两列(第 2/3 列)顶格。
    expect(card('wide').style.width).toBe('592px')
    expect(card('wide').style.transform).toBe('translate3d(304px, 0px, 0)')
    // b 进最矮的第 1 列(a 下方),c 随后进第 2 列(wide 下方)。
    expect(card('b').style.transform).toBe('translate3d(0px, 116px, 0)')
    expect(card('c').style.transform).toBe('translate3d(304px, 216px, 0)')

    w.unmount()
  })

  it('measures natural card heights on the first pass instead of Grid-stretched heights', async () => {
    const heights: Record<string, number> = { tall: 500, s1: 100, s2: 100, s3: 80 }
    Object.defineProperty(HTMLElement.prototype, 'clientWidth', {
      configurable: true,
      get() {
        return this.classList?.contains('metrics-grid') ? 896 : 0
      },
    })
    HTMLElement.prototype.getBoundingClientRect = function () {
      const el = this as HTMLElement
      const key = el.dataset?.masonryKey ?? ''
      // 未设置 align-self:start 时模拟 Grid 默认 stretch:同行矮卡被拉成最高卡的 500px。
      const h = el.style.alignSelf === 'start' ? (heights[key] ?? 100) : 500
      return { x: 0, y: 0, top: 0, left: 0, right: 0, bottom: h, width: 288, height: h, toJSON: () => ({}) } as DOMRect
    }

    const Harness = defineComponent({
      setup() {
        const el = ref<HTMLElement | null>(null)
        const layout = useMasonryLayout(el, { minColumnWidth: 280, gap: 16 })
        return () =>
          h(
            'div',
            {
              ref: el,
              class: ['metrics-grid', { 'metrics-grid--masonry': layout.laidOut.value }],
              style: layout.laidOut.value ? { height: `${layout.height.value}px` } : undefined,
            },
            Object.keys(heights).map((key) =>
              h('div', { key, class: 'metrics-card', 'data-masonry-key': key, style: layout.cardStyle(key) }),
            ),
          )
      },
    })

    const w = mount(Harness)
    await nextTick()
    await nextTick()

    const grid = w.element as HTMLElement
    const s3 = grid.querySelector<HTMLElement>('[data-masonry-key="s3"]')!
    expect(s3.style.alignSelf).toBe('start')
    // 自然高度下 tall/s1/s2 分列 0/1/2,s3 进最矮列 1 且 top = 100 + 16 = 116;
    // 若误量成拉伸高度 500,三列均到 516,s3 会落在 top = 516。
    expect(s3.style.transform).toBe('translate3d(304px, 116px, 0)')

    w.unmount()
  })

  it('observes card resize targets incrementally on mutation callbacks', async () => {
    const OriginalRO = globalThis.ResizeObserver
    class MockResizeObserver {
      static instances: MockResizeObserver[] = []
      observed = new Set<Element>()
      observeCalls: Element[] = []
      unobserveCalls: Element[] = []
      constructor(_cb: ResizeObserverCallback) {
        MockResizeObserver.instances.push(this)
      }
      observe(el: Element) {
        this.observed.add(el)
        this.observeCalls.push(el)
      }
      unobserve(el: Element) {
        this.observed.delete(el)
        this.unobserveCalls.push(el)
      }
      disconnect() {
        this.observed.clear()
      }
    }
    globalThis.ResizeObserver = MockResizeObserver as unknown as typeof ResizeObserver

    try {
      Object.defineProperty(HTMLElement.prototype, 'clientWidth', {
        configurable: true,
        get() {
          return this.classList?.contains('metrics-grid') ? 896 : 0
        },
      })
      const keys = ref(['a', 'b'])
      const selected = ref(false)
      const Harness = defineComponent({
        setup() {
          const el = ref<HTMLElement | null>(null)
          useMasonryLayout(el, { minColumnWidth: 280, gap: 16 })
          return () =>
            h(
              'div',
              { ref: el, class: 'metrics-grid' },
              keys.value.map((k) =>
                h('div', {
                  key: k,
                  class: ['metrics-card', { 'metrics-card--selected': selected.value }],
                  'data-masonry-key': k,
                }),
              ),
            )
        },
      })

      const w = mount(Harness)
      await nextTick()

      const cardRO = MockResizeObserver.instances.find((i) => i.observed.size === 2)!
      expect(cardRO).toBeDefined()
      const countFor = (key: string) =>
        cardRO.observeCalls.filter((el) => (el as HTMLElement).dataset.masonryKey === key).length

      // 纯 class 变化(子树 attribute)不应导致任何卡片被重复 observe。
      selected.value = true
      await nextTick()
      await new Promise((r) => setTimeout(r, 0))
      expect(countFor('a')).toBe(1)
      expect(countFor('b')).toBe(1)

      // 新增卡片 c 并移除卡片 b:只对新增卡片 observe、对移除卡片 unobserve。
      keys.value = ['a', 'c']
      await nextTick()
      await new Promise((r) => setTimeout(r, 0))
      expect(countFor('a')).toBe(1)
      expect(countFor('c')).toBe(1)
      expect(cardRO.unobserveCalls.map((el) => (el as HTMLElement).dataset.masonryKey)).toContain('b')

      w.unmount()
    } finally {
      if (OriginalRO) globalThis.ResizeObserver = OriginalRO
      else delete (globalThis as { ResizeObserver?: typeof ResizeObserver }).ResizeObserver
    }
  })
})
