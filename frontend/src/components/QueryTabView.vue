<script setup lang="ts">
import { computed, onBeforeUnmount, ref, watch } from 'vue'
import {
  AlertTriangle,
  CheckCircle2,
  Clock,
  Database,
  History,
  Layers,
  ListTree,
  Loader2,
  Play,
  PlayCircle,
  RefreshCw,
  Shield,
  Square,
  X,
  ZapOff,
} from 'lucide-vue-next'
import { EngineType, SessionState } from '@/api/types'
import { useDragResize } from '@/composables/useDragResize'
import { useI18n } from '@/i18n'
import { useConnectionsStore } from '@/stores/connections'
import { useSchemaStore } from '@/stores/schema'
import { useSettingsStore } from '@/stores/settings'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore, type QueryTab } from '@/stores/workspace'
import { formatDuration } from '@/utils/format'
import DataGrid, { type GridCopyNotice } from './DataGrid.vue'
import ExplainPlanTree from './ExplainPlanTree.vue'
import PaginationBar from './PaginationBar.vue'
import SessionBanner from './SessionBanner.vue'
import SqlEditor from './SqlEditor.vue'

const props = withDefaults(
  defineProps<{
    tab: QueryTab
    active?: boolean
  }>(),
  {
    active: true,
  },
)

const connStore = useConnectionsStore()
const schemaStore = useSchemaStore()
const wsStore = useWorkspaceStore()
const uiStore = useUiStore()
const settings = useSettingsStore()
const { t } = useI18n()

const editorRef = ref<InstanceType<typeof SqlEditor> | null>(null)
const containerRef = ref<HTMLElement | null>(null)
const editorRatio = ref(0.42)
const { dragging: draggingSplit, startDrag } = useDragResize()

// Live running timer
const elapsedMs = ref(0)
let timerHandle: number | null = null

watch(
  () => props.tab.running,
  (running) => {
    if (timerHandle !== null) {
      window.clearInterval(timerHandle)
      timerHandle = null
    }
    if (running) {
      elapsedMs.value = Date.now() - props.tab.startedAt
      timerHandle = window.setInterval(() => {
        elapsedMs.value = Date.now() - props.tab.startedAt
      }, 100)
    }
  },
  { immediate: true },
)

onBeforeUnmount(() => {
  if (timerHandle !== null) window.clearInterval(timerHandle)
})

const conn = computed(() => connStore.getConnection(props.tab.connectionId))
const activeConn = computed(() => connStore.getActive(props.tab.connectionId))
const capabilities = computed(() => activeConn.value?.capabilities)
const isFixedDatabase = computed(() => Boolean(capabilities.value?.fixedDatabase))
const isRestrictedReadOnly = computed(() => Boolean(capabilities.value?.restrictedReadOnlyQuery))
const supportsGracefulCancel = computed(() => capabilities.value?.supportsCancel !== false)
const supportsExplain = computed(() => {
  if (capabilities.value) {
    return Boolean(capabilities.value.supportsExplain)
  }
  return dialect.value !== EngineType.EngineOracle
})
const explainDisabledTitle = computed(() => {
  if (!supportsExplain.value) {
    return t('wb.common.oracleExplainDisabled')
  }
  if (!props.tab.sql.trim()) {
    return t('wb.query.explainEmptySqlTitle')
  }
  return t('wb.query.explainReadyTitle')
})
const hasExplainPane = computed(
  () => Boolean(props.tab.explainLoading || props.tab.explainResult || props.tab.explainError),
)
const serverPdb = computed(() => props.tab.serverPdb || activeConn.value?.serverPdb || '')
const serverService = computed(() => props.tab.serverService || activeConn.value?.serverService || '')
const transportMode = computed(() => props.tab.transportMode || activeConn.value?.transportMode || '')
const dialect = computed<EngineType>(
  () => activeConn.value?.detectedType ?? conn.value?.driver ?? EngineType.EngineMySQL,
)
const editorPlaceholder = computed(() =>
  isRestrictedReadOnly.value ? t('wb.query.restrictedPlaceholder') : t('wb.sqlEditor.defaultPlaceholder'),
)

const databases = computed(() => schemaStore.databasesMap[props.tab.connectionId] ?? [])
const schemas = computed(() => {
  if (!capabilities.value?.hasSchemas || !props.tab.database) return []
  return schemaStore.schemasMap[schemaStore.dbKey(props.tab.connectionId, props.tab.database)] ?? []
})

const completionCatalog = computed(() => {
  if (capabilities.value?.hasDatabases !== false && !props.tab.database) {
    return null
  }
  if (capabilities.value?.hasSchemas && (!props.tab.schemaKnown || !props.tab.schema)) {
    return null
  }
  const effectiveDb = schemaStore.resolveEffectiveDatabase(props.tab.connectionId, props.tab.database)
  return schemaStore.catalogMap[schemaStore.objKey(props.tab.connectionId, effectiveDb, props.tab.schema)] ?? null
})

const UNKNOWN_SCHEMA_SENTINEL = '__hesper_unknown_schema__'
const schemaSelectValue = computed(() =>
  !props.tab.schemaKnown ? UNKNOWN_SCHEMA_SENTINEL : props.tab.schema,
)

const activeStatement = computed(() => {
  if (props.tab.activeResultIdx < 0) return null
  return props.tab.statements[props.tab.activeResultIdx] ?? null
})

const sessionPill = computed(() => {
  switch (props.tab.sessionState) {
    case SessionState.SessionAliveIdle:
      return { label: t('wb.query.sessionIdle'), dotClass: 'bg-success', pillClass: 'bg-subtle text-ink-secondary' }
    case SessionState.SessionAliveInTx:
      return { label: t('wb.query.sessionInTx'), dotClass: 'bg-warning', pillClass: 'bg-warning-soft text-warning' }
    case SessionState.SessionAliveFailedTx:
      return { label: t('wb.query.sessionFailedTx'), dotClass: 'bg-danger', pillClass: 'bg-danger-soft text-danger' }
    case SessionState.SessionLost:
      return { label: t('wb.query.sessionLost'), dotClass: 'bg-warning', pillClass: 'bg-warning-soft text-warning' }
    case SessionState.SessionCommitUnknown:
      return { label: t('wb.query.sessionCommitUnknown'), dotClass: 'bg-danger', pillClass: 'bg-danger-soft text-danger' }
    default:
      return { label: t('wb.query.sessionUnknown'), dotClass: 'bg-ink-faint', pillClass: 'bg-subtle text-ink-muted' }
  }
})

const queryReady = computed(() => wsStore.isQueryTabReady(props.tab))

function runCurrentFromButton() {
  if (!queryReady.value) return
  const ctx = editorRef.value?.getExecutionContext() ?? { runMode: 'current' as const, cursorOffset: 0 }
  void wsStore.executeQuery(props.tab.id, ctx)
}

function runCurrentFromEditor(payload: { sqlOverride?: string; runMode: 'current' | 'selection'; cursorOffset: number }) {
  if (!queryReady.value) return
  void wsStore.executeQuery(props.tab.id, payload)
}

function runAll() {
  if (!queryReady.value) return
  void wsStore.executeQuery(props.tab.id, { runMode: 'all', cursorOffset: 0 })
}

function runExplainFromButton() {
  if (!supportsExplain.value || props.tab.explainLoading || !props.tab.sql.trim() || Boolean(props.tab.pendingOp)) {
    return
  }
  const ctx = editorRef.value?.getExecutionContext?.() ?? { runMode: 'current' as const, cursorOffset: 0 }
  void wsStore.explainQuery(props.tab.id, ctx)
}

function runRollback() {
  if (!queryReady.value) return
  void wsStore.executeQuery(props.tab.id, {
    sqlOverride: 'ROLLBACK;',
    runMode: 'all',
    cursorOffset: 0,
  })
}

function rerunExpiredStatement() {
  if (!queryReady.value) return
  const stmt = activeStatement.value
  if (!stmt) return
  void wsStore.executeQuery(props.tab.id, {
    sqlOverride: stmt.sql,
    runMode: 'all',
    cursorOffset: 0,
  })
}

function goSnapshotPage(nextPage: number) {
  if (props.tab.activeResultIdx < 0 || nextPage < 1) return
  void wsStore.fetchSnapshotPage(props.tab.id, props.tab.activeResultIdx, nextPage)
}

function onSnapshotPageSizeChange(size: number) {
  if (size > 0 && props.tab.activeResultIdx >= 0) {
    void wsStore.fetchSnapshotPage(props.tab.id, props.tab.activeResultIdx, 1, size)
  }
}

function startSplitDrag(ev: MouseEvent) {
  startDrag(ev, {
    axis: 'y',
    onMove: (_delta, moveEv) => {
      const el = containerRef.value
      if (!el) return
      const rect = el.getBoundingClientRect()
      if (rect.height <= 0) return
      const ratio = (moveEv.clientY - rect.top) / rect.height
      editorRatio.value = Math.max(0.18, Math.min(0.78, ratio))
    },
  })
}

function onGridCopied(notice: GridCopyNotice) {
  uiStore.notify(notice.kind, notice.message, notice.detail, notice.detail ? 5500 : 3800)
}
</script>

<template>
  <div class="flex flex-col flex-1 min-h-0 overflow-hidden relative">
    <!-- Query Toolbar -->
    <div class="px-3 py-1.5 border-b border-border bg-surface flex flex-wrap items-center gap-2 shrink-0">
      <!-- Execute / Stop Controls -->
      <div class="flex items-center gap-1.5">
        <button
          v-if="!tab.running"
          type="button"
          data-testid="query-run-btn"
          class="btn btn-primary"
          :disabled="!queryReady || !tab.sql.trim()"
          :title="t('wb.query.runCurrentTitle')"
          @click="runCurrentFromButton"
        >
          <Play class="w-3.5 h-3.5 fill-current" />
          {{ t('wb.query.run') }}
        </button>

        <button
          v-if="!tab.running"
          type="button"
          data-testid="query-run-all-btn"
          class="btn"
          :disabled="!queryReady || !tab.sql.trim()"
          :title="t('wb.query.runAllTitle')"
          @click="runAll"
        >
          <PlayCircle class="w-3.5 h-3.5" />
          {{ t('wb.query.runAll') }}
        </button>

        <button
          v-if="!tab.running"
          type="button"
          data-testid="query-explain-btn"
          class="btn"
          :class="tab.activeResultIdx === -2 && hasExplainPane ? 'btn-active' : ''"
          :disabled="!supportsExplain || Boolean(tab.explainLoading) || !tab.sql.trim() || Boolean(tab.pendingOp)"
          :title="explainDisabledTitle"
          @click="runExplainFromButton"
        >
          <Loader2 v-if="tab.explainLoading" class="w-3.5 h-3.5 animate-spin" />
          <ListTree v-else class="w-3.5 h-3.5" />
          {{ t('wb.query.explainBtn') }}
        </button>

        <template v-else>
          <button
            v-if="supportsGracefulCancel"
            type="button"
            class="btn btn-danger"
            :disabled="tab.cancelPending"
            :title="t('wb.query.stopTitle')"
            @click="wsStore.cancelQuery(tab.id)"
          >
            <Square class="w-3 h-3 fill-current" />
            {{ tab.cancelPending ? t('wb.query.canceling') : t('wb.query.stopEsc') }}
          </button>

          <button
            v-else
            type="button"
            data-testid="query-interrupt-disconnect-btn"
            class="btn btn-danger"
            :disabled="tab.cancelPending"
            :title="t('wb.query.interruptDisconnectTitle')"
            @click="wsStore.cancelQuery(tab.id)"
          >
            <ZapOff class="w-3.5 h-3.5" />
            {{ tab.cancelPending ? t('wb.query.interrupting') : t('wb.query.interruptDisconnectEsc') }}
          </button>

          <button
            v-if="tab.cancelPending && supportsGracefulCancel"
            type="button"
            data-testid="query-force-abort-btn"
            class="btn border-danger text-danger"
            :title="t('wb.query.forceAbortTitle')"
            @click="wsStore.forceAbortQuery(tab.id)"
          >
            <ZapOff class="w-3.5 h-3.5" />
            {{ t('wb.query.forceAbort') }}
          </button>

          <span class="inline-flex items-center gap-1 text-xs font-mono-tabular px-2 text-accent-text">
            <Clock class="w-3.5 h-3.5 animate-pulse" />
            {{ formatDuration(elapsedMs) }}
          </span>
        </template>
      </div>

      <div class="h-4 w-px mx-0.5 bg-border" />

      <!-- Target Database & Schema Switchers -->
      <div class="flex items-center gap-1.5">
        <div
          v-if="capabilities?.hasDatabases !== false && isFixedDatabase"
          data-testid="query-fixed-db-badge"
          class="flex items-center gap-1.5 text-xs px-2 py-0.5 rounded-md border border-border bg-canvas text-ink-secondary"
          :title="[
            t('wb.query.fixedOracleService', { db: tab.database || conn?.params.defaultDatabase || '' }),
            serverPdb ? `PDB: ${serverPdb}` : '',
            serverService ? t('wb.query.serverService', { service: serverService }) : '',
            transportMode ? t('wb.common.transportLabel', { mode: transportMode }) : '',
            t('wb.query.fixedServiceNoSwitch'),
          ].filter(Boolean).join(' · ')"
        >
          <Database class="w-3.5 h-3.5 shrink-0 text-accent" />
          <span class="font-mono-tabular truncate max-w-[180px]">{{ tab.database || conn?.params.defaultDatabase }}</span>
        </div>

        <div v-else-if="capabilities?.hasDatabases !== false" class="flex items-center gap-1 text-xs text-ink-muted">
          <Database class="w-3.5 h-3.5" />
          <select
            data-testid="query-db-select"
            :value="tab.database"
            class="input-field select-sm max-w-[180px]"
            :disabled="!queryReady"
            :title="
              capabilities?.switchDbReconnects
                ? t('wb.query.switchDbReconnectTitle')
                : t('wb.query.switchDbUseTitle')
            "
            @change="wsStore.switchQueryDatabase(tab.id, ($event.target as HTMLSelectElement).value)"
          >
            <option v-if="!tab.database" value="">{{ t('wb.query.selectDbPlaceholder') }}</option>
            <option v-for="db in databases" :key="db.name" :value="db.name">
              {{ db.name }}
            </option>
          </select>
        </div>

        <div
          v-else-if="conn"
          class="flex items-center gap-1.5 text-xs px-2 py-0.5 rounded-md border border-border bg-canvas text-ink-secondary"
          :title="conn.params.filePath || conn.name"
        >
          <Database class="w-3.5 h-3.5 shrink-0 text-accent" />
          <span class="font-mono-tabular truncate max-w-[220px]">{{ conn.name }}</span>
        </div>

        <div v-if="capabilities?.hasSchemas" class="flex items-center gap-1 text-xs text-ink-muted">
          <Layers class="w-3.5 h-3.5" />
          <select
            data-testid="query-schema-select"
            :value="schemaSelectValue"
            class="input-field select-sm max-w-[150px]"
            :disabled="!queryReady"
            :title="
              dialect === EngineType.EngineOracle
                ? t('wb.query.switchOwnerTitle')
                : t('wb.query.switchSchemaTitle')
            "
            @change="wsStore.switchQuerySchema(tab.id, ($event.target as HTMLSelectElement).value)"
          >
            <option
              v-if="!tab.schemaKnown"
              :value="UNKNOWN_SCHEMA_SENTINEL"
              disabled
              selected
            >
              {{ t('wb.query.unknownSchemaOption') }}
            </option>
            <option
              v-if="tab.schemaKnown && !tab.schema"
              value=""
              disabled
              selected
            >
              {{ t('wb.query.noCurrentSchemaOption') }}
            </option>
            <option v-for="sch in schemas" :key="sch" :value="sch" :selected="tab.schemaKnown && sch === tab.schema">
              {{ sch }}
            </option>
          </select>
        </div>
      </div>

      <!-- Authoritative Session State Pill & Utilities -->
      <div class="flex items-center gap-2 ml-auto">
        <span
          v-if="conn?.envColor === 'red'"
          class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] font-medium bg-danger-soft text-danger"
          :title="t('wb.query.prodGuardTitle')"
        >
          {{ t('wb.query.prodGuard') }}
        </span>

        <span
          v-if="serverPdb || transportMode"
          data-testid="query-oracle-identity-pill"
          class="inline-flex items-center px-2 py-0.5 rounded-full text-[11px] font-mono-tabular bg-subtle text-ink-secondary"
          :title="[
            serverPdb ? `PDB: ${serverPdb}` : '',
            serverService ? `Service: ${serverService}` : '',
            activeConn?.serverVersion ? t('wb.common.versionLabel', { version: activeConn.serverVersion }) : '',
            transportMode ? t('wb.common.transportLabel', { mode: transportMode }) : '',
          ].filter(Boolean).join(' · ')"
        >
          {{ [serverPdb ? `PDB ${serverPdb}` : '', transportMode].filter(Boolean).join(' · ') }}
        </span>

        <span
          v-if="isRestrictedReadOnly"
          data-testid="query-restricted-ro-badge"
          class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] font-medium bg-warning-soft text-warning"
          :title="
            conn?.readOnly
              ? t('wb.query.restrictedRoConnTitle')
              : t('wb.query.restrictedWritableConnTitle')
          "
        >
          <Shield class="w-3 h-3" />
          {{ t('wb.query.restrictedRoBadge') }}
        </span>

        <span
          v-else-if="tab.readOnly"
          class="inline-flex items-center gap-1 px-2 py-0.5 rounded-full text-[11px] font-medium bg-warning-soft text-warning"
          :title="
            capabilities?.hasDatabases === false
              ? t('wb.query.roSqliteTitle')
              : t('wb.query.roClientTitle')
          "
        >
          <Shield class="w-3 h-3" />
          {{ capabilities?.hasDatabases === false ? t('wb.query.roFileBadge') : t('wb.query.roBadge') }}
        </span>

        <span
          class="inline-flex items-center gap-1.5 px-2 py-0.5 rounded-full text-[11px] font-medium"
          :class="sessionPill.pillClass"
          :title="tab.serverConnId ? t('wb.query.serverConnIdTitle', { id: tab.serverConnId }) : t('wb.query.sessionStateTitle')"
        >
          <span class="w-2 h-2 rounded-full shrink-0" :class="sessionPill.dotClass" />
          {{ sessionPill.label }}
          <span v-if="tab.serverConnId" class="font-mono-tabular opacity-75">#{{ tab.serverConnId }}</span>
        </span>

        <button
          v-if="tab.sessionState === SessionState.SessionLost"
          type="button"
          class="btn btn-sm"
          :disabled="Boolean(tab.pendingOp)"
          @click="wsStore.reconnectQueryTab(tab.id)"
        >
          <RefreshCw class="w-3.5 h-3.5" />
          {{ t('wb.query.reconnect') }}
        </button>

        <button
          type="button"
          class="btn btn-sm"
          :class="tab.historyOpen ? 'btn-active' : ''"
          :title="t('wb.query.historyTitle')"
          @click="wsStore.setQueryHistoryOpen(tab.id, !tab.historyOpen)"
        >
          <History class="w-3.5 h-3.5" />
          {{ t('wb.query.history') }}
        </button>
      </div>
    </div>

    <!-- Split Workspace: Top SQL Editor / Bottom Result Pane -->
    <div ref="containerRef" class="flex-1 min-h-0 flex flex-col overflow-hidden">
      <!-- Top: SQL Editor -->
      <div class="min-h-0 overflow-hidden" :style="{ flex: `0 0 ${(editorRatio * 100).toFixed(2)}%` }">
        <SqlEditor
          ref="editorRef"
          :model-value="tab.sql"
          :dialect="dialect"
          :catalog="completionCatalog"
          :theme="settings.theme"
          :active="active"
          :placeholder-text="editorPlaceholder"
          @update:model-value="(val) => wsStore.setQuerySql(tab.id, val)"
          @run-current="runCurrentFromEditor"
          @run-all="runAll"
        />
      </div>

      <!-- Horizontal Drag Splitter -->
      <div
        class="splitter-h"
        :class="draggingSplit ? 'dragging' : ''"
        :title="t('wb.query.splitResizeTitle')"
        @mousedown="startSplitDrag"
      />

      <!-- Bottom: Results & Status Area -->
      <div class="flex-1 min-h-0 flex flex-col overflow-hidden bg-canvas">
        <!-- Authoritative Session / Error / Expired Snapshot Banners -->
        <div
          v-if="
            tab.bannerError ||
            tab.sessionState === SessionState.SessionLost ||
            tab.sessionState === SessionState.SessionCommitUnknown ||
            tab.sessionState === SessionState.SessionAliveFailedTx ||
            activeStatement?.snapshotExpired ||
            tab.noticeMessage
          "
          class="px-3 pt-2 shrink-0"
        >
          <SessionBanner
            :error="tab.bannerError || activeStatement?.error"
            :session-state="tab.sessionState"
            :snapshot-expired="activeStatement?.snapshotExpired"
            :expired-message="activeStatement?.expiredMessage"
            :notice-message="tab.noticeMessage"
            @reconnect="wsStore.reconnectQueryTab(tab.id)"
            @rollback="runRollback"
            @rerun-expired="rerunExpiredStatement"
          />
        </div>

        <!-- Result Sub-tabs + Execute-Once Snapshot Pagination Bar -->
        <div
          v-if="tab.statements.length > 0 || hasExplainPane"
          class="px-3 py-1.5 border-b border-border bg-surface flex flex-wrap items-center justify-between gap-2 shrink-0"
        >
          <!-- Statement Result Tabs -->
          <div class="flex items-center gap-1 overflow-x-auto">
            <button
              v-for="(st, idx) in tab.statements"
              :key="idx"
              type="button"
              class="btn btn-xs"
              :class="tab.activeResultIdx === idx ? 'btn-active' : 'btn-ghost'"
              @click="wsStore.setQueryActiveResult(tab.id, idx)"
            >
              <AlertTriangle v-if="st.error" class="w-3 h-3 text-danger" />
              <CheckCircle2 v-else class="w-3 h-3 text-success" />
              {{ st.isResultSet ? t('wb.query.resultTab', { index: idx + 1 }) : t('wb.query.statementTab', { index: idx + 1 }) }}
            </button>

            <button
              v-if="tab.statements.length > 0"
              type="button"
              class="btn btn-xs"
              :class="tab.activeResultIdx === -1 ? 'btn-active' : 'btn-ghost'"
              @click="wsStore.setQueryActiveResult(tab.id, -1)"
            >
              {{ t('wb.query.messagesTab', { count: tab.statements.length }) }}
            </button>

            <button
              v-if="hasExplainPane"
              type="button"
              data-testid="query-result-tab-explain"
              class="btn btn-xs"
              :class="tab.activeResultIdx === -2 ? 'btn-active' : 'btn-ghost'"
              @click="wsStore.setQueryActiveResult(tab.id, -2)"
            >
              <Loader2 v-if="tab.explainLoading" class="w-3 h-3 animate-spin text-accent" />
              <AlertTriangle v-else-if="tab.explainError" class="w-3 h-3 text-danger" />
              <ListTree v-else class="w-3 h-3 text-accent" />
              <span>{{ t('wb.query.explainTab') }}</span>
              <span
                v-if="tab.explainResult?.warnings && tab.explainResult.warnings.length > 0"
                class="px-1 rounded-full text-[10px] bg-warning-soft text-warning font-mono-tabular"
              >
                {{ tab.explainResult.warnings.length }}
              </span>
            </button>
          </div>

          <!-- Execute-Once Snapshot Pagination Controls -->
          <PaginationBar
            v-if="activeStatement?.isResultSet"
            :page="activeStatement.page ?? 1"
            :page-size="activeStatement.pageSize ?? 200"
            :has-more="Boolean(activeStatement.hasMorePages)"
            :loading="Boolean(activeStatement.pagingLoading)"
            @update:page="goSnapshotPage"
            @update:page-size="onSnapshotPageSizeChange"
          >
            <template #prefix>
              <span
                class="inline-flex items-center px-2 py-0.5 rounded-full text-[11px] font-medium bg-accent-soft text-accent-text"
                :title="t('wb.query.snapshotBadgeTitle')"
              >
                {{ t('wb.query.snapshotBadge') }}
              </span>
            </template>
            <template #summary>
              <span class="font-mono-tabular text-[11px] text-ink-muted">
                {{ t('wb.query.bufferedSummary', { count: activeStatement.totalBuffered ?? 0, duration: formatDuration(activeStatement.durationMs) }) }}
              </span>
            </template>
          </PaginationBar>
        </div>

        <!-- Truncation Cap Warning -->
        <div
          v-if="activeStatement?.truncatedByLimit"
          class="px-3 py-1.5 border-b border-warning bg-warning-soft text-warning text-xs flex items-center gap-2 shrink-0"
        >
          <AlertTriangle class="w-3.5 h-3.5 shrink-0" />
          <span>{{
            activeStatement.limitReason ||
            (dialect === EngineType.EngineOracle
              ? t('wb.query.limitWarningOracle')
              : t('wb.query.limitWarningDefault'))
          }}</span>
        </div>

        <!-- Result Grid OR Explain Plan Tree OR Non-ResultSet Summary OR Execution Log -->
        <template v-if="tab.activeResultIdx === -2 && hasExplainPane">
          <div v-if="tab.explainLoading" class="flex-1 flex items-center justify-center gap-2 text-xs text-ink-muted">
            <Loader2 class="w-4 h-4 animate-spin text-accent" />
            <span>{{ t('wb.query.explainLoading') }}</span>
          </div>
          <div
            v-else-if="tab.explainError"
            data-testid="query-explain-error"
            class="p-4"
          >
            <div class="rounded-lg border border-danger bg-danger-soft text-danger p-3 text-xs space-y-1">
              <div class="font-semibold flex items-center gap-1.5">
                <AlertTriangle class="w-4 h-4 shrink-0" />
                <span>{{ t('wb.query.explainErrorTitle', { code: tab.explainError.code }) }}</span>
              </div>
              <div>{{ tab.explainError.message }}</div>
              <div v-if="tab.explainError.detail" class="font-mono-tabular opacity-85">{{ tab.explainError.detail }}</div>
            </div>
          </div>
          <ExplainPlanTree v-else-if="tab.explainResult" :result="tab.explainResult" />
        </template>

        <template v-else-if="tab.activeResultIdx === -1">
          <div class="flex-1 min-h-0 overflow-auto p-3 space-y-2">
            <div
              v-for="st in tab.statements"
              :key="st.index"
              class="rounded-lg border border-border bg-surface p-2.5 text-xs space-y-1"
            >
              <div class="flex items-center justify-between gap-2">
                <span class="font-semibold text-ink">{{ t('wb.query.stmtLogHeader', { index: st.index + 1, line: st.startLine }) }}</span>
                <span class="font-mono-tabular text-[11px] text-ink-muted">
                  {{
                    st.error
                      ? t('wb.query.stmtLogFailed', { code: st.error.code })
                      : st.isResultSet
                        ? t('wb.query.stmtLogReturned', { count: st.totalBuffered ?? 0 })
                        : t('wb.query.stmtLogAffected', { count: st.affectedRows })
                  }}
                  · {{ formatDuration(st.durationMs) }}
                </span>
              </div>
              <pre class="m-0 font-mono-tabular text-[11px] whitespace-pre-wrap break-all opacity-85">{{ st.sql }}</pre>
              <div v-if="st.error" class="font-mono-tabular text-[11px] text-danger">
                {{ st.error.message }} <template v-if="st.error.detail">({{ st.error.detail }})</template>
              </div>
            </div>
          </div>
        </template>

        <template v-else-if="activeStatement?.isResultSet">
          <DataGrid
            :columns="activeStatement.columns ?? []"
            :rows="activeStatement.rows ?? []"
            :row-number-offset="((activeStatement.page ?? 1) - 1) * (activeStatement.pageSize ?? 200)"
            :sortable="false"
            :dialect="dialect"
            :allow-insert-copy="!isRestrictedReadOnly"
            :loading="Boolean(activeStatement.pagingLoading)"
            :active="active"
            @inspect="(p) => uiStore.inspectCell(p.column, p.cell, p.rowIndex)"
            @copied="onGridCopied"
          />
        </template>

        <template v-else-if="activeStatement && !activeStatement.error">
          <div class="flex-1 flex flex-col items-center justify-center gap-2 p-6 text-center">
            <CheckCircle2 class="w-7 h-7 text-success" />
            <div class="text-sm font-medium text-ink">
              {{ t('wb.query.execSuccessAffected', { count: activeStatement.affectedRows }) }}
            </div>
            <div class="text-xs font-mono-tabular text-ink-muted">
              {{ t('wb.query.execSuccessMeta', { duration: formatDuration(activeStatement.durationMs), state: sessionPill.label }) }}
            </div>
          </div>
        </template>

        <template v-else-if="tab.statements.length === 0 && !tab.bannerError">
          <div class="flex-1 flex flex-col items-center justify-center gap-1.5 p-6 text-xs text-ink-muted">
            <div v-if="tab.running" class="flex items-center gap-2">
              <RefreshCw class="w-4 h-4 animate-spin text-accent" />
              <span>{{
                supportsGracefulCancel
                  ? t('wb.query.runningGracefulHint')
                  : t('wb.query.runningInterruptHint')
              }}</span>
            </div>
            <template v-else>
              <div v-if="isRestrictedReadOnly" data-testid="query-restricted-notice">
                <template v-if="conn?.readOnly">
                  {{ t('wb.query.readyRestrictedRo') }}
                </template>
                <template v-else>
                  {{ t('wb.query.readyRestrictedWritable') }}
                </template>
              </div>
              <div v-else>{{ t('wb.query.readyDefault') }}</div>
              <div class="opacity-80">
                {{ t('wb.query.shortcutPrefix') }}<kbd class="px-1.5 py-0.5 rounded border border-border-strong text-[11px]">Ctrl+Enter</kbd>{{ t('wb.query.shortcutSuffix') }}
              </div>
            </template>
          </div>
        </template>
      </div>
    </div>

    <!-- Slide-over Query History Drawer -->
    <div
      v-if="tab.historyOpen"
      class="absolute top-0 right-0 bottom-0 w-96 max-w-full border-l border-border-strong bg-elevated shadow-xl z-20 flex flex-col"
    >
      <div class="h-10 px-3 border-b border-border flex items-center justify-between shrink-0">
        <span class="font-semibold text-xs text-ink">{{ t('wb.query.historyDrawerTitle') }}</span>
        <button
          type="button"
          class="btn btn-ghost btn-icon-sm"
          @click="wsStore.setQueryHistoryOpen(tab.id, false)"
        >
          <X class="w-4 h-4" />
        </button>
      </div>

      <div class="flex-1 overflow-auto p-2 space-y-1.5">
        <div v-if="tab.history.length === 0" class="py-10 text-center text-xs text-ink-muted">
          {{ t('wb.query.historyEmpty') }}
        </div>
        <button
          v-for="item in tab.history"
          :key="item.id"
          type="button"
          class="w-full text-left rounded-lg border border-border bg-surface text-ink p-2.5 cursor-pointer transition-colors hover:bg-subtle"
          @click="wsStore.applyHistorySql(tab.id, item.sqlText)"
        >
          <div class="flex items-center justify-between text-[11px] mb-1 text-ink-muted">
            <span class="font-mono-tabular">{{ item.databaseName || '-' }}</span>
            <span class="font-mono-tabular">
              <span
                :class="
                  item.status === 'ok'
                    ? 'text-success'
                    : item.status === 'canceled'
                      ? 'text-accent-text'
                      : 'text-danger'
                "
              >
                {{ item.status }}
              </span>
              · {{ formatDuration(item.durationMs) }}
            </span>
          </div>
          <div class="font-mono-tabular text-xs line-clamp-3 break-all">{{ item.sqlText }}</div>
        </button>
      </div>
    </div>
  </div>
</template>
