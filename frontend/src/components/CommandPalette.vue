<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { FilePlus2, GitCompareArrows, Moon, Network, Plug, Plus, Search, Settings, Sun, Table2 } from 'lucide-vue-next'
import { useI18n } from '@/i18n'
import { useConnectionsStore } from '@/stores/connections'
import { useSchemaStore } from '@/stores/schema'
import { useSettingsStore } from '@/stores/settings'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore } from '@/stores/workspace'
import { connectionEndpointSummary, engineLabel } from '@/utils/format'
import BaseModal from './BaseModal.vue'

const connStore = useConnectionsStore()
const schemaStore = useSchemaStore()
const wsStore = useWorkspaceStore()
const settings = useSettingsStore()
const uiStore = useUiStore()
const { t } = useI18n()

const query = ref('')
const selectedIdx = ref(0)

interface PaletteEntry {
  id: string
  kind: 'action' | 'connection' | 'table'
  label: string
  sub: string
  run: () => void
}

const entries = computed<PaletteEntry[]>(() => {
  const list: PaletteEntry[] = [
    {
      id: 'act-new-conn',
      kind: 'action',
      label: t('core.palette.newConn'),
      sub: t('core.palette.newConnSub'),
      run: () => uiStore.openNewConnectionModal(),
    },
    {
      id: 'act-schema-diff',
      kind: 'action',
      label: t('core.palette.schemaDiff'),
      sub: t('core.palette.schemaDiffSub'),
      run: () => {
        const tab = wsStore.activeTab
        if (
          tab &&
          (tab.kind === 'overview' ||
            tab.kind === 'browse' ||
            tab.kind === 'query' ||
            tab.kind === 'designer' ||
            tab.kind === 'er')
        ) {
          wsStore.openSchemaDiff({
            sourceConnectionId: tab.connectionId,
            sourceDatabase: tab.database,
            sourceSchema: tab.schema,
          })
        } else if (tab && tab.kind === 'schema_diff') {
          wsStore.setActiveTab(tab.id)
        } else {
          wsStore.openSchemaDiff()
        }
      },
    },
    {
      id: 'act-er-diagram',
      kind: 'action',
      label: t('core.palette.erDiagram'),
      sub: t('core.palette.erDiagramSub'),
      run: () => {
        const tab = wsStore.activeTab
        if (tab && tab.kind === 'er') {
          wsStore.setActiveTab(tab.id)
          return
        }
        if (tab && tab.kind === 'overview') {
          const active = connStore.getActive(tab.connectionId)
          const conn = connStore.getConnection(tab.connectionId)
          const hasSchemas = active
            ? Boolean(active.capabilities.hasSchemas)
            : conn?.driver === 'postgres' || conn?.driver === 'oracle'
          if (hasSchemas && !tab.schema) {
            uiStore.notify('warning', t('core.palette.erConfirmSchema'))
            return
          }
          wsStore.openERDiagram(tab.connectionId, tab.database, hasSchemas ? tab.schema : '')
          return
        }
        if (tab && (tab.kind === 'browse' || tab.kind === 'query' || tab.kind === 'designer')) {
          wsStore.openERDiagram(tab.connectionId, tab.database, tab.schema)
          return
        }
        if (tab && tab.kind === 'schema_diff' && tab.sourceConnectionId) {
          wsStore.openERDiagram(tab.sourceConnectionId, tab.sourceDatabase, tab.sourceSchema)
          return
        }
        const activeConn = Object.values(connStore.activeMap).find((c) => !c.capabilities.viewDefinitionsOnly)
        if (activeConn) {
          wsStore.openERDiagram(activeConn.connectionId, activeConn.currentDb, activeConn.currentSchema ?? '')
          return
        }
        const firstConn = connStore.connections.find(
          (c) => !connStore.getActive(c.id)?.capabilities.viewDefinitionsOnly,
        )
        if (firstConn) {
          wsStore.openERDiagram(firstConn.id, firstConn.params.defaultDatabase || '', '')
          return
        }
        uiStore.openNewConnectionModal()
      },
    },
    {
      id: 'act-settings',
      kind: 'action',
      label: t('core.palette.openSettings'),
      sub: t('core.palette.openSettingsSub'),
      run: () => uiStore.openSettingsModal(),
    },
    {
      id: 'act-theme',
      kind: 'action',
      label: settings.theme === 'dark' ? t('core.palette.switchToLight') : t('core.palette.switchToDark'),
      sub: t('core.palette.switchThemeSub'),
      run: () => settings.toggleTheme(),
    },
  ]

  for (const c of connStore.connections) {
    if (connStore.getActive(c.id)?.capabilities.viewDefinitionsOnly) continue
    list.push({
      id: `conn-query-${c.id}`,
      kind: 'connection',
      label: t('core.palette.newQueryConn', { name: c.name }),
      sub: `${engineLabel(c.driver)} · ${connectionEndpointSummary(c)}`,
      run: () => void wsStore.openQueryTab(c.id),
    })
  }

  for (const [key, objs] of Object.entries(schemaStore.objectsMap)) {
    const parsed = schemaStore.parseObjKey(key)
    if (!parsed) continue
    const [connId, db, schema] = parsed
    const conn = connStore.getConnection(connId)
    const active = connStore.getActive(connId)
    const location = active?.capabilities.hasDatabases === false ? conn?.name ?? connId : `${conn?.name ?? connId} / ${db}`
    for (const tbl of objs.tables) {
      list.push({
        id: `tbl-${key}-${tbl.name}`,
        kind: 'table',
        label: schema ? `${schema}.${tbl.name}` : tbl.name,
        sub: t('core.palette.browseTableSub', { location }),
        run: () => void wsStore.openTableBrowse(connId, db, schema, tbl.name),
      })
    }
  }

  const q = query.value.trim().toLowerCase()
  if (!q) return list.slice(0, 24)
  return list
    .filter((item) => item.label.toLowerCase().includes(q) || item.sub.toLowerCase().includes(q))
    .slice(0, 30)
})

watch(
  () => uiStore.commandPaletteOpen,
  (open) => {
    if (open) {
      query.value = ''
      selectedIdx.value = 0
    }
  },
)

watch(entries, () => {
  selectedIdx.value = 0
})

function executeItem(item: PaletteEntry) {
  uiStore.closeCommandPalette()
  item.run()
}

function onKeydown(ev: KeyboardEvent) {
  if (ev.key === 'ArrowDown') {
    ev.preventDefault()
    if (entries.value.length > 0) {
      selectedIdx.value = (selectedIdx.value + 1) % entries.value.length
    }
  } else if (ev.key === 'ArrowUp') {
    ev.preventDefault()
    if (entries.value.length > 0) {
      selectedIdx.value = (selectedIdx.value - 1 + entries.value.length) % entries.value.length
    }
  } else if (ev.key === 'Enter') {
    ev.preventDefault()
    const target = entries.value[selectedIdx.value]
    if (target) executeItem(target)
  }
}
</script>

<template>
  <BaseModal
    :open="uiStore.commandPaletteOpen"
    :align-top="true"
    :hide-header="true"
    :close-on-backdrop="true"
    max-width-class="max-w-xl"
    test-id="command-palette-modal"
    @close="uiStore.closeCommandPalette()"
  >
    <div class="flex flex-col" @keydown="onKeydown">
      <div class="px-3.5 py-2.5 border-b border-border flex items-center gap-2.5">
        <Search class="w-4 h-4 shrink-0 text-ink-muted" />
        <input
          v-model="query"
          data-modal-initial-focus
          type="text"
          class="flex-1 bg-transparent border-0 outline-none text-sm text-ink"
          :placeholder="t('core.palette.searchPlaceholder')"
        />
        <kbd class="px-1.5 py-0.5 rounded border border-border-strong text-[10px] font-mono-tabular text-ink-faint">
          ESC
        </kbd>
      </div>

      <div class="max-h-80 overflow-y-auto p-1.5 space-y-0.5">
        <div v-if="entries.length === 0" class="py-8 text-center text-xs text-ink-muted">
          {{ t('core.palette.empty') }}
        </div>

        <button
          v-for="(item, idx) in entries"
          :key="item.id"
          type="button"
          class="w-full text-left px-3 py-2 rounded-lg border-0 cursor-pointer flex items-center gap-2.5 transition-colors"
          :class="idx === selectedIdx ? 'bg-accent-soft text-accent-text' : 'bg-transparent text-ink hover:bg-subtle'"
          @mouseenter="selectedIdx = idx"
          @click="executeItem(item)"
        >
          <Table2 v-if="item.kind === 'table'" class="w-4 h-4 shrink-0 opacity-80" />
          <Plug v-else-if="item.kind === 'connection'" class="w-4 h-4 shrink-0 opacity-80" />
          <Plus v-else-if="item.id === 'act-new-conn'" class="w-4 h-4 shrink-0 opacity-80" />
          <GitCompareArrows v-else-if="item.id === 'act-schema-diff'" class="w-4 h-4 shrink-0 opacity-80" />
          <Network v-else-if="item.id === 'act-er-diagram'" class="w-4 h-4 shrink-0 opacity-80" />
          <Settings v-else-if="item.id === 'act-settings'" class="w-4 h-4 shrink-0 opacity-80" />
          <Sun v-else-if="settings.theme === 'dark'" class="w-4 h-4 shrink-0 opacity-80" />
          <Moon v-else class="w-4 h-4 shrink-0 opacity-80" />

          <div class="min-w-0 flex-1">
            <div class="text-xs font-medium truncate">{{ item.label }}</div>
            <div class="text-[11px] truncate opacity-75">{{ item.sub }}</div>
          </div>

          <FilePlus2 v-if="item.kind === 'connection'" class="w-3.5 h-3.5 shrink-0 opacity-60" />
        </button>
      </div>
    </div>
  </BaseModal>
</template>
