<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, shallowRef, watch } from 'vue'
import {
  AlertTriangle,
  ArrowRight,
  Check,
  Code2,
  Copy,
  Database,
  Download,
  ExternalLink,
  Eye,
  KeyRound,
  Layers,
  LayoutGrid,
  Link2,
  Loader2,
  Maximize2,
  Network,
  RefreshCw,
  Search,
  Table2,
  Wrench,
  X,
  ZoomIn,
  ZoomOut,
} from 'lucide-vue-next'
import { api, parseAppError } from '@/api/client'
import {
  EngineType,
  ErrorCode,
  type AppError,
  type EREdge,
  type ERGraphResult,
  type ERTableNode,
} from '@/api/types'
import { useI18n, type MessageKey } from '@/i18n'
import { useConnectionsStore } from '@/stores/connections'
import { useSchemaStore } from '@/stores/schema'
import { useSettingsStore } from '@/stores/settings'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore, type ERTab } from '@/stores/workspace'
import { copyToClipboard } from '@/utils/clipboard'
import {
  buildCardinalityMarkerPath,
  computeEREdgeRoutes,
  computeERHighlights,
  computeERLayout,
  computeGraphBounds,
  createPositionMap,
  ER_CARD_EMPTY_BODY_HEIGHT,
  ER_CARD_FOOTER_HEIGHT,
  ER_CARD_HEADER_HEIGHT,
  ER_CARD_ROW_HEIGHT,
  ER_CARD_WIDTH,
  exportERToMermaid,
  exportERToSVG,
  getPosition,
  getVisibleColumns,
  mergeERPositions,
  normalizeCardinality,
  setPosition,
  type EREdgeRoute,
  type ERPositionMap,
} from '@/utils/erLayout'
import { engineLabel, envColorHex, formatDuration } from '@/utils/format'

const MIN_ZOOM = 0.25
const MAX_ZOOM = 2.0
const ZOOM_STEP = 0.15

const props = withDefaults(
  defineProps<{
    tab: ERTab
    active?: boolean
  }>(),
  {
    active: true,
  },
)

const { t, locale } = useI18n()
const connStore = useConnectionsStore()
const schemaStore = useSchemaStore()
const settingsStore = useSettingsStore()
const wsStore = useWorkspaceStore()
const uiStore = useUiStore()

const canvasRef = ref<HTMLElement | null>(null)
const selectedDb = ref(props.tab.database)
const selectedSchema = ref(props.tab.schema)
const loading = ref(false)
const error = ref<AppError | null>(null)
const errorMessageKey = ref<MessageKey | null>(null)
const errorMessageText = computed(() =>
  errorMessageKey.value ? t(errorMessageKey.value) : (error.value?.message ?? ''),
)
const graph = ref<ERGraphResult | null>(null)
const positions = shallowRef<ERPositionMap>(createPositionMap())
const configChangedStale = ref(false)
const zoom = ref(1)
const panX = ref(0)
const panY = ref(0)
const searchQuery = ref('')
const showTypes = ref(true)
const keysOnly = ref(false)
const selectedTableName = ref('')
const selectedEdgeId = ref('')
const draggingTable = ref('')
const panningCanvas = ref(false)
const copiedMermaid = ref(false)
const copiedSvg = ref(false)
const exportedSvg = ref(false)
const warningsExpanded = ref(false)
const externalEdgesExpanded = ref(false)

let loadSeq = 0
let pendingInitialFit = false
let fixedDbSwitched = false
let connectingInternally = false
let connectingBeforeEpoch = 0
let cleanupActivePointer: (() => void) | null = null
let suppressNextCardClick = false
let suppressClickTimer: ReturnType<typeof setTimeout> | null = null
let copiedMermaidTimer: ReturnType<typeof setTimeout> | null = null
let copiedSvgTimer: ReturnType<typeof setTimeout> | null = null
let exportedSvgTimer: ReturnType<typeof setTimeout> | null = null

const conn = computed(() => connStore.getConnection(props.tab.connectionId))
const activeConn = computed(() => connStore.getActive(props.tab.connectionId))
const caps = computed(() => activeConn.value?.capabilities)
const dialect = computed(() => graph.value?.engine || activeConn.value?.detectedType || conn.value?.driver)
const envHex = computed(() => envColorHex(conn.value?.envColor))

const hasDatabases = computed(() =>
  activeConn.value
    ? activeConn.value.capabilities.hasDatabases !== false
    : conn.value?.driver !== EngineType.EngineSQLite,
)

const hasSchemas = computed(() =>
  activeConn.value
    ? Boolean(activeConn.value.capabilities.hasSchemas)
    : conn.value?.driver === EngineType.EnginePostgres || conn.value?.driver === EngineType.EngineOracle,
)

const isFixedDatabase = computed(() =>
  Boolean(activeConn.value?.capabilities.fixedDatabase || conn.value?.driver === EngineType.EngineOracle),
)

const effectiveDb = computed(() => {
  if (!hasDatabases.value) {
    return schemaStore.resolveEffectiveDatabase(props.tab.connectionId, selectedDb.value || props.tab.database || 'main')
  }
  if (isFixedDatabase.value) {
    return (
      conn.value?.params.defaultDatabase ||
      activeConn.value?.currentDb ||
      selectedDb.value ||
      props.tab.database ||
      ''
    )
  }
  return selectedDb.value || props.tab.database || activeConn.value?.currentDb || conn.value?.params.defaultDatabase || ''
})

const availableSchemas = computed<string[]>(() => {
  if (!hasSchemas.value || !effectiveDb.value) return []
  const list = schemaStore.schemasMap[schemaStore.dbKey(props.tab.connectionId, effectiveDb.value)] ?? []
  if (selectedSchema.value && !list.includes(selectedSchema.value)) {
    return [selectedSchema.value, ...list]
  }
  return list
})

const tables = computed<ERTableNode[]>(() => graph.value?.tables ?? [])
const edges = computed<EREdge[]>(() => graph.value?.edges ?? [])
const warnings = computed<string[]>(() => (graph.value?.warnings ?? []).filter(Boolean))

const externalEdges = computed<EREdge[]>(() => edges.value.filter((e) => e.externalTarget))
const externalEdgesByTable = computed<Map<string, EREdge[]>>(() => {
  const map = new Map<string, EREdge[]>()
  for (const e of externalEdges.value) {
    const list = map.get(e.sourceTable)
    if (list) list.push(e)
    else map.set(e.sourceTable, [e])
  }
  return map
})

const edgeRoutes = computed<EREdgeRoute[]>(() => {
  if (!graph.value) return []
  return computeEREdgeRoutes(graph.value, positions.value, {
    keysOnly: keysOnly.value,
    cardWidth: ER_CARD_WIDTH,
  })
})

const highlights = computed(() => {
  if (!graph.value) {
    return {
      active: false,
      highlightedTables: new Set<string>(),
      highlightedEdgeIds: new Set<string>(),
      matchedTables: new Set<string>(),
    }
  }
  return computeERHighlights(graph.value, {
    selectedTable: selectedTableName.value || undefined,
    selectedEdgeId: selectedEdgeId.value || undefined,
    searchQuery: searchQuery.value,
  })
})

const selectedTable = computed<ERTableNode | null>(() => {
  if (!selectedTableName.value) return null
  return tables.value.find((t) => t.name === selectedTableName.value) ?? null
})

const selectedEdge = computed<EREdge | null>(() => {
  if (!selectedEdgeId.value) return null
  return edges.value.find((e) => e.id === selectedEdgeId.value) ?? null
})

const selectedTableOutgoingEdges = computed<EREdge[]>(() => {
  if (!selectedTable.value) return []
  return edges.value.filter((e) => e.sourceTable === selectedTable.value!.name)
})

const selectedTableIncomingEdges = computed<EREdge[]>(() => {
  if (!selectedTable.value) return []
  return edges.value.filter(
    (e) => !e.externalTarget && e.targetTable === selectedTable.value!.name && e.sourceTable !== selectedTable.value!.name,
  )
})

const zoomPercent = computed(() => Math.round(zoom.value * 100))

const resolvedTheme = computed<'light' | 'dark'>(() => {
  if (settingsStore.theme === 'dark') return 'dark'
  if (settingsStore.theme === 'light') return 'light'
  if (typeof document !== 'undefined' && document.documentElement.dataset.theme === 'dark') {
    return 'dark'
  }
  return 'light'
})

const canvasBgStyle = computed(() => {
  const step = Math.max(10, Math.round(20 * zoom.value))
  const ox = Math.round(panX.value % step)
  const oy = Math.round(panY.value % step)
  return {
    backgroundImage: 'radial-gradient(var(--border-strong) 1px, transparent 1px)',
    backgroundSize: `${step}px ${step}px`,
    backgroundPosition: `${ox}px ${oy}px`,
  }
})

const stageTransformStyle = computed(() => ({
  transform: `translate(${panX.value}px, ${panY.value}px) scale(${zoom.value})`,
  transformOrigin: '0 0',
}))

function clampZoom(next: number): number {
  return Math.round(Math.min(MAX_ZOOM, Math.max(MIN_ZOOM, next)) * 100) / 100
}

function syncTabMetadata(db: string, schema: string) {
  const scopeLabel = [db || conn.value?.name || '', schema].filter(Boolean).join('.')
  wsStore.setERTabState(props.tab.id, {
    database: db,
    schema,
    title: scopeLabel ? t('tools.er.tabTitleWithScope', { scope: scopeLabel }) : t('tools.er.tabTitle'),
  })
}

function applyAutoLayout(shouldFit = true) {
  if (!graph.value) return
  pendingInitialFit = false
  const layout = computeERLayout(graph.value, { keysOnly: keysOnly.value })
  positions.value = createPositionMap(layout.positions)
  if (shouldFit) {
    fitToCanvas()
  }
}

function fitToCanvas() {
  pendingInitialFit = false
  if (tables.value.length === 0) {
    zoom.value = 1
    panX.value = 0
    panY.value = 0
    return
  }
  const viewportW = canvasRef.value?.clientWidth || 960
  const viewportH = canvasRef.value?.clientHeight || 560
  const bounds = computeGraphBounds(tables.value, positions.value, {
    keysOnly: keysOnly.value,
    cardWidth: ER_CARD_WIDTH,
  })
  if (bounds.width <= 0 || bounds.height <= 0) {
    zoom.value = 1
    panX.value = 24
    panY.value = 24
    return
  }
  const scaleX = (viewportW - 32) / bounds.width
  const scaleY = (viewportH - 32) / bounds.height
  const nextZoom = clampZoom(Math.min(1, scaleX, scaleY))
  zoom.value = nextZoom
  panX.value = Math.round((viewportW - bounds.width * nextZoom) / 2 - bounds.minX * nextZoom)
  panY.value = Math.round((viewportH - bounds.height * nextZoom) / 2 - bounds.minY * nextZoom)
}

function zoomBy(delta: number, anchorX?: number, anchorY?: number) {
  pendingInitialFit = false
  const prevZoom = zoom.value
  const nextZoom = clampZoom(prevZoom + delta)
  if (nextZoom === prevZoom) return
  const cx = anchorX ?? (canvasRef.value?.clientWidth || 960) / 2
  const cy = anchorY ?? (canvasRef.value?.clientHeight || 560) / 2
  const worldX = (cx - panX.value) / prevZoom
  const worldY = (cy - panY.value) / prevZoom
  zoom.value = nextZoom
  panX.value = Math.round(cx - worldX * nextZoom)
  panY.value = Math.round(cy - worldY * nextZoom)
}

function onWheelZoom(ev: WheelEvent) {
  const rect = canvasRef.value?.getBoundingClientRect()
  const ax = rect ? ev.clientX - rect.left : undefined
  const ay = rect ? ev.clientY - rect.top : undefined
  const delta = ev.deltaY < 0 ? 0.1 : -0.1
  zoomBy(delta, ax, ay)
}

function stopActivePointer() {
  if (cleanupActivePointer) {
    cleanupActivePointer()
    cleanupActivePointer = null
  }
  draggingTable.value = ''
  panningCanvas.value = false
}

function onCanvasPointerDown(ev: PointerEvent) {
  if (ev.button !== 0) return
  const target = ev.target as HTMLElement | null
  if (target?.closest('[data-er-interactive="true"]')) return

  stopActivePointer()
  const startX = ev.clientX
  const startY = ev.clientY
  const origPanX = panX.value
  const origPanY = panY.value
  let moved = false
  panningCanvas.value = true

  const onMove = (moveEv: PointerEvent) => {
    const dx = moveEv.clientX - startX
    const dy = moveEv.clientY - startY
    if (!moved && Math.hypot(dx, dy) > 3) {
      moved = true
      pendingInitialFit = false
    }
    panX.value = Math.round(origPanX + dx)
    panY.value = Math.round(origPanY + dy)
  }

  const onUp = () => {
    stopActivePointer()
    if (!moved) {
      clearSelection()
    }
  }

  window.addEventListener('pointermove', onMove)
  window.addEventListener('pointerup', onUp)
  window.addEventListener('pointercancel', onUp)
  cleanupActivePointer = () => {
    window.removeEventListener('pointermove', onMove)
    window.removeEventListener('pointerup', onUp)
    window.removeEventListener('pointercancel', onUp)
  }
}

function onCardPointerDown(ev: PointerEvent, tableName: string) {
  if (ev.button !== 0) return
  const pos = getPosition(positions.value, tableName)
  if (!pos) return

  stopActivePointer()
  const startX = ev.clientX
  const startY = ev.clientY
  const origX = pos.x
  const origY = pos.y
  let moved = false
  draggingTable.value = tableName

  const onMove = (moveEv: PointerEvent) => {
    const rawDx = moveEv.clientX - startX
    const rawDy = moveEv.clientY - startY
    if (!moved && Math.hypot(rawDx, rawDy) > 2) {
      moved = true
      pendingInitialFit = false
    }
    const nextX = Math.round(origX + rawDx / zoom.value)
    const nextY = Math.round(origY + rawDy / zoom.value)
    positions.value = setPosition(positions.value, tableName, { x: nextX, y: nextY })
  }

  const onUp = () => {
    stopActivePointer()
    if (moved) {
      suppressNextCardClick = true
      if (suppressClickTimer) clearTimeout(suppressClickTimer)
      suppressClickTimer = setTimeout(() => {
        suppressNextCardClick = false
        suppressClickTimer = null
      }, 0)
    } else {
      selectTable(tableName)
    }
  }

  window.addEventListener('pointermove', onMove)
  window.addEventListener('pointerup', onUp)
  window.addEventListener('pointercancel', onUp)
  cleanupActivePointer = () => {
    window.removeEventListener('pointermove', onMove)
    window.removeEventListener('pointerup', onUp)
    window.removeEventListener('pointercancel', onUp)
  }
}

function selectTable(tableName: string) {
  selectedEdgeId.value = ''
  selectedTableName.value = tableName
}

function onCardClick(tableName: string) {
  if (suppressNextCardClick) {
    suppressNextCardClick = false
    if (suppressClickTimer) {
      clearTimeout(suppressClickTimer)
      suppressClickTimer = null
    }
    return
  }
  selectTable(tableName)
}

function selectEdge(edgeId: string) {
  selectedTableName.value = ''
  selectedEdgeId.value = edgeId
}

function clearSelection() {
  selectedTableName.value = ''
  selectedEdgeId.value = ''
}

function isTableDimmed(tableName: string): boolean {
  return highlights.value.active && !highlights.value.highlightedTables.has(tableName)
}

function isEdgeDimmed(edgeId: string): boolean {
  return highlights.value.active && !highlights.value.highlightedEdgeIds.has(edgeId)
}

function isEdgeHighlighted(edgeId: string): boolean {
  if (selectedEdgeId.value === edgeId) return true
  return highlights.value.active && highlights.value.highlightedEdgeIds.has(edgeId)
}

function tableCardStyle(tableName: string) {
  const pos = getPosition(positions.value, tableName) ?? { x: 0, y: 0 }
  return {
    left: `${pos.x}px`,
    top: `${pos.y}px`,
    width: `${ER_CARD_WIDTH}px`,
  }
}

function formatEdgeTarget(edge: EREdge): string {
  return edge.targetSchema ? `${edge.targetSchema}.${edge.targetTable}` : edge.targetTable
}

function openBrowse(tableName: string) {
  if (!tableName || connStore.isPendingTeardown(props.tab.connectionId)) return
  const targetDb = graph.value?.database || effectiveDb.value
  const targetSchema = hasSchemas.value ? (graph.value?.schema ?? selectedSchema.value) : ''
  void wsStore.openTableBrowse(props.tab.connectionId, targetDb, targetSchema, tableName)
}

function openDesigner(tableName: string) {
  if (!tableName || connStore.isPendingTeardown(props.tab.connectionId)) return
  const targetDb = graph.value?.database || effectiveDb.value
  const targetSchema = hasSchemas.value ? (graph.value?.schema ?? selectedSchema.value) : ''
  void wsStore.openTableDesigner(props.tab.connectionId, targetDb, targetSchema, tableName)
}

function openNewTableDesigner() {
  if (connStore.isPendingTeardown(props.tab.connectionId)) return
  const targetDb = graph.value?.database || effectiveDb.value
  const targetSchema = hasSchemas.value ? (graph.value?.schema ?? selectedSchema.value) : ''
  void wsStore.openTableDesigner(props.tab.connectionId, targetDb, targetSchema, '')
}

async function copyMermaid() {
  if (!graph.value) return
  const text = exportERToMermaid(graph.value)
  const ok = await copyToClipboard(text)
  if (ok) {
    copiedMermaid.value = true
    if (copiedMermaidTimer) clearTimeout(copiedMermaidTimer)
    copiedMermaidTimer = setTimeout(() => {
      copiedMermaid.value = false
    }, 1800)
    uiStore.notify(
      'success',
      t('tools.er.copiedMermaidTitle'),
      t('tools.er.copiedMermaidDetail', { tables: tables.value.length, edges: edges.value.length }),
    )
  } else {
    uiStore.notify('error', t('tools.er.copyMermaidFailed'))
  }
}

function buildSvgMarkup(): string {
  if (!graph.value) return ''
  const targetDb = graph.value.database || effectiveDb.value
  const targetSchema = hasSchemas.value ? (graph.value.schema ?? selectedSchema.value) : ''
  const scope = [targetDb, targetSchema].filter(Boolean).join('.')
  return exportERToSVG(graph.value, positions.value, {
    keysOnly: keysOnly.value,
    showTypes: showTypes.value,
    theme: resolvedTheme.value,
    title: `Hesper ER Diagram - ${scope || conn.value?.name || 'schema'}`,
  })
}

async function copySvgSource() {
  if (!graph.value) return
  const svg = buildSvgMarkup()
  const ok = await copyToClipboard(svg)
  if (ok) {
    copiedSvg.value = true
    if (copiedSvgTimer) clearTimeout(copiedSvgTimer)
    copiedSvgTimer = setTimeout(() => {
      copiedSvg.value = false
    }, 1800)
    uiStore.notify('success', t('tools.er.copiedSvgTitle'))
  } else {
    uiStore.notify('error', t('tools.er.copySvgFailed'))
  }
}

async function exportSvgFile() {
  if (!graph.value) return
  const svg = buildSvgMarkup()
  const targetDb = graph.value.database || effectiveDb.value
  const targetSchema = hasSchemas.value ? (graph.value.schema ?? selectedSchema.value) : ''
  const rawName = [targetDb || conn.value?.name || 'er', targetSchema]
    .filter(Boolean)
    .join('_')
    .replace(/[^A-Za-z0-9._-]/g, '_')
  const filename = `${rawName || 'er_diagram'}_er.svg`

  let downloaded = false
  if (typeof document !== 'undefined' && typeof URL !== 'undefined' && typeof URL.createObjectURL === 'function') {
    try {
      const blob = new Blob([svg], { type: 'image/svg+xml;charset=utf-8' })
      const url = URL.createObjectURL(blob)
      const a = document.createElement('a')
      a.href = url
      a.download = filename
      a.style.display = 'none'
      document.body.appendChild(a)
      a.click()
      document.body.removeChild(a)
      if (typeof URL.revokeObjectURL === 'function') {
        URL.revokeObjectURL(url)
      }
      downloaded = true
    } catch {
      downloaded = false
    }
  }

  if (downloaded) {
    exportedSvg.value = true
    if (exportedSvgTimer) clearTimeout(exportedSvgTimer)
    exportedSvgTimer = setTimeout(() => {
      exportedSvg.value = false
    }, 1800)
    uiStore.notify('success', t('tools.er.exportedSvgTitle'), filename)
    return
  }

  const copied = await copyToClipboard(svg)
  if (copied) {
    exportedSvg.value = true
    if (exportedSvgTimer) clearTimeout(exportedSvgTimer)
    exportedSvgTimer = setTimeout(() => {
      exportedSvg.value = false
    }, 1800)
    uiStore.notify('info', t('tools.er.copiedSvgFallbackTitle'), t('tools.er.copiedSvgFallbackDetail'))
  } else {
    uiStore.notify('error', t('tools.er.exportSvgFailed'))
  }
}

async function loadERGraph(opts?: { overrideSchema?: string; preservePositions?: boolean }) {
  const connId = props.tab.connectionId
  if (!connId || connStore.isPendingTeardown(connId)) return

  const seq = ++loadSeq
  loading.value = true
  error.value = null
  errorMessageKey.value = null
  configChangedStale.value = false

  let startEpoch = connStore.getConnectionEpoch(connId)
  const isCurrent = () =>
    seq === loadSeq &&
    !connStore.isPendingTeardown(connId) &&
    connStore.getConnectionEpoch(connId) === startEpoch

  try {
    let active = connStore.getActive(connId)
    if (!active) {
      connectingBeforeEpoch = connStore.getConnectionEpoch(connId)
      connectingInternally = true
      try {
        const connected = await connStore.connect(connId)
        if (seq !== loadSeq || connStore.isPendingTeardown(connId)) return
        active = connected ?? undefined
      } finally {
        connectingInternally = false
      }
      // Capture epoch after our own connect() finishes so subsequent config edits invalidate this load.
      startEpoch = connStore.getConnectionEpoch(connId)
    }
    if (!active) {
      errorMessageKey.value = 'tools.er.errConnectFailed'
      error.value = {
        code: ErrorCode.ErrConnectionFailed,
        message: t('tools.er.errConnectFailed'),
        retrySafe: true,
      }
      return
    }

    const usesDbs = active.capabilities.hasDatabases !== false
    const usesSchemas = Boolean(active.capabilities.hasSchemas)
    const fixedDb = Boolean(active.capabilities.fixedDatabase || conn.value?.driver === EngineType.EngineOracle)
    const prevDb = selectedDb.value || props.tab.database

    let nextDb = usesDbs
      ? fixedDb
        ? conn.value?.params.defaultDatabase || active.currentDb || ''
        : selectedDb.value || props.tab.database || active.currentDb || conn.value?.params.defaultDatabase || ''
      : schemaStore.resolveEffectiveDatabase(connId, selectedDb.value || props.tab.database || 'main')

    const didSwitchFixedDb = fixedDb && (fixedDbSwitched || (Boolean(prevDb) && Boolean(nextDb) && prevDb !== nextDb))
    fixedDbSwitched = false

    if (usesDbs && !nextDb) {
      try {
        await schemaStore.loadDatabases(connId)
        if (!isCurrent()) return
        const dbs = schemaStore.databasesMap[connId] ?? []
        const firstUser = dbs.find((d) => !d.isSystem)
        nextDb = active.currentDb || firstUser?.name || dbs[0]?.name || ''
      } catch {
        if (!isCurrent()) return
      }
    }
    selectedDb.value = nextDb

    let nextSchema = ''
    if (usesSchemas) {
      const dKey = schemaStore.dbKey(connId, nextDb)
      let schList = schemaStore.schemasMap[dKey] ?? []
      if (schList.length === 0 && nextDb) {
        try {
          const loaded = await schemaStore.loadSchemas(connId, nextDb)
          if (!isCurrent()) return
          schList = loaded ?? schemaStore.schemasMap[dKey] ?? []
        } catch {
          if (!isCurrent()) return
        }
      }
      const requested =
        opts?.overrideSchema !== undefined ? opts.overrideSchema : selectedSchema.value || props.tab.schema
      const keepRequested =
        Boolean(requested) && (!didSwitchFixedDb || schList.length === 0 || schList.includes(requested))
      if (keepRequested) {
        nextSchema = requested
      } else {
        nextSchema =
          (active.currentSchema && schList.includes(active.currentSchema) ? active.currentSchema : '') ||
          schemaStore.resolveDefaultSchema(schList) ||
          schList[0] ||
          ''
      }
    }
    selectedSchema.value = nextSchema
    syncTabMetadata(nextDb, nextSchema)

    if (usesSchemas && !nextSchema) {
      graph.value = null
      positions.value = createPositionMap()
      clearSelection()
      errorMessageKey.value = 'tools.er.errNoSchema'
      error.value = {
        code: ErrorCode.ErrInvalidArgument,
        message: t('tools.er.errNoSchema'),
        retrySafe: true,
      }
      return
    }

    const scopeChanged =
      Boolean(graph.value) &&
      (graph.value!.database !== nextDb || (usesSchemas && (graph.value!.schema ?? '') !== nextSchema))
    if (scopeChanged) {
      graph.value = null
      positions.value = createPositionMap()
      clearSelection()
    }

    const res = await api.getSchemaERGraph({
      connectionId: connId,
      database: nextDb,
      schema: usesSchemas ? nextSchema : '',
    })
    if (!isCurrent()) return

    graph.value = res
    warningsExpanded.value = false
    externalEdgesExpanded.value = false

    if (opts?.preservePositions && Object.keys(positions.value).length > 0) {
      const auto = computeERLayout(res, { keysOnly: keysOnly.value })
      positions.value = mergeERPositions(res.tables, positions.value, auto.positions, {
        keysOnly: keysOnly.value,
      })
    } else {
      applyAutoLayout(false)
      await nextTick()
      if (!isCurrent()) return
      const hasVisibleSize = (canvasRef.value?.clientWidth ?? 0) > 0 && (canvasRef.value?.clientHeight ?? 0) > 0
      if (props.active || hasVisibleSize) {
        pendingInitialFit = false
        fitToCanvas()
      } else {
        pendingInitialFit = true
      }
    }

    if (selectedTableName.value && !res.tables.some((t) => t.name === selectedTableName.value)) {
      selectedTableName.value = ''
    }
    if (selectedEdgeId.value && !res.edges.some((e) => e.id === selectedEdgeId.value)) {
      selectedEdgeId.value = ''
    }
  } catch (err) {
    if (!isCurrent()) return
    errorMessageKey.value = null
    error.value = parseAppError(err)
  } finally {
    if (seq === loadSeq) {
      loading.value = false
    }
  }
}

function onSchemaChange(nextSchema: string) {
  if (nextSchema === selectedSchema.value) return
  selectedSchema.value = nextSchema
  graph.value = null
  positions.value = createPositionMap()
  clearSelection()
  void loadERGraph({ overrideSchema: nextSchema, preservePositions: false })
}

watch(
  () => props.tab.schema,
  (next) => {
    if (next && next !== selectedSchema.value) {
      selectedSchema.value = next
    }
  },
)

watch(
  () => connStore.getConnectionEpoch(props.tab.connectionId),
  (nextEpoch, prevEpoch) => {
    if (nextEpoch === prevEpoch) return
    if (connectingInternally && nextEpoch === connectingBeforeEpoch + 1) return
    loadSeq++
    loading.value = false
    pendingInitialFit = false
    graph.value = null
    positions.value = createPositionMap()
    clearSelection()
    error.value = null
    errorMessageKey.value = null
    configChangedStale.value = true
    if (isFixedDatabase.value) {
      const updatedDb = conn.value?.params.defaultDatabase || activeConn.value?.currentDb || ''
      if (updatedDb && updatedDb !== selectedDb.value) {
        fixedDbSwitched = true
        selectedDb.value = updatedDb
        syncTabMetadata(updatedDb, selectedSchema.value)
      }
    }
  },
  { flush: 'sync' },
)

watch(
  () => props.active,
  async (isActive) => {
    if (!isActive || !pendingInitialFit) return
    await nextTick()
    if (!props.active || !pendingInitialFit) return
    pendingInitialFit = false
    fitToCanvas()
  },
)

watch(locale, () => {
  const db = graph.value?.database || selectedDb.value || props.tab.database
  const schema = hasSchemas.value ? (graph.value?.schema ?? selectedSchema.value) : ''
  syncTabMetadata(db, schema)
})

onMounted(() => {
  void loadERGraph()
})

onBeforeUnmount(() => {
  loadSeq++
  stopActivePointer()
  suppressNextCardClick = false
  if (suppressClickTimer) clearTimeout(suppressClickTimer)
  if (copiedMermaidTimer) clearTimeout(copiedMermaidTimer)
  if (copiedSvgTimer) clearTimeout(copiedSvgTimer)
  if (exportedSvgTimer) clearTimeout(exportedSvgTimer)
})
</script>

<template>
  <div data-testid="er-diagram-view" class="flex-1 min-h-0 flex flex-col overflow-hidden bg-canvas select-none">
    <!-- Top Toolbar -->
    <div
      data-testid="er-toolbar"
      class="px-3.5 py-2 border-b border-border bg-surface flex flex-wrap items-center justify-between gap-2 shrink-0"
    >
      <!-- Context & Schema Switcher -->
      <div class="flex flex-wrap items-center gap-2 min-w-0">
        <span class="w-2 h-2 rounded-full shrink-0" :style="{ background: envHex }" />
        <Network class="w-4 h-4 text-accent shrink-0" />
        <span class="text-xs font-semibold text-ink truncate max-w-[160px]" :title="conn?.name || tab.connectionId">
          {{ conn?.name || tab.connectionId }}
        </span>
        <span
          v-if="dialect"
          class="px-1.5 py-0.5 rounded bg-subtle text-[10px] font-medium text-ink-secondary shrink-0"
        >
          {{ engineLabel(dialect) }}
        </span>
        <span v-if="effectiveDb" class="text-xs text-ink-secondary font-mono-tabular truncate max-w-[140px]">
          <Database class="w-3 h-3 inline -mt-0.5 mr-0.5 text-ink-muted" />
          {{ effectiveDb }}
        </span>

        <!-- Schema Switcher (PostgreSQL / Oracle) -->
        <div v-if="hasSchemas" class="flex items-center gap-1">
          <Layers class="w-3.5 h-3.5 text-ink-muted shrink-0" />
          <select
            data-testid="er-schema-select"
            :value="selectedSchema"
            class="input-field select-xs min-w-[116px] max-w-[180px]"
            :aria-label="t('tools.er.selectSchemaAria')"
            :disabled="loading"
            @change="onSchemaChange(($event.target as HTMLSelectElement).value)"
          >
            <option v-if="availableSchemas.length === 0" value="">{{ t('tools.er.noSchemaOption') }}</option>
            <option v-for="sch in availableSchemas" :key="sch" :value="sch">
              {{ sch }}
            </option>
          </select>
        </div>

        <span
          v-if="graph"
          data-testid="er-stats-badge"
          class="px-2 py-0.5 rounded-full bg-subtle text-[11px] font-mono-tabular text-ink-secondary shrink-0"
        >
          {{ t('tools.er.statsBadge', { tables: tables.length, edges: edges.length, duration: formatDuration(graph.durationMs) }) }}
        </span>
      </div>

      <!-- Canvas Controls & Export Actions -->
      <div class="flex flex-wrap items-center gap-1.5">
        <!-- Table / Column Search -->
        <div class="relative flex items-center">
          <Search class="w-3.5 h-3.5 text-ink-muted absolute left-2 pointer-events-none" />
          <input
            v-model="searchQuery"
            data-testid="er-search-input"
            type="text"
            class="input-field input-field-sm !h-7 !pl-7 !pr-6 w-40 text-xs"
            :placeholder="t('tools.er.searchPlaceholder')"
          />
          <button
            v-if="searchQuery"
            type="button"
            data-testid="er-search-clear-btn"
            class="absolute right-1.5 p-0.5 border-0 bg-transparent text-ink-muted hover:text-ink cursor-pointer"
            :title="t('tools.er.clearSearchTitle')"
            @click="searchQuery = ''"
          >
            <X class="w-3 h-3" />
          </button>
        </div>
        <span
          v-if="searchQuery.trim() && graph"
          data-testid="er-search-match-count"
          class="text-[11px] font-mono-tabular text-accent-text bg-accent-soft px-1.5 py-0.5 rounded"
        >
          {{ t('tools.er.searchMatchCount', { matched: highlights.matchedTables.size, total: tables.length }) }}
        </span>

        <!-- Display Toggles -->
        <button
          type="button"
          data-testid="er-toggle-types-btn"
          class="btn btn-xs"
          :class="showTypes ? 'btn-active' : ''"
          :title="t('tools.er.showTypesTitle')"
          @click="showTypes = !showTypes"
        >
          {{ t('tools.er.showTypesBtn') }}
        </button>
        <button
          type="button"
          data-testid="er-toggle-keys-btn"
          class="btn btn-xs"
          :class="keysOnly ? 'btn-active' : ''"
          :title="t('tools.er.keysOnlyTitle')"
          @click="keysOnly = !keysOnly"
        >
          <KeyRound class="w-3 h-3" />
          {{ t('tools.er.keysOnlyBtn') }}
        </button>

        <span class="w-px h-4 bg-border mx-0.5" />

        <!-- Auto Layout & Zoom Controls -->
        <button
          type="button"
          data-testid="er-auto-layout-btn"
          class="btn btn-xs"
          :disabled="!graph || tables.length === 0"
          :title="t('tools.er.autoLayoutTitle')"
          @click="applyAutoLayout(true)"
        >
          <LayoutGrid class="w-3.5 h-3.5" />
          {{ t('tools.er.autoLayoutBtn') }}
        </button>

        <div class="inline-flex items-center rounded-md border border-border bg-elevated overflow-hidden">
          <button
            type="button"
            data-testid="er-zoom-out-btn"
            class="h-6 w-6 flex items-center justify-center border-0 bg-transparent text-ink-secondary hover:bg-subtle cursor-pointer disabled:opacity-40"
            :disabled="zoom <= MIN_ZOOM"
            :title="t('tools.er.zoomOutTitle')"
            @click="zoomBy(-ZOOM_STEP)"
          >
            <ZoomOut class="w-3.5 h-3.5" />
          </button>
          <span
            data-testid="er-zoom-readout"
            class="px-1.5 text-[11px] font-mono-tabular text-ink min-w-[42px] text-center border-x border-border"
          >
            {{ zoomPercent }}%
          </span>
          <button
            type="button"
            data-testid="er-zoom-in-btn"
            class="h-6 w-6 flex items-center justify-center border-0 bg-transparent text-ink-secondary hover:bg-subtle cursor-pointer disabled:opacity-40"
            :disabled="zoom >= MAX_ZOOM"
            :title="t('tools.er.zoomInTitle')"
            @click="zoomBy(ZOOM_STEP)"
          >
            <ZoomIn class="w-3.5 h-3.5" />
          </button>
        </div>

        <button
          type="button"
          data-testid="er-fit-canvas-btn"
          class="btn btn-xs"
          :disabled="!graph || tables.length === 0"
          :title="t('tools.er.fitCanvasTitle')"
          @click="fitToCanvas"
        >
          <Maximize2 class="w-3 h-3" />
          {{ t('tools.er.fitCanvasBtn') }}
        </button>

        <span class="w-px h-4 bg-border mx-0.5" />

        <!-- Exporters & Refresh -->
        <button
          type="button"
          data-testid="er-copy-mermaid-btn"
          class="btn btn-xs"
          :disabled="!graph || tables.length === 0"
          :title="t('tools.er.copyMermaidTitle')"
          @click="copyMermaid"
        >
          <Check v-if="copiedMermaid" class="w-3.5 h-3.5 text-success" />
          <Code2 v-else class="w-3.5 h-3.5" />
          {{ t('tools.er.copyMermaidBtn') }}
        </button>
        <button
          type="button"
          data-testid="er-export-svg-btn"
          class="btn btn-xs"
          :disabled="!graph || tables.length === 0"
          :title="t('tools.er.exportSvgTitle')"
          @click="exportSvgFile"
        >
          <Check v-if="exportedSvg" class="w-3.5 h-3.5 text-success" />
          <Download v-else class="w-3.5 h-3.5" />
          {{ t('tools.er.exportSvgBtn') }}
        </button>
        <button
          type="button"
          data-testid="er-copy-svg-btn"
          class="btn btn-xs btn-icon-xs"
          :disabled="!graph || tables.length === 0"
          :title="t('tools.er.copySvgTitle')"
          @click="copySvgSource"
        >
          <Check v-if="copiedSvg" class="w-3 h-3 text-success" />
          <Copy v-else class="w-3 h-3" />
        </button>
        <button
          type="button"
          data-testid="er-refresh-btn"
          class="btn btn-xs"
          :disabled="loading"
          :title="t('tools.er.refreshTitle')"
          @click="loadERGraph({ preservePositions: true })"
        >
          <RefreshCw class="w-3.5 h-3.5" :class="loading ? 'animate-spin' : ''" />
          {{ t('tools.common.refresh') }}
        </button>
      </div>
    </div>

    <!-- Honest Status Banners: Truncation / Warnings / External FKs -->
    <div
      v-if="graph?.truncated"
      data-testid="er-truncated-banner"
      class="px-3.5 py-1.5 border-b border-warning/30 bg-warning-soft text-warning text-xs flex items-center gap-2 shrink-0"
    >
      <AlertTriangle class="w-3.5 h-3.5 shrink-0" />
      <span>
        {{ t('tools.er.truncatedPrefix') }}<strong>{{ graph.totalTables }}</strong>{{ t('tools.er.truncatedMid') }}<strong>{{ tables.length }}</strong>{{ t('tools.er.truncatedSuffix') }}
      </span>
    </div>

    <div
      v-if="warnings.length > 0"
      data-testid="er-warnings-banner"
      class="px-3.5 py-1.5 border-b border-warning/25 bg-warning-soft/70 text-warning text-xs shrink-0"
    >
      <div class="flex items-start justify-between gap-2">
        <div class="flex items-start gap-2 min-w-0">
          <AlertTriangle class="w-3.5 h-3.5 mt-0.5 shrink-0" />
          <div class="space-y-0.5 min-w-0">
            <div v-for="(w, i) in warningsExpanded ? warnings : warnings.slice(0, 2)" :key="i" class="break-words">
              {{ w }}
            </div>
          </div>
        </div>
        <button
          v-if="warnings.length > 2"
          type="button"
          class="btn btn-xs btn-ghost shrink-0"
          @click="warningsExpanded = !warningsExpanded"
        >
          {{ warningsExpanded ? t('tools.er.collapse') : t('tools.er.expandAll', { count: warnings.length }) }}
        </button>
      </div>
    </div>

    <div
      v-if="externalEdges.length > 0"
      data-testid="er-external-fk-banner"
      class="px-3.5 py-1.5 border-b border-border bg-surface/80 text-xs text-ink-secondary flex flex-wrap items-center gap-1.5 shrink-0 max-h-24 overflow-y-auto"
    >
      <ExternalLink class="w-3.5 h-3.5 text-accent shrink-0" />
      <span>{{ t('tools.er.externalFkBannerLabel', { count: externalEdges.length }) }}</span>
      <button
        v-for="ext in externalEdgesExpanded ? externalEdges : externalEdges.slice(0, 6)"
        :key="ext.id"
        type="button"
        data-testid="er-external-fk-chip"
        class="px-1.5 py-0.5 rounded border text-[11px] font-mono-tabular cursor-pointer transition-colors"
        :class="
          selectedEdgeId === ext.id
            ? 'bg-accent-soft border-accent text-accent-text'
            : 'bg-elevated border-border-strong text-ink hover:bg-subtle'
        "
        @click="selectEdge(ext.id)"
      >
        {{ ext.sourceTable }} -&gt; {{ formatEdgeTarget(ext) }}
      </button>
      <button
        v-if="externalEdges.length > 6"
        type="button"
        data-testid="er-external-fk-toggle-btn"
        class="btn btn-xs btn-ghost shrink-0"
        @click="externalEdgesExpanded = !externalEdgesExpanded"
      >
        {{ externalEdgesExpanded ? t('tools.er.collapse') : t('tools.er.expandAll', { count: externalEdges.length }) }}
      </button>
    </div>

    <!-- Main Interactive Canvas Area -->
    <div class="flex-1 min-h-0 relative flex flex-col overflow-hidden">
      <!-- Stale Connection Config State -->
      <div
        v-if="configChangedStale"
        data-testid="er-stale-state"
        class="flex-1 flex items-center justify-center p-6"
      >
        <div class="max-w-md w-full rounded-xl border border-warning/35 bg-elevated p-5 space-y-3 shadow-sm">
          <div class="flex items-start gap-2.5">
            <AlertTriangle class="w-5 h-5 text-warning shrink-0 mt-0.5" />
            <div class="min-w-0 space-y-1">
              <div class="text-sm font-semibold text-ink">{{ t('tools.er.staleTitle') }}</div>
              <div class="text-xs text-ink-muted">
                {{ t('tools.er.staleDesc') }}
              </div>
            </div>
          </div>
          <div class="flex justify-end">
            <button
              type="button"
              data-testid="er-stale-reload-btn"
              class="btn btn-sm btn-primary"
              @click="loadERGraph({ preservePositions: false })"
            >
              <RefreshCw class="w-3.5 h-3.5" />
              {{ t('tools.common.reload') }}
            </button>
          </div>
        </div>
      </div>

      <!-- Initial Loading State -->
      <div
        v-else-if="loading && !graph"
        data-testid="er-loading-state"
        class="flex-1 flex flex-col items-center justify-center gap-2.5 text-ink-muted"
      >
        <Loader2 class="w-6 h-6 animate-spin text-accent" />
        <span class="text-xs">{{ t('tools.er.loadingText') }}</span>
      </div>

      <!-- Error State (also shown when refreshing an empty schema fails) -->
      <div
        v-else-if="error && (!graph || tables.length === 0)"
        data-testid="er-error-state"
        class="flex-1 flex items-center justify-center p-6"
      >
        <div class="max-w-md w-full rounded-xl border border-danger/30 bg-elevated p-5 space-y-3 shadow-sm">
          <div class="flex items-start gap-2.5">
            <AlertTriangle class="w-5 h-5 text-danger shrink-0 mt-0.5" />
            <div class="min-w-0 space-y-1">
              <div class="text-sm font-semibold text-ink">{{ t('tools.er.errorTitle') }}</div>
              <div class="text-xs text-danger break-words">{{ errorMessageText }}</div>
              <div v-if="error.detail" class="text-[11px] text-ink-muted font-mono-tabular break-words">
                {{ error.detail }}
              </div>
            </div>
          </div>
          <div class="flex justify-end">
            <button type="button" class="btn btn-sm btn-primary" @click="loadERGraph()">
              <RefreshCw class="w-3.5 h-3.5" />
              {{ t('tools.common.retry') }}
            </button>
          </div>
        </div>
      </div>

      <!-- Empty Schema State -->
      <div
        v-else-if="graph && tables.length === 0"
        data-testid="er-empty-state"
        class="flex-1 flex flex-col items-center justify-center gap-3 p-6 text-center"
      >
        <div class="w-11 h-11 rounded-xl bg-subtle flex items-center justify-center text-ink-muted">
          <Network class="w-6 h-6" />
        </div>
        <div class="space-y-1">
          <div class="text-sm font-semibold text-ink">{{ t('tools.er.emptyTitle') }}</div>
          <div class="text-xs text-ink-muted">
            {{ hasSchemas && selectedSchema ? t('tools.er.emptySchemaDesc', { schema: selectedSchema }) : t('tools.er.emptyDbDesc') }}
          </div>
        </div>
        <div class="flex items-center gap-2">
          <button type="button" class="btn btn-sm" @click="loadERGraph()">
            <RefreshCw class="w-3.5 h-3.5" />
            {{ t('tools.common.refresh') }}
          </button>
          <button
            v-if="!conn?.readOnly && !caps?.viewDefinitionsOnly"
            type="button"
            class="btn btn-sm btn-primary"
            @click="openNewTableDesigner"
          >
            {{ t('tools.designer.modeCreate') }}
          </button>
        </div>
      </div>

      <!-- Interactive Pan / Zoom / Drag Canvas -->
      <div
        v-else-if="graph"
        ref="canvasRef"
        data-testid="er-canvas"
        class="flex-1 min-h-0 relative overflow-hidden"
        :class="panningCanvas ? 'cursor-grabbing' : 'cursor-grab'"
        :style="canvasBgStyle"
        @wheel.prevent="onWheelZoom"
        @pointerdown="onCanvasPointerDown"
      >
        <!-- Reloading Overlay Pill -->
        <div
          v-if="loading"
          class="absolute top-3 right-3 z-20 px-2.5 py-1 rounded-full bg-elevated border border-border-strong shadow text-xs text-ink-secondary flex items-center gap-1.5 pointer-events-none"
        >
          <Loader2 class="w-3.5 h-3.5 animate-spin text-accent" />
          {{ t('tools.er.reloadingPill') }}
        </div>

        <!-- Inline Error Toast Banner if Refresh Failed Over Existing Graph -->
        <div
          v-if="error && graph"
          data-testid="er-inline-error"
          class="absolute top-3 left-3 z-20 max-w-md px-3 py-2 rounded-lg border border-danger/40 bg-elevated shadow text-xs text-danger flex items-center gap-2"
        >
          <AlertTriangle class="w-3.5 h-3.5 shrink-0" />
          <span class="truncate">{{ errorMessageText }}</span>
          <button
            type="button"
            class="border-0 bg-transparent text-ink-muted hover:text-ink cursor-pointer p-0.5"
            @click="error = null; errorMessageKey = null"
          >
            <X class="w-3 h-3" />
          </button>
        </div>

        <!-- Transformed World Stage -->
        <div
          data-testid="er-stage"
          class="absolute left-0 top-0"
          :style="stageTransformStyle"
        >
          <!-- SVG Edge Layer (overflow: visible so arbitrarily dragged cards never clip edges) -->
          <svg
            data-testid="er-edges-svg"
            class="absolute left-0 top-0 overflow-visible pointer-events-none"
            width="1"
            height="1"
          >
            <g
              v-for="r in edgeRoutes"
              :key="r.edge.id"
              :data-testid="`er-edge-${r.edge.id}`"
              data-er-interactive="true"
              class="transition-opacity duration-150"
              :style="{ opacity: isEdgeDimmed(r.edge.id) ? 0.18 : 1 }"
            >
              <!-- Wide transparent hit area for easy edge clicking -->
              <path
                :d="r.path"
                fill="none"
                stroke="transparent"
                stroke-width="14"
                pointer-events="stroke"
                class="cursor-pointer"
                :data-testid="`er-edge-hit-${r.edge.id}`"
                @pointerdown.stop
                @click.stop="selectEdge(r.edge.id)"
              />
              <!-- Visible smooth Bezier / self-loop curve -->
              <path
                :d="r.path"
                fill="none"
                :stroke="isEdgeHighlighted(r.edge.id) ? 'var(--accent)' : 'var(--text-muted)'"
                :stroke-width="isEdgeHighlighted(r.edge.id) ? 2.4 : 1.5"
                stroke-linecap="round"
                stroke-linejoin="round"
                class="pointer-events-none"
                :data-testid="`er-edge-path-${r.edge.id}`"
              />
              <!-- Cardinality end markers (crow's-foot N on source for 1:N, 1-bar on target) -->
              <path
                :d="buildCardinalityMarkerPath(r.sourceX, r.sourceY, r.sourceSide, r.cardinality === '1:N')"
                fill="none"
                :stroke="isEdgeHighlighted(r.edge.id) ? 'var(--accent)' : 'var(--text-muted)'"
                :stroke-width="isEdgeHighlighted(r.edge.id) ? 2 : 1.5"
                stroke-linecap="round"
                class="pointer-events-none"
              />
              <path
                :d="buildCardinalityMarkerPath(r.targetX, r.targetY, r.targetSide, false)"
                fill="none"
                :stroke="isEdgeHighlighted(r.edge.id) ? 'var(--accent)' : 'var(--text-muted)'"
                :stroke-width="isEdgeHighlighted(r.edge.id) ? 2 : 1.5"
                stroke-linecap="round"
                class="pointer-events-none"
              />
              <!-- Clickable Cardinality Label Pill -->
              <g
                class="pointer-events-auto cursor-pointer"
                :data-testid="`er-edge-label-${r.edge.id}`"
                @pointerdown.stop
                @click.stop="selectEdge(r.edge.id)"
              >
                <rect
                  :x="r.labelX - 16"
                  :y="r.labelY - 9"
                  width="32"
                  height="18"
                  rx="9"
                  :fill="selectedEdgeId === r.edge.id ? 'var(--accent)' : 'var(--bg-elevated)'"
                  :stroke="isEdgeHighlighted(r.edge.id) ? 'var(--accent)' : 'var(--border-strong)'"
                  stroke-width="1"
                />
                <text
                  :x="r.labelX"
                  :y="r.labelY"
                  text-anchor="middle"
                  dominant-baseline="central"
                  font-size="10"
                  font-weight="600"
                  class="font-mono-tabular select-none"
                  :fill="selectedEdgeId === r.edge.id ? '#ffffff' : isEdgeHighlighted(r.edge.id) ? 'var(--accent-text)' : 'var(--text-secondary)'"
                >
                  {{ r.cardinality }}
                </text>
              </g>
            </g>
          </svg>

          <!-- Draggable Table Cards Layer -->
          <div
            v-for="tbl in tables"
            :key="tbl.name"
            data-testid="er-table-card"
            :data-table-name="tbl.name"
            :data-dimmed="isTableDimmed(tbl.name) ? 'true' : 'false'"
            :data-selected="selectedTableName === tbl.name ? 'true' : 'false'"
            data-er-interactive="true"
            class="absolute rounded-lg border bg-elevated shadow-sm transition-opacity duration-150 overflow-hidden"
            :class="[
              selectedTableName === tbl.name
                ? 'border-accent ring-2 ring-accent/25 shadow-md z-10'
                : highlights.active && highlights.highlightedTables.has(tbl.name)
                  ? 'border-accent/60 shadow-sm z-[5]'
                  : 'border-border-strong z-[1]',
              isTableDimmed(tbl.name) ? 'opacity-30' : 'opacity-100',
            ]"
            :style="tableCardStyle(tbl.name)"
            @click.stop="onCardClick(tbl.name)"
          >
            <!-- Card Header (Drag Handle + Quick Actions) -->
            <div
              data-testid="er-table-card-header"
              class="px-2.5 border-b border-border bg-subtle/80 flex items-center justify-between gap-1.5 box-border"
              :class="draggingTable === tbl.name ? 'cursor-grabbing' : 'cursor-grab'"
              :style="{ height: `${ER_CARD_HEADER_HEIGHT}px` }"
              :title="tbl.comment ? `${tbl.name} - ${tbl.comment}` : tbl.name"
              @pointerdown.stop="onCardPointerDown($event, tbl.name)"
            >
              <div class="flex items-center gap-1.5 min-w-0 flex-1">
                <button
                  type="button"
                  data-testid="er-card-select-btn"
                  class="flex items-center gap-1.5 min-w-0 flex-1 border-0 bg-transparent p-0 text-left text-inherit cursor-pointer rounded focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-accent"
                  :aria-label="t('tools.er.cardSelectAria', { table: tbl.name })"
                  @click.stop="onCardClick(tbl.name)"
                >
                  <Table2 class="w-3.5 h-3.5 text-accent shrink-0" />
                  <span class="text-xs font-semibold text-ink truncate">{{ tbl.name }}</span>
                </button>
                <span
                  v-if="externalEdgesByTable.get(tbl.name)?.length"
                  class="px-1 rounded bg-accent-soft text-accent-text text-[9px] font-mono-tabular shrink-0"
                  :title="t('tools.er.cardExternalFkTitle', { count: externalEdgesByTable.get(tbl.name)?.length ?? 0 })"
                >
                  EXT
                </span>
                <AlertTriangle
                  v-if="tbl.unsupportedReasons?.length"
                  class="w-3 h-3 text-warning shrink-0"
                  :title="tbl.unsupportedReasons.join('; ')"
                />
              </div>

              <!-- Quick Action Buttons: Browse and Design -->
              <div class="flex items-center gap-0.5 shrink-0" @pointerdown.stop>
                <button
                  type="button"
                  data-testid="er-card-browse-btn"
                  class="px-1.5 py-0.5 rounded text-[10px] font-medium border border-border bg-elevated text-ink-secondary hover:text-ink hover:bg-hover cursor-pointer inline-flex items-center gap-0.5"
                  :title="t('tools.er.cardBrowseTitle', { table: tbl.name })"
                  @click.stop="openBrowse(tbl.name)"
                >
                  <Eye class="w-2.5 h-2.5" />
                  {{ t('tools.er.browseBtn') }}
                </button>
                <button
                  type="button"
                  data-testid="er-card-design-btn"
                  class="px-1.5 py-0.5 rounded text-[10px] font-medium border border-border bg-elevated text-ink-secondary hover:text-ink hover:bg-hover cursor-pointer inline-flex items-center gap-0.5"
                  :title="t('tools.er.cardDesignTitle', { table: tbl.name })"
                  @click.stop="openDesigner(tbl.name)"
                >
                  <Wrench class="w-2.5 h-2.5" />
                  {{ t('tools.er.designBtn') }}
                </button>
              </div>
            </div>

            <!-- Column Rows (exact height matching ER_CARD_ROW_HEIGHT for pixel-accurate FK anchors) -->
            <div :style="{ paddingBottom: `${ER_CARD_FOOTER_HEIGHT}px` }">
              <template v-if="getVisibleColumns(tbl, keysOnly).length > 0">
                <div
                  v-for="col in getVisibleColumns(tbl, keysOnly)"
                  :key="col.name"
                  data-testid="er-column-row"
                  class="px-2.5 flex items-center justify-between gap-1.5 box-border text-[11.5px] hover:bg-subtle/50"
                  :style="{ height: `${ER_CARD_ROW_HEIGHT}px` }"
                  :title="col.comment ? `${col.name} (${col.dataType}) - ${col.comment}` : `${col.name} (${col.dataType})`"
                >
                  <div class="flex items-center gap-1 min-w-0">
                    <span
                      v-if="col.isPrimaryKey"
                      class="px-1 rounded bg-warning-soft text-warning text-[9px] font-bold font-mono-tabular leading-4 shrink-0"
                    >
                      PK
                    </span>
                    <span
                      v-if="col.isForeignKey"
                      class="px-1 rounded bg-accent-soft text-accent-text text-[9px] font-bold font-mono-tabular leading-4 shrink-0"
                    >
                      FK
                    </span>
                    <span
                      v-if="!col.isPrimaryKey && col.isUnique"
                      class="px-1 rounded bg-success-soft text-success text-[9px] font-bold font-mono-tabular leading-4 shrink-0"
                    >
                      UK
                    </span>
                    <span
                      class="font-mono-tabular truncate"
                      :class="col.isPrimaryKey ? 'font-semibold text-ink' : 'text-ink'"
                    >
                      {{ col.name }}<span v-if="!col.nullable" class="text-danger ml-0.5">*</span>
                    </span>
                  </div>
                  <span
                    v-if="showTypes"
                    data-testid="er-column-type"
                    class="text-[10.5px] font-mono-tabular text-ink-muted truncate max-w-[96px] shrink-0"
                  >
                    {{ col.dataType }}
                  </span>
                </div>
              </template>
              <div
                v-else
                class="px-2.5 flex items-center text-[11px] text-ink-faint italic box-border"
                :style="{ height: `${ER_CARD_EMPTY_BODY_HEIGHT}px` }"
              >
                {{ keysOnly ? t('tools.er.noKeyColumns') : t('tools.er.noColumnMeta') }}
              </div>
            </div>
          </div>
        </div>

        <!-- Subtle Canvas Hint Overlay (bottom-right when inspector is closed) -->
        <div
          v-if="!selectedTable && !selectedEdge"
          class="absolute bottom-2.5 right-3 z-10 px-2.5 py-1 rounded-md bg-elevated/90 border border-border text-[11px] text-ink-muted pointer-events-none"
        >
          {{ t('tools.er.canvasHint') }}
        </div>
      </div>

      <!-- Bottom Detail Inspector Bar (for Selected Table or Selected FK Edge) -->
      <div
        v-if="selectedEdge || selectedTable"
        data-testid="er-inspector"
        class="border-t border-border-strong bg-surface px-4 py-2.5 shrink-0 max-h-48 overflow-y-auto select-text"
      >
        <!-- Selected FK Edge Inspector -->
        <div v-if="selectedEdge" data-testid="er-inspector-edge" class="space-y-2">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="flex flex-wrap items-center gap-2 min-w-0">
              <Link2 class="w-4 h-4 text-accent shrink-0" />
              <span class="text-xs font-semibold text-ink font-mono-tabular">
                {{ selectedEdge.name || t('tools.er.unnamedFk') }}
              </span>
              <span class="px-1.5 py-0.5 rounded bg-accent-soft text-accent-text text-[11px] font-semibold font-mono-tabular">
                {{ normalizeCardinality(selectedEdge.cardinality) }}
              </span>
              <span
                v-if="selectedEdge.crossSchema"
                data-testid="er-edge-cross-schema-badge"
                class="px-1.5 py-0.5 rounded bg-warning-soft text-warning text-[11px] font-medium"
              >
                {{ t('tools.er.crossSchemaBadge') }}
              </span>
              <span
                v-if="selectedEdge.externalTarget"
                data-testid="er-edge-external-badge"
                class="px-1.5 py-0.5 rounded bg-subtle border border-border-strong text-ink-secondary text-[11px] font-medium"
              >
                {{ t('tools.er.externalTargetBadge') }}
              </span>
              <span
                v-if="selectedEdge.sourceTable === selectedEdge.targetTable && !selectedEdge.externalTarget"
                class="px-1.5 py-0.5 rounded bg-subtle text-ink-secondary text-[11px]"
              >
                {{ t('tools.er.selfRefBadge') }}
              </span>
            </div>

            <button
              type="button"
              data-testid="er-inspector-close-btn"
              class="btn btn-xs btn-ghost btn-icon-xs"
              :title="t('tools.er.closeInspectorTitle')"
              @click="clearSelection"
            >
              <X class="w-3.5 h-3.5" />
            </button>
          </div>

          <div class="flex flex-wrap items-center gap-2 text-xs font-mono-tabular text-ink">
            <button
              type="button"
              class="px-2 py-0.5 rounded bg-elevated border border-border hover:border-accent cursor-pointer text-ink"
              @click="selectTable(selectedEdge.sourceTable)"
            >
              {{ selectedEdge.sourceTable }}({{ (selectedEdge.sourceColumns ?? []).join(', ') }})
            </button>
            <ArrowRight class="w-3.5 h-3.5 text-ink-muted shrink-0" />
            <button
              v-if="!selectedEdge.externalTarget"
              type="button"
              class="px-2 py-0.5 rounded bg-elevated border border-border hover:border-accent cursor-pointer text-ink"
              @click="selectTable(selectedEdge.targetTable)"
            >
              {{ formatEdgeTarget(selectedEdge) }}({{ (selectedEdge.targetColumns ?? []).join(', ') }})
            </button>
            <span
              v-else
              class="px-2 py-0.5 rounded bg-subtle border border-border text-ink-secondary"
            >
              {{ formatEdgeTarget(selectedEdge) }}({{ (selectedEdge.targetColumns ?? []).join(', ') }})
            </span>

            <span class="ml-2 text-ink-muted font-sans">
              ON UPDATE:
              <strong class="font-mono-tabular text-ink">{{ selectedEdge.onUpdate || 'NO ACTION' }}</strong>
            </span>
            <span class="text-ink-muted font-sans">
              ON DELETE:
              <strong class="font-mono-tabular text-ink">{{ selectedEdge.onDelete || 'NO ACTION' }}</strong>
            </span>
          </div>
        </div>

        <!-- Selected Table Inspector -->
        <div v-else-if="selectedTable" data-testid="er-inspector-table" class="space-y-2">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="flex flex-wrap items-center gap-2 min-w-0">
              <Table2 class="w-4 h-4 text-accent shrink-0" />
              <span class="text-xs font-semibold text-ink font-mono-tabular">
                {{ selectedTable.schema ? `${selectedTable.schema}.${selectedTable.name}` : selectedTable.name }}
              </span>
              <span class="text-[11px] text-ink-muted font-mono-tabular">
                {{ t('tools.er.tableMetaSummary', { cols: selectedTable.columns.length, rows: selectedTable.estimatedRows }) }}
              </span>
              <span v-if="selectedTable.primaryKeys.length > 0" class="text-[11px] text-warning font-mono-tabular">
                PK: {{ selectedTable.primaryKeys.join(', ') }}
              </span>
              <span v-if="selectedTable.comment" class="text-xs text-ink-secondary truncate max-w-[320px]">
                {{ selectedTable.comment }}
              </span>
            </div>

            <div class="flex items-center gap-1.5">
              <button
                type="button"
                data-testid="er-inspector-browse-btn"
                class="btn btn-xs"
                @click="openBrowse(selectedTable.name)"
              >
                <Eye class="w-3 h-3" />
                {{ t('tools.er.browseBtn') }}
              </button>
              <button
                type="button"
                data-testid="er-inspector-design-btn"
                class="btn btn-xs"
                @click="openDesigner(selectedTable.name)"
              >
                <Wrench class="w-3 h-3" />
                {{ t('tools.er.designBtn') }}
              </button>
              <button
                type="button"
                data-testid="er-inspector-close-btn"
                class="btn btn-xs btn-ghost btn-icon-xs"
                :title="t('tools.er.closeInspectorTitle')"
                @click="clearSelection"
              >
                <X class="w-3.5 h-3.5" />
              </button>
            </div>
          </div>

          <div
            v-if="selectedTable.unsupportedReasons?.length"
            class="text-[11px] text-warning flex items-center gap-1.5"
          >
            <AlertTriangle class="w-3.5 h-3.5 shrink-0" />
            <span>{{ selectedTable.unsupportedReasons.join('; ') }}</span>
          </div>

          <div class="flex flex-wrap items-center gap-1.5 text-[11px]">
            <template v-if="selectedTableOutgoingEdges.length > 0">
              <span class="text-ink-muted">{{ t('tools.er.outgoingFksLabel', { count: selectedTableOutgoingEdges.length }) }}</span>
              <button
                v-for="e in selectedTableOutgoingEdges"
                :key="e.id"
                type="button"
                class="px-2 py-0.5 rounded bg-elevated border border-border hover:border-accent cursor-pointer font-mono-tabular text-ink inline-flex items-center gap-1"
                @click="selectEdge(e.id)"
              >
                <span>{{ e.name || 'FK' }}: ({{ e.sourceColumns.join(', ') }}) -&gt; {{ formatEdgeTarget(e) }}({{ e.targetColumns.join(', ') }})</span>
                <span class="text-accent-text font-semibold">{{ normalizeCardinality(e.cardinality) }}</span>
                <span v-if="e.externalTarget" class="px-1 rounded bg-warning-soft text-warning text-[10px]">{{ t('tools.er.externalShortBadge') }}</span>
              </button>
            </template>

            <template v-if="selectedTableIncomingEdges.length > 0">
              <span class="text-ink-muted ml-2">{{ t('tools.er.incomingFksLabel', { count: selectedTableIncomingEdges.length }) }}</span>
              <button
                v-for="e in selectedTableIncomingEdges"
                :key="e.id"
                type="button"
                class="px-2 py-0.5 rounded bg-elevated border border-border hover:border-accent cursor-pointer font-mono-tabular text-ink inline-flex items-center gap-1"
                @click="selectEdge(e.id)"
              >
                <span>{{ e.sourceTable }}({{ e.sourceColumns.join(', ') }})</span>
                <span class="text-accent-text font-semibold">{{ normalizeCardinality(e.cardinality) }}</span>
              </button>
            </template>

            <span
              v-if="selectedTableOutgoingEdges.length === 0 && selectedTableIncomingEdges.length === 0"
              class="text-ink-faint"
            >
              {{ t('tools.er.noRelatedFks') }}
            </span>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>
