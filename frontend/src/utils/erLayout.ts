import {
  ER_CARDINALITY,
  type ERColumn,
  type EREdge,
  type ERGraphResult,
  type ERTableNode,
} from '@/api/types'

export const ER_CARD_WIDTH = 264
export const ER_CARD_HEADER_HEIGHT = 38
export const ER_CARD_ROW_HEIGHT = 26
export const ER_CARD_FOOTER_HEIGHT = 8
export const ER_CARD_EMPTY_BODY_HEIGHT = 28
export const ER_LAYER_GAP_X = 96
export const ER_NODE_GAP_Y = 36
export const ER_CANVAS_PADDING = 48
export const ER_MAX_ROWS_PER_COLUMN = 6

export interface ERPosition {
  x: number
  y: number
}

export type ERPositionMap = Record<string, ERPosition>

export interface ERNodeBox {
  table: string
  x: number
  y: number
  width: number
  height: number
  layer: number
}

export interface ERBounds {
  minX: number
  minY: number
  maxX: number
  maxY: number
  width: number
  height: number
}

export interface ERLayoutOptions {
  keysOnly?: boolean
  cardWidth?: number
  layerGapX?: number
  nodeGapY?: number
  padding?: number
  maxRowsPerColumn?: number
}

export interface ERLayoutResult {
  boxes: Record<string, ERNodeBox>
  positions: ERPositionMap
  bounds: ERBounds
}

export type ERPortSide = 'left' | 'right'

export interface EREdgeRoute {
  edge: EREdge
  path: string
  sourceX: number
  sourceY: number
  targetX: number
  targetY: number
  sourceSide: ERPortSide
  targetSide: ERPortSide
  labelX: number
  labelY: number
  isSelfLoop: boolean
  cardinality: '1:1' | '1:N'
}

export interface ERSVGExportOptions {
  keysOnly?: boolean
  showTypes?: boolean
  theme?: 'light' | 'dark'
  title?: string
  cardWidth?: number
}

function compareStrings(a: string, b: string): number {
  if (a < b) return -1
  if (a > b) return 1
  return 0
}

/**
 * Creates a prototype-free position dictionary so table names like `__proto__` or `constructor`
 * never collide with `Object.prototype`.
 */
export function createPositionMap(initial?: ERPositionMap | null): ERPositionMap {
  const map: ERPositionMap = Object.create(null)
  if (initial) {
    for (const key of Object.keys(initial)) {
      const pos = initial[key]
      if (pos && typeof pos.x === 'number' && typeof pos.y === 'number') {
        map[key] = { x: pos.x, y: pos.y }
      }
    }
  }
  return map
}

export function hasPosition(map: ERPositionMap | null | undefined, table: string): boolean {
  if (!map) return false
  if (!Object.prototype.hasOwnProperty.call(map, table)) return false
  const pos = map[table]
  return Boolean(pos && typeof pos.x === 'number' && typeof pos.y === 'number')
}

export function getPosition(map: ERPositionMap | null | undefined, table: string): ERPosition | undefined {
  return hasPosition(map, table) ? map![table] : undefined
}

export function setPosition(map: ERPositionMap | null | undefined, table: string, pos: ERPosition): ERPositionMap {
  const next = createPositionMap(map)
  next[table] = { x: pos.x, y: pos.y }
  return next
}

/**
 * Returns columns visible inside a table card according to the keys-only filter.
 */
export function getVisibleColumns(table: ERTableNode, keysOnly = false): ERColumn[] {
  const cols = table.columns ?? []
  if (!keysOnly) return cols
  return cols.filter((c) => c.isPrimaryKey || c.isForeignKey || c.isUnique)
}

/**
 * Computes the deterministic rendered pixel height of a table card.
 */
export function computeNodeHeight(table: ERTableNode, keysOnly = false): number {
  const cols = getVisibleColumns(table, keysOnly)
  const bodyHeight = cols.length > 0 ? cols.length * ER_CARD_ROW_HEIGHT : ER_CARD_EMPTY_BODY_HEIGHT
  return ER_CARD_HEADER_HEIGHT + bodyHeight + ER_CARD_FOOTER_HEIGHT
}

/**
 * Computes the Y coordinate of a column anchor row inside a table card.
 * Falls back to the card header midpoint when the column is hidden or absent.
 */
export function getColumnAnchorY(
  table: ERTableNode,
  columnName: string,
  nodeY: number,
  keysOnly = false,
): number {
  const cols = getVisibleColumns(table, keysOnly)
  if (cols.length > 0 && columnName) {
    let idx = cols.findIndex((c) => c.name === columnName)
    if (idx < 0) {
      const lower = columnName.toLowerCase()
      idx = cols.findIndex((c) => c.name.toLowerCase() === lower)
    }
    if (idx >= 0) {
      return nodeY + ER_CARD_HEADER_HEIGHT + idx * ER_CARD_ROW_HEIGHT + ER_CARD_ROW_HEIGHT / 2
    }
  }
  return nodeY + ER_CARD_HEADER_HEIGHT / 2
}

/**
 * Computes a deterministic layered DAG + grid auto-layout for an ER graph.
 * Parent / referenced tables are placed upstream (lower X) of referencing child tables,
 * cyclic references are broken deterministically, and isolated tables are arranged in a
 * compact non-overlapping grid below the connected graph.
 */
export function computeERLayout(
  graph: Pick<ERGraphResult, 'tables' | 'edges'>,
  options: ERLayoutOptions = {},
): ERLayoutResult {
  const keysOnly = Boolean(options.keysOnly)
  const cardWidth = options.cardWidth ?? ER_CARD_WIDTH
  const layerGapX = options.layerGapX ?? ER_LAYER_GAP_X
  const nodeGapY = options.nodeGapY ?? ER_NODE_GAP_Y
  const padding = options.padding ?? ER_CANVAS_PADDING
  const maxRowsPerColumn = Math.max(1, options.maxRowsPerColumn ?? ER_MAX_ROWS_PER_COLUMN)

  const tables = [...(graph.tables ?? [])].sort((a, b) => compareStrings(a.name, b.name))
  const edges = graph.edges ?? []

  if (tables.length === 0) {
    return {
      boxes: Object.create(null) as Record<string, ERNodeBox>,
      positions: createPositionMap(),
      bounds: { minX: 0, minY: 0, maxX: 0, maxY: 0, width: 0, height: 0 },
    }
  }

  const tableMap = new Map<string, ERTableNode>()
  for (const t of tables) {
    tableMap.set(t.name, t)
  }

  // Directed parent (referenced targetTable) -> child (referencing sourceTable) graph for layering.
  const childrenMap = new Map<string, Set<string>>()
  const parentsMap = new Map<string, Set<string>>()
  const hasAnyInternalEdge = new Set<string>()
  const hasAnyEdgeAtAll = new Set<string>()

  for (const t of tables) {
    childrenMap.set(t.name, new Set())
    parentsMap.set(t.name, new Set())
  }

  for (const e of edges) {
    if (tableMap.has(e.sourceTable)) {
      hasAnyEdgeAtAll.add(e.sourceTable)
    }
    if (e.externalTarget) continue
    if (!tableMap.has(e.sourceTable) || !tableMap.has(e.targetTable)) continue
    if (e.sourceTable === e.targetTable) continue
    // Parent = targetTable, Child = sourceTable
    childrenMap.get(e.targetTable)!.add(e.sourceTable)
    parentsMap.get(e.sourceTable)!.add(e.targetTable)
    hasAnyInternalEdge.add(e.targetTable)
    hasAnyInternalEdge.add(e.sourceTable)
  }

  const connectedNames = tables.map((t) => t.name).filter((name) => hasAnyInternalEdge.has(name))
  const isolatedNames = tables
    .map((t) => t.name)
    .filter((name) => !hasAnyInternalEdge.has(name))
    .sort((a, b) => {
      const aHas = hasAnyEdgeAtAll.has(a) ? 0 : 1
      const bHas = hasAnyEdgeAtAll.has(b) ? 0 : 1
      if (aHas !== bHas) return aHas - bHas
      return compareStrings(a, b)
    })

  // Deterministic topological layering (Kahn's algorithm with deterministic cycle breaker).
  const inDegree = new Map<string, number>()
  const layerOf = new Map<string, number>()
  const visited = new Set<string>()

  for (const name of connectedNames) {
    inDegree.set(name, parentsMap.get(name)!.size)
    layerOf.set(name, 0)
  }

  const ready: string[] = connectedNames.filter((n) => (inDegree.get(n) ?? 0) === 0).sort(compareStrings)

  while (visited.size < connectedNames.length) {
    if (ready.length === 0) {
      // Cycle fallback: pick unvisited node with smallest remaining in-degree, then largest out-degree, then name.
      const remaining = connectedNames.filter((n) => !visited.has(n))
      remaining.sort((a, b) => {
        const inDiff = (inDegree.get(a) ?? 0) - (inDegree.get(b) ?? 0)
        if (inDiff !== 0) return inDiff
        const outDiff = childrenMap.get(b)!.size - childrenMap.get(a)!.size
        if (outDiff !== 0) return outDiff
        return compareStrings(a, b)
      })
      const chosen = remaining[0]
      let maxVisitedParentLayer = -1
      for (const p of parentsMap.get(chosen)!) {
        if (visited.has(p)) {
          maxVisitedParentLayer = Math.max(maxVisitedParentLayer, layerOf.get(p) ?? 0)
        }
      }
      layerOf.set(chosen, Math.max(layerOf.get(chosen) ?? 0, maxVisitedParentLayer + 1))
      ready.push(chosen)
    }

    ready.sort((a, b) => {
      const lDiff = (layerOf.get(a) ?? 0) - (layerOf.get(b) ?? 0)
      if (lDiff !== 0) return lDiff
      return compareStrings(a, b)
    })

    const u = ready.shift()!
    if (visited.has(u)) continue
    visited.add(u)
    const uLayer = layerOf.get(u) ?? 0

    const children = [...childrenMap.get(u)!].sort(compareStrings)
    for (const v of children) {
      if (visited.has(v)) continue
      const nextLayer = Math.max(layerOf.get(v) ?? 0, uLayer + 1)
      layerOf.set(v, nextLayer)
      const nextIn = (inDegree.get(v) ?? 1) - 1
      inDegree.set(v, nextIn)
      if (nextIn <= 0 && !ready.includes(v)) {
        ready.push(v)
      }
    }
  }

  // Group connected tables by layer and apply deterministic barycenter ordering to reduce edge crossings.
  const layerBuckets = new Map<number, string[]>()
  let maxLayer = -1
  for (const name of connectedNames) {
    const l = layerOf.get(name) ?? 0
    maxLayer = Math.max(maxLayer, l)
    if (!layerBuckets.has(l)) layerBuckets.set(l, [])
    layerBuckets.get(l)!.push(name)
  }

  const rankInLayer = new Map<string, number>()
  const boxes: Record<string, ERNodeBox> = Object.create(null)
  const positions: ERPositionMap = createPositionMap()

  let curX = padding
  let connectedMaxBottom = padding

  for (let l = 0; l <= maxLayer; l++) {
    const nodes = layerBuckets.get(l)
    if (!nodes || nodes.length === 0) continue

    if (l === 0) {
      nodes.sort((a, b) => {
        const outDiff = childrenMap.get(b)!.size - childrenMap.get(a)!.size
        if (outDiff !== 0) return outDiff
        return compareStrings(a, b)
      })
    } else {
      const avgParentRank = (name: string): number => {
        const parents = [...parentsMap.get(name)!].filter((p) => rankInLayer.has(p))
        if (parents.length === 0) return Number.MAX_SAFE_INTEGER
        const sum = parents.reduce((acc, p) => acc + (rankInLayer.get(p) ?? 0), 0)
        return sum / parents.length
      }
      nodes.sort((a, b) => {
        const rDiff = avgParentRank(a) - avgParentRank(b)
        if (Math.abs(rDiff) > 1e-6) return rDiff
        const outDiff = childrenMap.get(b)!.size - childrenMap.get(a)!.size
        if (outDiff !== 0) return outDiff
        return compareStrings(a, b)
      })
    }

    nodes.forEach((name, idx) => rankInLayer.set(name, idx))

    // Split tall layers into sub-columns while keeping parent layers strictly to the left of child layers.
    for (let start = 0; start < nodes.length; start += maxRowsPerColumn) {
      const slice = nodes.slice(start, start + maxRowsPerColumn)
      let curY = padding
      for (const name of slice) {
        const node = tableMap.get(name)!
        const height = computeNodeHeight(node, keysOnly)
        boxes[name] = {
          table: name,
          x: curX,
          y: curY,
          width: cardWidth,
          height,
          layer: l,
        }
        positions[name] = { x: curX, y: curY }
        curY += height + nodeGapY
        connectedMaxBottom = Math.max(connectedMaxBottom, curY - nodeGapY)
      }
      curX += cardWidth + layerGapX
    }
  }

  // Place isolated tables in a clean row-aligned grid below connected tables (or at top-left if none connected).
  if (isolatedNames.length > 0) {
    const startY = connectedNames.length > 0 ? connectedMaxBottom + Math.round(nodeGapY * 1.5) : padding
    const gridCols = Math.max(1, Math.min(4, Math.ceil(Math.sqrt(isolatedNames.length))))
    let rowY = startY
    for (let i = 0; i < isolatedNames.length; i += gridCols) {
      const rowSlice = isolatedNames.slice(i, i + gridCols)
      let rowMaxHeight = 0
      rowSlice.forEach((name, colIdx) => {
        const node = tableMap.get(name)!
        const height = computeNodeHeight(node, keysOnly)
        const x = padding + colIdx * (cardWidth + layerGapX)
        boxes[name] = {
          table: name,
          x,
          y: rowY,
          width: cardWidth,
          height,
          layer: maxLayer + 1,
        }
        positions[name] = { x, y: rowY }
        rowMaxHeight = Math.max(rowMaxHeight, height)
      })
      rowY += rowMaxHeight + nodeGapY
    }
  }

  const bounds = computeGraphBounds(tables, positions, { keysOnly, cardWidth, padding })
  return { boxes, positions, bounds }
}

/**
 * Computes the bounding rectangle enclosing all table cards (with padding).
 */
export function computeGraphBounds(
  tables: ERTableNode[],
  positions: ERPositionMap,
  options: { keysOnly?: boolean; cardWidth?: number; padding?: number } = {},
): ERBounds {
  if (tables.length === 0) {
    return { minX: 0, minY: 0, maxX: 0, maxY: 0, width: 0, height: 0 }
  }
  const keysOnly = Boolean(options.keysOnly)
  const cardWidth = options.cardWidth ?? ER_CARD_WIDTH
  const padding = options.padding ?? ER_CANVAS_PADDING

  let minX = Number.POSITIVE_INFINITY
  let minY = Number.POSITIVE_INFINITY
  let maxX = Number.NEGATIVE_INFINITY
  let maxY = Number.NEGATIVE_INFINITY

  for (const t of tables) {
    const pos = getPosition(positions, t.name)
    if (!pos) continue
    const h = computeNodeHeight(t, keysOnly)
    minX = Math.min(minX, pos.x)
    minY = Math.min(minY, pos.y)
    maxX = Math.max(maxX, pos.x + cardWidth)
    maxY = Math.max(maxY, pos.y + h)
  }

  if (!Number.isFinite(minX)) {
    return { minX: 0, minY: 0, maxX: 0, maxY: 0, width: 0, height: 0 }
  }

  const bMinX = minX - padding
  const bMinY = minY - padding
  const bMaxX = maxX + padding
  const bMaxY = maxY + padding
  return {
    minX: bMinX,
    minY: bMinY,
    maxX: bMaxX,
    maxY: bMaxY,
    width: Math.max(0, bMaxX - bMinX),
    height: Math.max(0, bMaxY - bMinY),
  }
}

/**
 * Merges preserved user-dragged card positions with freshly loaded tables on refresh.
 * Keeps every existing table at its exact coordinates; places newly added tables at their
 * auto-layout coordinates when unoccupied, or deterministically into a non-overlapping grid
 * slot below occupied cards when the auto-layout slot collides with an already-occupied card.
 */
export function mergeERPositions(
  tables: ERTableNode[],
  existingPositions: ERPositionMap,
  autoPositions: ERPositionMap,
  options: {
    keysOnly?: boolean
    cardWidth?: number
    layerGapX?: number
    nodeGapY?: number
    padding?: number
  } = {},
): ERPositionMap {
  const keysOnly = Boolean(options.keysOnly)
  const cardWidth = options.cardWidth ?? ER_CARD_WIDTH
  const layerGapX = options.layerGapX ?? ER_LAYER_GAP_X
  const nodeGapY = options.nodeGapY ?? ER_NODE_GAP_Y
  const padding = options.padding ?? ER_CANVAS_PADDING

  const merged = createPositionMap()
  const occupied: Array<{ x: number; y: number; width: number; height: number }> = []
  const newTables: ERTableNode[] = []

  for (const t of tables) {
    const existing = getPosition(existingPositions, t.name)
    if (existing) {
      merged[t.name] = { x: existing.x, y: existing.y }
      occupied.push({
        x: existing.x,
        y: existing.y,
        width: cardWidth,
        height: computeNodeHeight(t, keysOnly),
      })
    } else {
      newTables.push(t)
    }
  }

  if (newTables.length === 0) {
    return merged
  }

  const gapX = 24
  const gapY = 20
  const overlapsAny = (x: number, y: number, w: number, h: number): boolean => {
    for (const r of occupied) {
      const hitX = x - gapX < r.x + r.width && x + w + gapX > r.x
      const hitY = y - gapY < r.y + r.height && y + h + gapY > r.y
      if (hitX && hitY) return true
    }
    return false
  }

  newTables.sort((a, b) => compareStrings(a.name, b.name))

  const minOccupiedX = occupied.length > 0 ? Math.min(...occupied.map((r) => r.x)) : padding
  let nextSlotY =
    occupied.length > 0 ? Math.max(...occupied.map((r) => r.y + r.height)) + nodeGapY : padding
  let nextSlotCol = 0
  let currentRowMaxH = 0
  const gridCols = 3

  for (const t of newTables) {
    const h = computeNodeHeight(t, keysOnly)
    const candidate = getPosition(autoPositions, t.name)
    if (candidate && !overlapsAny(candidate.x, candidate.y, cardWidth, h)) {
      merged[t.name] = { x: candidate.x, y: candidate.y }
      occupied.push({ x: candidate.x, y: candidate.y, width: cardWidth, height: h })
      continue
    }

    // Place deterministically in the next unoccupied slot below existing cards.
    let placed: ERPosition | null = null
    for (let guard = 0; guard < 1000 && !placed; guard++) {
      const sx = minOccupiedX + nextSlotCol * (cardWidth + layerGapX)
      const sy = nextSlotY
      if (!overlapsAny(sx, sy, cardWidth, h)) {
        placed = { x: sx, y: sy }
        currentRowMaxH = Math.max(currentRowMaxH, h)
      }
      nextSlotCol++
      if (nextSlotCol >= gridCols) {
        nextSlotCol = 0
        nextSlotY += Math.max(currentRowMaxH, h) + nodeGapY
        currentRowMaxH = 0
      }
    }
    const finalPos = placed ?? { x: minOccupiedX, y: nextSlotY }
    merged[t.name] = finalPos
    occupied.push({ x: finalPos.x, y: finalPos.y, width: cardWidth, height: h })
  }

  return merged
}

/**
 * Normalizes cardinality to '1:1' or '1:N'.
 */
export function normalizeCardinality(value: string | undefined): '1:1' | '1:N' {
  return value === ER_CARDINALITY.OneToOne ? '1:1' : '1:N'
}

/**
 * Computes a smooth cubic Bezier curve or self-loop arc for a single internal FK edge.
 * Dynamically chooses left/right ports from relative X positions of source and target cards.
 */
export function computeEREdgeRoute(
  edge: EREdge,
  sourceTable: ERTableNode,
  targetTable: ERTableNode,
  sourcePos: ERPosition,
  targetPos: ERPosition,
  options: {
    keysOnly?: boolean
    cardWidth?: number
    pairIndex?: number
    pairCount?: number
  } = {},
): EREdgeRoute {
  const keysOnly = Boolean(options.keysOnly)
  const cardWidth = options.cardWidth ?? ER_CARD_WIDTH
  const pairIndex = options.pairIndex ?? 0
  const pairCount = Math.max(1, options.pairCount ?? 1)
  const cardinality = normalizeCardinality(edge.cardinality)

  const srcCol = edge.sourceColumns?.[0] ?? ''
  const tgtCol = edge.targetColumns?.[0] ?? ''

  // Self-referencing FK: draw a clean outward arc on the right edge of the table card.
  if (edge.sourceTable === edge.targetTable) {
    const x = sourcePos.x + cardWidth
    let sy = getColumnAnchorY(sourceTable, srcCol, sourcePos.y, keysOnly)
    let ty = getColumnAnchorY(sourceTable, tgtCol, sourcePos.y, keysOnly)
    if (Math.abs(sy - ty) < 10) {
      const mid = (sy + ty) / 2
      ty = mid - 10
      sy = mid + 10
    }
    const loopOut = 48 + pairIndex * 22
    const c1x = x + loopOut
    const c2x = x + loopOut
    const c1y = sy
    const c2y = ty
    const path = `M ${round2(x)} ${round2(sy)} C ${round2(c1x)} ${round2(c1y)}, ${round2(c2x)} ${round2(c2y)}, ${round2(x)} ${round2(ty)}`
    const labelX = 0.125 * x + 0.375 * c1x + 0.375 * c2x + 0.125 * x
    const labelY = 0.125 * sy + 0.375 * c1y + 0.375 * c2y + 0.125 * ty
    return {
      edge,
      path,
      sourceX: x,
      sourceY: sy,
      targetX: x,
      targetY: ty,
      sourceSide: 'right',
      targetSide: 'right',
      labelX,
      labelY,
      isSelfLoop: true,
      cardinality,
    }
  }

  const sy = getColumnAnchorY(sourceTable, srcCol, sourcePos.y, keysOnly)
  const ty = getColumnAnchorY(targetTable, tgtCol, targetPos.y, keysOnly)

  const srcLeft = sourcePos.x
  const srcRight = sourcePos.x + cardWidth
  const tgtLeft = targetPos.x
  const tgtRight = targetPos.x + cardWidth

  let sourceSide: ERPortSide
  let targetSide: ERPortSide
  let sx: number
  let tx: number
  let c1x: number
  let c2x: number
  let c1y: number
  let c2y: number

  const parallelShift = (pairIndex - (pairCount - 1) / 2) * 18

  if (tgtRight + 16 <= srcLeft) {
    // Target is to the left of source -> connect source.left <-> target.right.
    sourceSide = 'left'
    targetSide = 'right'
    sx = srcLeft
    tx = tgtRight
    const bend = Math.max(44, Math.min(180, (sx - tx) * 0.45))
    c1x = sx - bend
    c2x = tx + bend
    c1y = sy + parallelShift
    c2y = ty + parallelShift
  } else if (srcRight + 16 <= tgtLeft) {
    // Target is to the right of source -> connect source.right <-> target.left.
    sourceSide = 'right'
    targetSide = 'left'
    sx = srcRight
    tx = tgtLeft
    const bend = Math.max(44, Math.min(180, (tx - sx) * 0.45))
    c1x = sx + bend
    c2x = tx - bend
    c1y = sy + parallelShift
    c2y = ty + parallelShift
  } else {
    // Horizontally overlapping (same column): route cleanly around the right side so curves never cut across text.
    sourceSide = 'right'
    targetSide = 'right'
    sx = srcRight
    tx = tgtRight
    const out = Math.max(52, Math.min(140, Math.abs(ty - sy) * 0.22 + 44)) + pairIndex * 20
    const apexX = Math.max(sx, tx) + out
    c1x = apexX
    c2x = apexX
    c1y = sy
    c2y = ty
  }

  const path = `M ${round2(sx)} ${round2(sy)} C ${round2(c1x)} ${round2(c1y)}, ${round2(c2x)} ${round2(c2y)}, ${round2(tx)} ${round2(ty)}`
  const labelX = 0.125 * sx + 0.375 * c1x + 0.375 * c2x + 0.125 * tx
  const labelY = 0.125 * sy + 0.375 * c1y + 0.375 * c2y + 0.125 * ty

  return {
    edge,
    path,
    sourceX: sx,
    sourceY: sy,
    targetX: tx,
    targetY: ty,
    sourceSide,
    targetSide,
    labelX,
    labelY,
    isSelfLoop: false,
    cardinality,
  }
}

/**
 * Computes routed SVG paths for all internal edges whose source and target cards exist in the layout.
 * External / cross-schema edges are omitted from canvas paths and surfaced separately in badges/inspector.
 */
export function computeEREdgeRoutes(
  graph: Pick<ERGraphResult, 'tables' | 'edges'>,
  positions: ERPositionMap,
  options: { keysOnly?: boolean; cardWidth?: number } = {},
): EREdgeRoute[] {
  const tableMap = new Map<string, ERTableNode>()
  for (const t of graph.tables ?? []) {
    tableMap.set(t.name, t)
  }

  const internalEdges = (graph.edges ?? []).filter(
    (e) =>
      !e.externalTarget &&
      tableMap.has(e.sourceTable) &&
      tableMap.has(e.targetTable) &&
      hasPosition(positions, e.sourceTable) &&
      hasPosition(positions, e.targetTable),
  )

  // Group parallel edges between the same unordered table pair to fan out overlapping Bezier curves.
  const pairGroups = new Map<string, EREdge[]>()
  for (const e of internalEdges) {
    const key =
      compareStrings(e.sourceTable, e.targetTable) <= 0
        ? `${e.sourceTable}\0${e.targetTable}`
        : `${e.targetTable}\0${e.sourceTable}`
    if (!pairGroups.has(key)) pairGroups.set(key, [])
    pairGroups.get(key)!.push(e)
  }

  const indexOfEdge = new Map<string, { idx: number; count: number }>()
  for (const list of pairGroups.values()) {
    list.forEach((e, idx) => indexOfEdge.set(e.id, { idx, count: list.length }))
  }

  return internalEdges.map((edge) => {
    const pair = indexOfEdge.get(edge.id) ?? { idx: 0, count: 1 }
    return computeEREdgeRoute(
      edge,
      tableMap.get(edge.sourceTable)!,
      tableMap.get(edge.targetTable)!,
      getPosition(positions, edge.sourceTable)!,
      getPosition(positions, edge.targetTable)!,
      {
        keysOnly: options.keysOnly,
        cardWidth: options.cardWidth,
        pairIndex: pair.idx,
        pairCount: pair.count,
      },
    )
  })
}

/**
 * Generates an SVG path for a cardinality end-marker (crow's-foot for N, perpendicular tick for 1).
 */
export function buildCardinalityMarkerPath(
  x: number,
  y: number,
  side: ERPortSide,
  isMany: boolean,
): string {
  const dir = side === 'right' ? 1 : -1
  if (isMany) {
    // Crow's-foot radiating from (x + dir*10, y) onto the card border at x
    const stemX = x + dir * 10
    return `M ${round2(stemX)} ${round2(y)} L ${round2(x)} ${round2(y - 5.5)} M ${round2(stemX)} ${round2(y)} L ${round2(x)} ${round2(y + 5.5)} M ${round2(stemX)} ${round2(y)} L ${round2(x)} ${round2(y)}`
  }
  // Single perpendicular "1" bar near the card border
  const tickX = x + dir * 7
  return `M ${round2(tickX)} ${round2(y - 5.5)} L ${round2(tickX)} ${round2(y + 5.5)}`
}

/**
 * Computes 1-hop neighborhood highlighting for table selection, edge selection, or search filtering.
 */
export function computeERHighlights(
  graph: Pick<ERGraphResult, 'tables' | 'edges'>,
  params: {
    selectedTable?: string
    selectedEdgeId?: string
    searchQuery?: string
  },
): {
  active: boolean
  highlightedTables: Set<string>
  highlightedEdgeIds: Set<string>
  matchedTables: Set<string>
} {
  const tables = graph.tables ?? []
  const edges = graph.edges ?? []
  const q = (params.searchQuery ?? '').trim().toLowerCase()

  const matchedTables = new Set<string>()
  if (q) {
    for (const t of tables) {
      const hitName = t.name.toLowerCase().includes(q)
      const hitComment = Boolean(t.comment && t.comment.toLowerCase().includes(q))
      const hitCol = (t.columns ?? []).some((c) => c.name.toLowerCase().includes(q))
      if (hitName || hitComment || hitCol) {
        matchedTables.add(t.name)
      }
    }
  }

  const highlightedTables = new Set<string>()
  const highlightedEdgeIds = new Set<string>()

  if (params.selectedEdgeId) {
    const edge = edges.find((e) => e.id === params.selectedEdgeId)
    if (edge) {
      highlightedEdgeIds.add(edge.id)
      highlightedTables.add(edge.sourceTable)
      if (!edge.externalTarget) {
        highlightedTables.add(edge.targetTable)
      }
      return { active: true, highlightedTables, highlightedEdgeIds, matchedTables }
    }
  }

  if (params.selectedTable) {
    highlightedTables.add(params.selectedTable)
    for (const e of edges) {
      if (e.sourceTable === params.selectedTable || (!e.externalTarget && e.targetTable === params.selectedTable)) {
        highlightedEdgeIds.add(e.id)
        highlightedTables.add(e.sourceTable)
        if (!e.externalTarget) {
          highlightedTables.add(e.targetTable)
        }
      }
    }
    return { active: true, highlightedTables, highlightedEdgeIds, matchedTables }
  }

  if (q) {
    for (const name of matchedTables) {
      highlightedTables.add(name)
    }
    for (const e of edges) {
      if (matchedTables.has(e.sourceTable) || (!e.externalTarget && matchedTables.has(e.targetTable))) {
        highlightedEdgeIds.add(e.id)
      }
    }
    return { active: true, highlightedTables, highlightedEdgeIds, matchedTables }
  }

  return { active: false, highlightedTables, highlightedEdgeIds, matchedTables }
}

/**
 * Escapes arbitrary strings safely for XML/SVG text nodes and attributes, stripping
 * illegal XML 1.0 control characters to prevent malformed SVG or XSS injection.
 */
export function escapeXML(input: string): string {
  const cleaned = input.replace(/[\x00-\x08\x0B\x0C\x0E-\x1F]/g, '')
  return cleaned
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;')
}

function truncateText(text: string, maxChars: number): string {
  if (text.length <= maxChars) return text
  if (maxChars <= 1) return text.slice(0, maxChars)
  return `${text.slice(0, maxChars - 1)}...`
}

function round2(n: number): string {
  return Number(n.toFixed(2)).toString()
}

/**
 * Exports the ER graph at the given (or auto-computed) card positions into a
 * self-contained, XML-safe standalone .svg document.
 */
export function exportERToSVG(
  graph: ERGraphResult,
  positions?: ERPositionMap,
  options: ERSVGExportOptions = {},
): string {
  const keysOnly = Boolean(options.keysOnly)
  const showTypes = options.showTypes !== false
  const theme = options.theme ?? 'light'
  const cardWidth = options.cardWidth ?? ER_CARD_WIDTH

  const tables = graph.tables ?? []
  const layout = computeERLayout(graph, { keysOnly, cardWidth })
  const effectivePositions: ERPositionMap = createPositionMap(layout.positions)
  if (positions) {
    for (const t of tables) {
      const custom = getPosition(positions, t.name)
      if (custom) {
        effectivePositions[t.name] = custom
      }
    }
  }

  const routes = computeEREdgeRoutes(graph, effectivePositions, { keysOnly, cardWidth })
  const baseBounds = computeGraphBounds(tables, effectivePositions, {
    keysOnly,
    cardWidth,
    padding: ER_CANVAS_PADDING,
  })

  // Expand viewBox if any self-loop or edge label extends beyond card bounds.
  let minX = tables.length > 0 ? baseBounds.minX : 0
  let minY = tables.length > 0 ? baseBounds.minY : 0
  let maxX = tables.length > 0 ? baseBounds.maxX : 480
  let maxY = tables.length > 0 ? baseBounds.maxY : 240

  for (const r of routes) {
    minX = Math.min(minX, r.labelX - 36, r.sourceX - 24, r.targetX - 24)
    minY = Math.min(minY, r.labelY - 24, r.sourceY - 24, r.targetY - 24)
    maxX = Math.max(maxX, r.labelX + 56, r.sourceX + 24, r.targetX + 24)
    maxY = Math.max(maxY, r.labelY + 24, r.sourceY + 24, r.targetY + 24)
  }

  const width = Math.max(320, Math.ceil(maxX - minX))
  const height = Math.max(180, Math.ceil(maxY - minY))

  const palette =
    theme === 'dark'
      ? {
          bg: '#0f141b',
          cardBg: '#1b232e',
          cardHeaderBg: '#151b23',
          cardBorder: '#37465c',
          divider: '#253041',
          ink: '#e6edf3',
          muted: '#7d8da1',
          edge: '#64748b',
          edgeBadgeBg: '#151b23',
          edgeBadgeBorder: '#37465c',
          edgeBadgeText: '#93c5fd',
          pkBg: 'rgba(245, 158, 11, 0.20)',
          pkText: '#fbbf24',
          fkBg: 'rgba(59, 130, 246, 0.22)',
          fkText: '#93c5fd',
          ukBg: 'rgba(34, 197, 94, 0.18)',
          ukText: '#4ade80',
        }
      : {
          bg: '#f8fafc',
          cardBg: '#ffffff',
          cardHeaderBg: '#f1f5f9',
          cardBorder: '#cbd5e1',
          divider: '#e2e8f0',
          ink: '#0f172a',
          muted: '#64748b',
          edge: '#64748b',
          edgeBadgeBg: '#ffffff',
          edgeBadgeBorder: '#cbd5e1',
          edgeBadgeText: '#1d4ed8',
          pkBg: '#fef3c7',
          pkText: '#b45309',
          fkBg: '#dbeafe',
          fkText: '#1d4ed8',
          ukBg: '#dcfce7',
          ukText: '#15803d',
        }

  const titleText =
    options.title ||
    `Hesper ER Diagram - ${[graph.database, graph.schema].filter(Boolean).join('.') || 'schema'}`

  const lines: string[] = [
    '<?xml version="1.0" encoding="UTF-8"?>',
    `<svg xmlns="http://www.w3.org/2000/svg" width="${width}" height="${height}" viewBox="${round2(minX)} ${round2(minY)} ${width} ${height}">`,
    `  <title>${escapeXML(titleText)}</title>`,
    '  <style>',
    `    .er-bg { fill: ${palette.bg}; }`,
    `    .er-card { fill: ${palette.cardBg}; }`,
    `    .er-card-border { fill: none; stroke: ${palette.cardBorder}; stroke-width: 1.25; }`,
    `    .er-header { fill: ${palette.cardHeaderBg}; }`,
    `    .er-divider { stroke: ${palette.divider}; stroke-width: 1; }`,
    `    .er-title { font-family: Inter, Segoe UI, system-ui, sans-serif; font-size: 13px; font-weight: 600; fill: ${palette.ink}; }`,
    `    .er-meta { font-family: JetBrains Mono, ui-monospace, monospace; font-size: 10px; fill: ${palette.muted}; }`,
    `    .er-col-name { font-family: JetBrains Mono, ui-monospace, monospace; font-size: 11.5px; fill: ${palette.ink}; }`,
    `    .er-col-type { font-family: JetBrains Mono, ui-monospace, monospace; font-size: 10.5px; fill: ${palette.muted}; }`,
    `    .er-edge { fill: none; stroke: ${palette.edge}; stroke-width: 1.6; stroke-linecap: round; stroke-linejoin: round; }`,
    `    .er-edge-marker { fill: none; stroke: ${palette.edge}; stroke-width: 1.6; stroke-linecap: round; }`,
    `    .er-label-bg { fill: ${palette.edgeBadgeBg}; stroke: ${palette.edgeBadgeBorder}; stroke-width: 1; }`,
    `    .er-label-text { font-family: JetBrains Mono, ui-monospace, monospace; font-size: 10px; font-weight: 600; fill: ${palette.edgeBadgeText}; text-anchor: middle; dominant-baseline: central; }`,
    `    .er-badge-pk { fill: ${palette.pkBg}; }`,
    `    .er-badge-pk-text { font-family: JetBrains Mono, ui-monospace, monospace; font-size: 9px; font-weight: 700; fill: ${palette.pkText}; text-anchor: middle; dominant-baseline: central; }`,
    `    .er-badge-fk { fill: ${palette.fkBg}; }`,
    `    .er-badge-fk-text { font-family: JetBrains Mono, ui-monospace, monospace; font-size: 9px; font-weight: 700; fill: ${palette.fkText}; text-anchor: middle; dominant-baseline: central; }`,
    `    .er-badge-uk { fill: ${palette.ukBg}; }`,
    `    .er-badge-uk-text { font-family: JetBrains Mono, ui-monospace, monospace; font-size: 9px; font-weight: 700; fill: ${palette.ukText}; text-anchor: middle; dominant-baseline: central; }`,
    '  </style>',
    `  <rect class="er-bg" x="${round2(minX)}" y="${round2(minY)}" width="${width}" height="${height}" />`,
  ]

  // Edges layer (rendered beneath table cards)
  lines.push('  <g class="er-edges">')
  for (const r of routes) {
    const srcMarker = buildCardinalityMarkerPath(r.sourceX, r.sourceY, r.sourceSide, r.cardinality === '1:N')
    const tgtMarker = buildCardinalityMarkerPath(r.targetX, r.targetY, r.targetSide, false)
    const edgeTitle = `${r.edge.name || 'FK'}: ${r.edge.sourceTable}(${(r.edge.sourceColumns ?? []).join(', ')}) -> ${r.edge.targetTable}(${(r.edge.targetColumns ?? []).join(', ')}) [${r.cardinality}]`
    lines.push(`    <g data-edge-id="${escapeXML(r.edge.id)}">`)
    lines.push(`      <title>${escapeXML(edgeTitle)}</title>`)
    lines.push(`      <path class="er-edge" d="${r.path}" />`)
    lines.push(`      <path class="er-edge-marker" d="${srcMarker}" />`)
    lines.push(`      <path class="er-edge-marker" d="${tgtMarker}" />`)
    lines.push(
      `      <rect class="er-label-bg" x="${round2(r.labelX - 16)}" y="${round2(r.labelY - 9)}" width="32" height="18" rx="9" />`,
    )
    lines.push(
      `      <text class="er-label-text" x="${round2(r.labelX)}" y="${round2(r.labelY)}">${escapeXML(r.cardinality)}</text>`,
    )
    lines.push('    </g>')
  }
  lines.push('  </g>')

  // Table nodes layer
  lines.push('  <g class="er-nodes">')
  for (const t of tables) {
    const pos = getPosition(effectivePositions, t.name)
    if (!pos) continue
    const h = computeNodeHeight(t, keysOnly)
    const cols = getVisibleColumns(t, keysOnly)

    lines.push(`    <g data-table="${escapeXML(t.name)}" transform="translate(${round2(pos.x)}, ${round2(pos.y)})">`)
    lines.push(`      <rect class="er-card" x="0" y="0" width="${cardWidth}" height="${h}" rx="8" />`)
    lines.push(`      <path class="er-header" d="M 8 0 H ${cardWidth - 8} Q ${cardWidth} 0 ${cardWidth} 8 V ${ER_CARD_HEADER_HEIGHT} H 0 V 8 Q 0 0 8 0 Z" />`)
    lines.push(`      <line class="er-divider" x1="0" y1="${ER_CARD_HEADER_HEIGHT}" x2="${cardWidth}" y2="${ER_CARD_HEADER_HEIGHT}" />`)
    lines.push(`      <rect class="er-card-border" x="0" y="0" width="${cardWidth}" height="${h}" rx="8" />`)
    lines.push(
      `      <text class="er-title" x="12" y="23">${escapeXML(truncateText(t.name, 26))}</text>`,
    )
    if (t.estimatedRows > 0) {
      lines.push(
        `      <text class="er-meta" x="${cardWidth - 10}" y="23" text-anchor="end">~${escapeXML(String(t.estimatedRows))}</text>`,
      )
    }

    if (cols.length === 0) {
      lines.push(
        `      <text class="er-meta" x="12" y="${ER_CARD_HEADER_HEIGHT + 18}">${keysOnly ? '无键列' : '无列元数据'}</text>`,
      )
    } else {
      cols.forEach((col, idx) => {
        const rowTop = ER_CARD_HEADER_HEIGHT + idx * ER_CARD_ROW_HEIGHT
        const textY = rowTop + 17
        let cursorX = 10

        if (col.isPrimaryKey) {
          lines.push(`      <rect class="er-badge-pk" x="${cursorX}" y="${rowTop + 5}" width="22" height="15" rx="3" />`)
          lines.push(`      <text class="er-badge-pk-text" x="${cursorX + 11}" y="${rowTop + 12.5}">PK</text>`)
          cursorX += 26
        }
        if (col.isForeignKey) {
          lines.push(`      <rect class="er-badge-fk" x="${cursorX}" y="${rowTop + 5}" width="22" height="15" rx="3" />`)
          lines.push(`      <text class="er-badge-fk-text" x="${cursorX + 11}" y="${rowTop + 12.5}">FK</text>`)
          cursorX += 26
        }
        if (!col.isPrimaryKey && col.isUnique) {
          lines.push(`      <rect class="er-badge-uk" x="${cursorX}" y="${rowTop + 5}" width="22" height="15" rx="3" />`)
          lines.push(`      <text class="er-badge-uk-text" x="${cursorX + 11}" y="${rowTop + 12.5}">UK</text>`)
          cursorX += 26
        }

        const nameMaxChars = showTypes ? Math.max(10, Math.floor((cardWidth - cursorX - 96) / 7)) : Math.max(16, Math.floor((cardWidth - cursorX - 16) / 7))
        const displayName = col.nullable ? col.name : `${col.name}*`
        lines.push(
          `      <text class="er-col-name" x="${cursorX}" y="${textY}">${escapeXML(truncateText(displayName, nameMaxChars))}</text>`,
        )

        if (showTypes && col.dataType) {
          lines.push(
            `      <text class="er-col-type" x="${cardWidth - 10}" y="${textY}" text-anchor="end">${escapeXML(truncateText(col.dataType, 16))}</text>`,
          )
        }
      })
    }

    lines.push('    </g>')
  }
  lines.push('  </g>')
  lines.push('</svg>')
  return lines.join('\n')
}

function sanitizeMermaidIdent(raw: string, fallback: string): string {
  const cleaned = raw.trim().replace(/[^A-Za-z0-9_-]/g, '_')
  if (!cleaned || /^[_-]+$/.test(cleaned)) return fallback
  if (/^[0-9-]/.test(cleaned)) return `t_${cleaned}`
  return cleaned
}

function sanitizeMermaidType(raw: string): string {
  const trimmed = raw.trim()
  if (!trimmed) return 'unknown'
  const cleaned = trimmed
    .replace(/\s+/g, '_')
    .replace(/,/g, '_')
    .replace(/[^A-Za-z0-9_()[\]-]/g, '_')
    .replace(/_+/g, '_')
  if (!cleaned || /^[_-]+$/.test(cleaned)) return 'unknown'
  if (!/^[A-Za-z_]/.test(cleaned)) return `t_${cleaned}`
  return cleaned
}

function sanitizeMermaidLabel(raw: string): string {
  return raw.replace(/[\r\n\t]+/g, ' ').replace(/"/g, "'").trim()
}

/**
 * Exports an ER graph to clean, valid Mermaid `erDiagram` syntax.
 * Uses `||--||` for 1:1 relationships and `}o--||` for 1:N relationships.
 * External / cross-schema FK targets are documented cleanly in comments without
 * emitting broken dangling entity references.
 */
export function exportERToMermaid(graph: ERGraphResult): string {
  const tables = [...(graph.tables ?? [])].sort((a, b) => compareStrings(a.name, b.name))
  const edges = [...(graph.edges ?? [])].sort((a, b) => {
    return (
      compareStrings(a.sourceTable, b.sourceTable) ||
      compareStrings(a.targetTable, b.targetTable) ||
      compareStrings(a.name, b.name) ||
      compareStrings(a.id, b.id)
    )
  })

  const lines: string[] = ['erDiagram']
  const scope = [graph.database, graph.schema].filter(Boolean).join('.')
  if (scope) {
    lines.push(`    %% ${sanitizeMermaidLabel(scope)}`)
  }

  // Deterministic collision-free Mermaid entity ID mapping
  const entityIdMap = new Map<string, string>()
  const usedIds = new Set<string>()
  for (const t of tables) {
    const base = sanitizeMermaidIdent(t.name, 'table')
    let candidate = base
    let suffix = 2
    while (usedIds.has(candidate)) {
      candidate = `${base}_${suffix++}`
    }
    usedIds.add(candidate)
    entityIdMap.set(t.name, candidate)
  }

  // Emit internal relationships first
  const externalComments: string[] = []
  for (const e of edges) {
    const connector = normalizeCardinality(e.cardinality) === '1:1' ? '||--||' : '}o--||'
    const srcCols = (e.sourceColumns ?? []).join(', ')
    const tgtCols = (e.targetColumns ?? []).join(', ')
    const rawLabel = e.name
      ? `${e.name}: ${srcCols} -> ${tgtCols}`
      : `${srcCols} -> ${tgtCols}`
    const safeLabel = sanitizeMermaidLabel(rawLabel) || 'fk'

    const srcId = entityIdMap.get(e.sourceTable)
    const tgtId = !e.externalTarget ? entityIdMap.get(e.targetTable) : undefined

    if (srcId && tgtId) {
      lines.push(`    ${srcId} ${connector} ${tgtId} : "${safeLabel}"`)
    } else {
      const targetQualified = e.targetSchema ? `${e.targetSchema}.${e.targetTable}` : e.targetTable
      const tag = e.crossSchema ? 'cross-schema FK' : 'external FK'
      externalComments.push(
        `    %% ${tag}: ${sanitizeMermaidLabel(e.sourceTable)}(${sanitizeMermaidLabel(srcCols)}) ${connector} ${sanitizeMermaidLabel(targetQualified)}(${sanitizeMermaidLabel(tgtCols)}) [${sanitizeMermaidLabel(e.name || 'fk')}]`,
      )
    }
  }

  if (externalComments.length > 0) {
    lines.push(...externalComments)
  }

  // Emit entity blocks
  for (const t of tables) {
    const entityId = entityIdMap.get(t.name)!
    if (entityId !== t.name) {
      lines.push(`    %% table: ${sanitizeMermaidLabel(t.name)}`)
    }
    lines.push(`    ${entityId} {`)
    const usedColNames = new Set<string>()
    for (const col of t.columns ?? []) {
      let colType = sanitizeMermaidType(col.dataType)
      if (/^(pk|fk|uk)$/i.test(colType)) {
        colType = `${colType}_type`
      }
      let baseColName = sanitizeMermaidIdent(col.name, 'col')
      if (/^(pk|fk|uk)$/i.test(baseColName)) {
        baseColName = `${baseColName}_col`
      }
      let colName = baseColName
      let colSuffix = 2
      while (usedColNames.has(colName)) {
        colName = `${baseColName}_${colSuffix++}`
      }
      usedColNames.add(colName)
      const keys: string[] = []
      if (col.isPrimaryKey) keys.push('PK')
      if (col.isForeignKey) keys.push('FK')
      if (!col.isPrimaryKey && col.isUnique) keys.push('UK')
      const keyPart = keys.length > 0 ? ` ${keys.join(', ')}` : ''
      const commentPart = col.comment ? ` "${sanitizeMermaidLabel(col.comment)}"` : ''
      lines.push(`        ${colType} ${colName}${keyPart}${commentPart}`)
    }
    lines.push('    }')
  }

  return lines.join('\n')
}
