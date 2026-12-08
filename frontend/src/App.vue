<script setup lang="ts">
import { computed, onMounted, onUnmounted } from 'vue'
import { Database, FilePlus2, GitCompareArrows, Loader2, Network, Plus, Table2, TerminalSquare, Wrench, X } from 'lucide-vue-next'
import { api } from '@/api/client'
import { useDragResize } from '@/composables/useDragResize'
import { useShortcuts } from '@/composables/useShortcuts'
import { useI18n } from '@/i18n'
import { useConnectionsStore } from '@/stores/connections'
import { useSettingsStore } from '@/stores/settings'
import { useTransferStore } from '@/stores/transfer'
import { useUiStore } from '@/stores/ui'
import { useUpdaterStore } from '@/stores/updater'
import { useWorkspaceStore, type WorkspaceTab } from '@/stores/workspace'
import { envColorHex } from '@/utils/format'
import { formatTablePath } from '@/utils/tableMeta'
import ChangePlanModal from './components/ChangePlanModal.vue'
import CleanupConfirmModal from './components/CleanupConfirmModal.vue'
import CommandPalette from './components/CommandPalette.vue'
import ConfirmDialog from './components/ConfirmDialog.vue'
import ConnectionModal from './components/ConnectionModal.vue'
import DatabaseOverviewView from './components/DatabaseOverviewView.vue'
import DataExportModal from './components/DataExportModal.vue'
import DataImportModal from './components/DataImportModal.vue'
import DDLReportModal from './components/DDLReportModal.vue'
import ERDiagramView from './components/ERDiagramView.vue'
import ExplorerSidebar from './components/ExplorerSidebar.vue'
import QueryTabView from './components/QueryTabView.vue'
import SchemaDiffView from './components/SchemaDiffView.vue'
import SettingsModal from './components/SettingsModal.vue'
import SqlExportModal from './components/SqlExportModal.vue'
import SqlImportModal from './components/SqlImportModal.vue'
import SSHSecretModal from './components/SSHSecretModal.vue'
import TableBrowseView from './components/TableBrowseView.vue'
import TableDdlModal from './components/TableDdlModal.vue'
import TableDesignerView from './components/TableDesignerView.vue'
import ToastHost from './components/ToastHost.vue'
import TopBar from './components/TopBar.vue'
import ValueInspector from './components/ValueInspector.vue'

const connStore = useConnectionsStore()
const wsStore = useWorkspaceStore()
const settings = useSettingsStore()
const transferStore = useTransferStore()
const uiStore = useUiStore()
const updaterStore = useUpdaterStore()
const { t } = useI18n()
const firstQueryConnection = computed(() =>
  connStore.connections.find((conn) => !connStore.getActive(conn.id)?.capabilities.viewDefinitionsOnly),
)

const { dragging: draggingSidebar, startDrag } = useDragResize()
useShortcuts()

function startSidebarResize(ev: MouseEvent) {
  startDrag(ev, {
    axis: 'x',
    onMove: (_delta, moveEv) => {
      settings.setSidebarWidth(moveEv.clientX)
    },
  })
}

function tabEnvColor(connId: string): string {
  const c = connStore.getConnection(connId)
  return envColorHex(c?.envColor)
}

function tabTooltip(tab: WorkspaceTab): string {
  if (tab.kind === 'browse') {
    const active = connStore.getActive(tab.connectionId)
    return formatTablePath(tab.database, tab.schema, tab.table, active?.capabilities.hasDatabases !== false)
  }
  if (tab.kind === 'overview') {
    const c = connStore.getConnection(tab.connectionId)
    return t('core.app.tooltipOverview', { conn: c?.name || tab.connectionId, title: tab.title })
  }
  if (tab.kind === 'designer') {
    const active = connStore.getActive(tab.connectionId)
    const target = formatTablePath(
      tab.database,
      tab.schema,
      tab.table || t('core.app.tooltipNewTable'),
      active?.capabilities.hasDatabases !== false,
    )
    const mode = tab.mode === 'create' ? t('core.app.tooltipNewTable') : t('core.app.tooltipTableDesigner')
    return t('core.app.tooltipDesigner', { mode, target })
  }
  if (tab.kind === 'schema_diff') {
    return t('core.app.tooltipSchemaDiff', { title: tab.title })
  }
  if (tab.kind === 'er') {
    const c = connStore.getConnection(tab.connectionId)
    const scope = [tab.database, tab.schema].filter(Boolean).join('.')
    const conn = c?.name || tab.connectionId
    return scope
      ? t('core.app.tooltipERWithScope', { conn, scope })
      : t('core.app.tooltipER', { conn })
  }
  return tab.title
}

let unsubSessionState: (() => void) | null = null
let unsubTransferProgress: (() => void) | null = null
let unsubUpdateProgress: (() => void) | null = null

onMounted(() => {
  void connStore.loadConnections()
  unsubSessionState = api.onSessionStateChanged((evt) => {
    wsStore.applySessionStateEvent(evt)
  })
  unsubTransferProgress = api.onTransferProgress((evt) => {
    transferStore.applyProgressEvent(evt)
  })
  unsubUpdateProgress = api.onUpdateDownloadProgress((evt) => {
    updaterStore.applyDownloadProgress(evt)
  })
  if (api.isWailsRuntime()) {
    void updaterStore.initStartupCheck()
  }
})

onUnmounted(() => {
  unsubSessionState?.()
  unsubSessionState = null
  unsubTransferProgress?.()
  unsubTransferProgress = null
  unsubUpdateProgress?.()
  unsubUpdateProgress = null
})
</script>

<template>
  <div class="w-full h-full flex flex-col overflow-hidden">
    <!-- Top Application Bar -->
    <TopBar />

    <!-- Main Workbench Body -->
    <div class="flex-1 min-h-0 flex overflow-hidden">
      <!-- Left Object Explorer -->
      <div class="shrink-0 h-full min-h-0 overflow-hidden" :style="{ width: `${settings.sidebarWidth}px` }">
        <ExplorerSidebar />
      </div>

      <!-- Sidebar Resizer -->
      <div
        class="splitter-v"
        :class="draggingSidebar ? 'dragging' : ''"
        :title="t('core.app.resizeSidebar')"
        @mousedown="startSidebarResize"
      />

      <!-- Center Tabs & Active View -->
      <main class="flex-1 min-w-0 flex flex-col overflow-hidden bg-canvas">
        <!-- Open Tabs Bar -->
        <div
          v-if="wsStore.tabs.length > 0"
          role="tablist"
          :aria-label="t('core.app.workspaceTabs')"
          class="h-10 px-2 border-b border-border bg-surface flex items-center gap-1 overflow-x-auto shrink-0 select-none"
        >
          <div
            v-for="tab in wsStore.tabs"
            :key="tab.id"
            :title="tabTooltip(tab)"
            class="group relative h-8 pl-1 pr-1.5 rounded-md flex items-center gap-1 text-[13px] max-w-[240px] shrink-0 border transition-colors"
            :class="
              wsStore.activeTabId === tab.id
                ? 'bg-canvas border-border-strong text-ink'
                : 'bg-transparent border-transparent text-ink-secondary hover:bg-subtle'
            "
            @mousedown.middle.prevent="wsStore.closeTab(tab.id, { confirmDirty: true })"
          >
            <button
              :id="`workspace-tab-${tab.id}`"
              type="button"
              role="tab"
              :aria-selected="wsStore.activeTabId === tab.id"
              :aria-controls="`workspace-tabpanel-${tab.id}`"
              class="min-w-0 flex-1 h-full px-1.5 flex items-center gap-1.5 border-0 bg-transparent text-inherit cursor-pointer rounded text-left"
              @click="wsStore.setActiveTab(tab.id)"
            >
              <!-- Environment Color Indicator -->
              <span class="w-1.5 h-3.5 rounded-full shrink-0" :style="{ background: tabEnvColor(tab.connectionId) }" />

              <Loader2
                v-if="(tab.kind === 'query' && tab.running) || (tab.kind === 'designer' && tab.applying)"
                class="w-3.5 h-3.5 shrink-0 animate-spin text-accent"
              />
              <Table2 v-else-if="tab.kind === 'browse'" class="w-3.5 h-3.5 shrink-0 text-success" />
              <Database v-else-if="tab.kind === 'overview'" class="w-3.5 h-3.5 shrink-0 text-accent" />
              <Wrench v-else-if="tab.kind === 'designer'" class="w-3.5 h-3.5 shrink-0 text-warning" />
              <GitCompareArrows v-else-if="tab.kind === 'schema_diff'" class="w-3.5 h-3.5 shrink-0 text-accent" />
              <Network v-else-if="tab.kind === 'er'" class="w-3.5 h-3.5 shrink-0 text-accent" />
              <TerminalSquare v-else class="w-3.5 h-3.5 shrink-0 text-accent" />

              <span class="truncate font-medium">{{ tab.title }}</span>

              <span
                v-if="tab.kind === 'browse' && wsStore.isBrowseTabDirty(tab)"
                data-testid="browse-tab-dirty-dot"
                class="w-2 h-2 rounded-full bg-warning shrink-0"
                :title="t('core.app.browseDirtyTitle')"
              />
              <span
                v-else-if="tab.kind === 'designer' && tab.dirty"
                data-testid="designer-tab-dirty-dot"
                class="w-2 h-2 rounded-full bg-warning shrink-0"
                :title="t('core.app.designerDirtyTitle')"
              />
            </button>

            <button
              type="button"
              class="w-4 h-4 rounded flex items-center justify-center border-0 bg-transparent text-ink-secondary cursor-pointer opacity-60 hover:opacity-100 hover:bg-hover shrink-0"
              :aria-label="t('core.app.closeTabAria', { title: tab.title })"
              :title="t('core.app.closeTabTitle')"
              @click.stop="wsStore.closeTab(tab.id, { confirmDirty: true })"
            >
              <X class="w-3 h-3" />
            </button>
          </div>
        </div>

        <!-- Active Workspace Content (v-for + v-show preserves CodeMirror undo/cursor/scroll & grid widths across tab switches) -->
        <div class="flex-1 min-h-0 flex overflow-hidden">
          <div class="flex-1 min-w-0 flex flex-col overflow-hidden">
            <template v-if="wsStore.tabs.length > 0">
              <div
                v-for="tab in wsStore.tabs"
                :id="`workspace-tabpanel-${tab.id}`"
                :key="tab.id"
                v-show="wsStore.activeTabId === tab.id"
                role="tabpanel"
                :aria-labelledby="`workspace-tab-${tab.id}`"
                class="flex-1 min-h-0 flex flex-col overflow-hidden"
              >
                <TableBrowseView v-if="tab.kind === 'browse'" :tab="tab" :active="wsStore.activeTabId === tab.id" />
                <DatabaseOverviewView v-else-if="tab.kind === 'overview'" :tab="tab" :active="wsStore.activeTabId === tab.id" />
                <TableDesignerView v-else-if="tab.kind === 'designer'" :tab="tab" :active="wsStore.activeTabId === tab.id" />
                <SchemaDiffView v-else-if="tab.kind === 'schema_diff'" :tab="tab" :active="wsStore.activeTabId === tab.id" />
                <ERDiagramView v-else-if="tab.kind === 'er'" :tab="tab" :active="wsStore.activeTabId === tab.id" />
                <QueryTabView v-else :tab="tab" :active="wsStore.activeTabId === tab.id" />
              </div>
            </template>

            <!-- Friendly Welcome / Quick-Start Empty State -->
            <div v-else class="flex-1 flex items-center justify-center p-8 overflow-y-auto">
              <div class="max-w-lg w-full space-y-6">
                <div class="space-y-2 text-center">
                  <img
                    src="/hesper-logo.png"
                    alt="Hesper"
                    class="w-12 h-12 rounded-xl mx-auto shadow-sm select-none"
                    draggable="false"
                  />
                  <h1 class="text-lg font-semibold m-0 text-ink">
                    {{ t('core.app.welcomeTitle') }}
                  </h1>
                  <p class="text-xs m-0 leading-relaxed text-ink-muted">
                    {{ t('core.app.welcomeSubtitle') }}
                  </p>
                </div>

                <div class="flex items-center justify-center gap-2.5">
                  <button type="button" class="btn btn-primary h-9 px-4" @click="uiStore.openNewConnectionModal()">
                    <Plus class="w-4 h-4" />
                    {{ t('core.app.newDbConnection') }}
                  </button>
                  <button
                    v-if="firstQueryConnection"
                    type="button"
                    class="btn h-9 px-4"
                    @click="wsStore.openQueryTab(firstQueryConnection.id)"
                  >
                    <FilePlus2 class="w-4 h-4" />
                    {{ t('core.app.newQueryInConn', { name: firstQueryConnection.name }) }}
                  </button>
                </div>
              </div>
            </div>
          </div>
        </div>
      </main>
    </div>

    <!-- Global Overlays & Toast Host -->
    <ConnectionModal />
    <SettingsModal />
    <TableDdlModal />
    <CommandPalette />
    <ChangePlanModal />
    <CleanupConfirmModal />
    <DDLReportModal />
    <SqlExportModal />
    <SqlImportModal />
    <DataExportModal />
    <DataImportModal />
    <ValueInspector />
    <ConfirmDialog />
    <SSHSecretModal />
    <ToastHost />
  </div>
</template>
