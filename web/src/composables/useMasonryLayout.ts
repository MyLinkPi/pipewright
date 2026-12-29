import { onBeforeUnmount, ref, watch, type Ref } from 'vue'

/** 参与瀑布流排版的项(高度为当前最终宽度下的像素高度)。 */
export interface MasonryItem {
  key: string
  /** 占几列(1 或 2;窄容器会自动钳到 1)。 */
  span: number
  height: number
}

export interface MasonryPosition {
  left: number
  top: number
  width: number
}

export interface MasonryLayoutResult {
  positions: Record<string, MasonryPosition>
  height: number
  columns: number
  columnWidth: number
}

export interface MasonryOptions {
  minColumnWidth?: number
  gap?: number
  sortByHeight?: boolean
  pinKey?: string
}

/** 按可用宽度计算列数与每列宽度(与旧 CSS auto-fill minmax(min(280px,100%),1fr) 同口径)。 */
export function masonryColumns(
  width: number,
  minColumnWidth = 280,
  gap = 16,
): { columns: number; columnWidth: number } {
  if (width <= 0) return { columns: 0, columnWidth: 0 }
  const columns =
    width >= minColumnWidth ? Math.max(1, Math.floor((width + gap) / (minColumnWidth + gap))) : 1
  return { columns, columnWidth: (width - gap * (columns - 1)) / columns }
}

/**
 * 纯函数:把已排好序的项按最短列贪心打包为瀑布流位置。
 * 1 列卡放当前最矮列(并列取最左);2 列卡在相邻列对中优先选顶部最低的组合,
 * 顶部并列时选两列当前高度和更大的(填满已有内容、尽量把整列留给后续单列卡)。
 */
export function computeMasonryLayout(
  items: MasonryItem[],
  width: number,
  opts: MasonryOptions = {},
): MasonryLayoutResult {
  const minColumnWidth = opts.minColumnWidth ?? 280
  const gap = opts.gap ?? 16
  const { columns, columnWidth } = masonryColumns(width, minColumnWidth, gap)
  const positions: Record<string, MasonryPosition> = {}
  if (columns === 0) return { positions, height: 0, columns: 0, columnWidth: 0 }

  const colHeights = new Array<number>(columns).fill(0)
  const colLeft = (c: number) => c * (columnWidth + gap)

  for (const item of items) {
    const h = Math.max(0, item.height)
    const span = item.span >= 2 && columns >= 2 ? 2 : 1
    if (span === 2) {
      let bestCol = 0
      let bestTop = Number.POSITIVE_INFINITY
      let bestSum = Number.NEGATIVE_INFINITY
      for (let c = 0; c + 1 < columns; c++) {
        const top = Math.max(colHeights[c], colHeights[c + 1])
        const sum = colHeights[c] + colHeights[c + 1]
        if (top < bestTop - 1e-6 || (Math.abs(top - bestTop) <= 1e-6 && sum > bestSum)) {
          bestCol = c
          bestTop = top
          bestSum = sum
        }
      }
      positions[item.key] = {
        left: colLeft(bestCol),
        top: bestTop,
        width: columnWidth * 2 + gap,
      }
      const bottom = bestTop + h + gap
      colHeights[bestCol] = bottom
      colHeights[bestCol + 1] = bottom
    } else {
      let c = 0
      for (let i = 1; i < columns; i++) {
        if (colHeights[i] < colHeights[c] - 1e-6) c = i
      }
      const top = colHeights[c]
      positions[item.key] = { left: colLeft(c), top, width: columnWidth }
      colHeights[c] = top + h + gap
    }
  }

  const maxBottom = Math.max(...colHeights)
  return {
    positions,
    height: maxBottom > 0 ? maxBottom - gap : 0,
    columns,
    columnWidth,
  }
}

/** 排序:pinKey 固定首位;其余按高度从高到低(高度相同保持原顺序,让相近高度尽量同排)。 */
export function sortMasonryItems(items: MasonryItem[], pinKey?: string): MasonryItem[] {
  const pinned = pinKey ? items.find((it) => it.key === pinKey) : undefined
  const rest = items.filter((it) => it !== pinned)
  rest.sort((a, b) => b.height - a.height)
  return pinned ? [pinned, ...rest] : rest
}

function sameLayout(
  a: MasonryLayoutResult,
  bPositions: Record<string, MasonryPosition>,
  bHeight: number,
): boolean {
  if (Math.abs(a.height - bHeight) > 0.5) return false
  const keysA = Object.keys(a.positions)
  if (keysA.length !== Object.keys(bPositions).length) return false
  for (const key of keysA) {
    const pa = a.positions[key]
    const pb = bPositions[key]
    if (
      !pb ||
      Math.abs(pa.left - pb.left) > 0.5 ||
      Math.abs(pa.top - pb.top) > 0.5 ||
      Math.abs(pa.width - pb.width) > 0.5
    ) {
      return false
    }
  }
  return true
}

/**
 * 自适应瀑布流排版:容器内直接子元素 `.metrics-card` 按真实高度自动铺排,消除普通 Grid
 * 行高对齐留下的空白;支持 2 列宽卡片(`.metrics-card--wide`)跨列并排。
 * 容器尺寸、卡片尺寸/增删/宽度跨列变化都会触发重排(ResizeObserver + MutationObserver)。
 */
export function useMasonryLayout(containerRef: Ref<HTMLElement | null>, opts: MasonryOptions = {}) {
  const minColumnWidth = opts.minColumnWidth ?? 280
  const gap = opts.gap ?? 16
  const sortByHeight = opts.sortByHeight ?? true
  const pinKey = opts.pinKey

  const positions = ref<Record<string, MasonryPosition>>({})
  const height = ref(0)
  const laidOut = ref(false)

  let roContainer: ResizeObserver | null = null
  let roCards: ResizeObserver | null = null
  let mo: MutationObserver | null = null
  let rafId = 0
  let rafIsTimeout = false
  let lastWidth = -1
  let disposed = false

  const cardsOf = (el: HTMLElement): HTMLElement[] =>
    Array.from(el.children).filter(
      (c): c is HTMLElement =>
        c instanceof HTMLElement && c.classList.contains('metrics-card'),
    )

  function relayout(): void {
    const el = containerRef.value
    if (disposed || !el) return
    const width = el.clientWidth
    if (width <= 0) return
    lastWidth = width
    const cards = cardsOf(el)
    const { columns, columnWidth } = masonryColumns(width, minColumnWidth, gap)
    if (columns === 0) return

    const items: MasonryItem[] = cards.map((card, idx) => {
      const key = card.dataset.masonryKey ?? `masonry-${idx}`
      const span = card.classList.contains('metrics-card--wide') && columns >= 2 ? 2 : 1
      const targetWidth = span === 2 ? columnWidth * 2 + gap : columnWidth
      // 先写入最终宽度再量高度,保证宽度跨列/列数变化时量到的是对应宽度下的真实高度;
      // align-self:start 避免未绝对定位的 Grid 子项被 stretch 成行高而量到失真高度。
      card.style.alignSelf = 'start'
      card.style.width = `${targetWidth}px`
      return { key, span, height: card.getBoundingClientRect().height }
    })

    const ordered = sortByHeight ? sortMasonryItems(items, pinKey) : items
    const layout = computeMasonryLayout(ordered, width, { minColumnWidth, gap })

    if (sameLayout(layout, positions.value, height.value)) return
    positions.value = layout.positions
    height.value = layout.height
    laidOut.value = Object.keys(layout.positions).length > 0
  }

  function schedule(): void {
    if (disposed || rafId) return
    const run = () => {
      rafId = 0
      relayout()
    }
    if (typeof requestAnimationFrame === 'function') {
      rafIsTimeout = false
      rafId = requestAnimationFrame(run)
    } else {
      rafIsTimeout = true
      rafId = setTimeout(run, 0) as unknown as number
    }
  }

  const observedCards = new Set<HTMLElement>()

  function observeCards(el: HTMLElement): void {
    if (!roCards) return
    const current = new Set(cardsOf(el))
    for (const prev of observedCards) {
      if (!current.has(prev)) {
        roCards.unobserve(prev)
        observedCards.delete(prev)
      }
    }
    for (const card of current) {
      if (!observedCards.has(card)) {
        roCards.observe(card)
        observedCards.add(card)
      }
    }
  }

  function detach(): void {
    if (rafId) {
      if (rafIsTimeout) clearTimeout(rafId)
      else if (typeof cancelAnimationFrame === 'function') cancelAnimationFrame(rafId)
      rafId = 0
    }
    roContainer?.disconnect()
    roCards?.disconnect()
    mo?.disconnect()
    roContainer = null
    roCards = null
    mo = null
    observedCards.clear()
    lastWidth = -1
    positions.value = {}
    height.value = 0
    laidOut.value = false
  }

  function attach(el: HTMLElement | null): void {
    detach()
    if (!el) return
    if (typeof ResizeObserver !== 'undefined') {
      roContainer = new ResizeObserver(() => {
        if (el.clientWidth !== lastWidth) schedule()
      })
      roContainer.observe(el)
      roCards = new ResizeObserver(() => schedule())
    }
    if (typeof MutationObserver !== 'undefined') {
      mo = new MutationObserver(() => {
        observeCards(el)
        schedule()
      })
      mo.observe(el, { childList: true, subtree: true, attributes: true, attributeFilter: ['class'] })
    }
    lastWidth = el.clientWidth
    observeCards(el)
    relayout()
  }

  watch(
    containerRef,
    (el) => {
      attach(el)
      if (el) lastWidth = el.clientWidth
    },
    { flush: 'post' },
  )

  onBeforeUnmount(() => {
    disposed = true
    detach()
  })

  return {
    positions,
    height,
    laidOut,
    relayout,
    /** 渲染用内联样式:未排版前返回 undefined,走普通 Grid 兜底。 */
    cardStyle(key: string): Record<string, string> | undefined {
      const p = positions.value[key]
      if (!p) return undefined
      return {
        position: 'absolute',
        top: '0',
        left: '0',
        width: `${p.width}px`,
        transform: `translate3d(${p.left}px, ${p.top}px, 0)`,
      }
    },
  }
}
