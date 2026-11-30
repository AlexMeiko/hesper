import { onBeforeUnmount, onMounted } from 'vue'
import { useConnectionsStore } from '@/stores/connections'
import { useGridEditStore } from '@/stores/gridEdit'
import { useSchemaStore } from '@/stores/schema'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore } from '@/stores/workspace'

function isEditableTarget(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) return false
  const tag = target.tagName
  return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || target.isContentEditable
}

/**
 * Single centralized global keyboard shortcut manager (docs/03 §6.5).
 * Enforces strict modal-first Escape priority so pressing Esc inside any floating modal
 * ONLY closes that topmost layer and NEVER cancels a running SQL query underneath.
 * Also handles grid editing Mod+S (commits unapplied cell editor buffer first, strictly
 * respects unknown/submitting/stale/saving locks) and non-input Mod+Z / Mod+Shift+Z / Mod+Y.
 */
export function useShortcuts() {
  const uiStore = useUiStore()
  const wsStore = useWorkspaceStore()
  const gridEdit = useGridEditStore()
  const connStore = useConnectionsStore()

  function handleKeydown(ev: KeyboardEvent) {
    if (ev.defaultPrevented || ev.isComposing || ev.keyCode === 229) return

    const mod = ev.ctrlKey || ev.metaKey
    const key = ev.key.toLowerCase()

    // 1. Escape: strict modal/popover/drawer stack priority before query cancellation
    if (ev.key === 'Escape') {
      const activeBrowseTabId = wsStore.activeTab?.kind === 'browse' ? wsStore.activeTab.id : undefined
      if (uiStore.closeTopModal(activeBrowseTabId)) {
        ev.preventDefault()
        return
      }
      const tab = wsStore.activeTab
      if (tab && tab.kind === 'query' && tab.running) {
        ev.preventDefault()
        void wsStore.cancelQuery(tab.id)
      }
      return
    }

    // 2. Mod+K: Command Palette (blocked while confirm / SSH secret / ChangePlanModal / cleanup modals are active)
    if (mod && !ev.shiftKey && !ev.altKey && key === 'k') {
      if (
        uiStore.confirmDialog ||
        uiStore.sshSecretPrompt ||
        uiStore.changePlanTabId ||
        uiStore.cleanupModal ||
        uiStore.ddlReportModal
      ) {
        return
      }
      ev.preventDefault()
      uiStore.toggleCommandPalette()
      return
    }

    // 3. Mod+S: Preview & Commit Grid Changes on active BrowseTab
    // Allowed even while active cell popover/modal editor is open: commits current cell buffer FIRST, then opens preview!
    if (mod && !ev.shiftKey && !ev.altKey && key === 's') {
      const hasBlockingModal =
        Boolean(uiStore.confirmDialog) ||
        Boolean(uiStore.sshSecretPrompt) ||
        Boolean(uiStore.changePlanTabId) ||
        Boolean(uiStore.cleanupModal) ||
        Boolean(uiStore.ddlReportModal) ||
        Boolean(uiStore.inspectedCell) ||
        uiStore.commandPaletteOpen ||
        uiStore.settingsModalOpen ||
        uiStore.connectionModalOpen ||
        Boolean(uiStore.ddlTarget)
      if (hasBlockingModal) return

      const tab = wsStore.activeTab
      if (tab && tab.kind === 'browse') {
        ev.preventDefault()
        if (
          tab.loading ||
          connStore.isSavingConnection(tab.connectionId) ||
          gridEdit.isSubmitting(tab.id) ||
          gridEdit.isCommitUnknown(tab.id) ||
          gridEdit.hasPostCommitRefreshError(tab.id) ||
          wsStore.isBrowseTabStale(tab)
        ) {
          return
        }
        if (gridEdit.activeEditor?.tabId === tab.id) {
          gridEdit.commitActiveEditor(tab.id)
        }
        if (gridEdit.hasChanges(tab.id)) {
          uiStore.openChangePlanModal(tab.id)
        }
      }
      return
    }

    // 4. F5: Always suppress native webview/browser page reload on active browse/overview tabs OR whenever ANY background
    // browse tab has uncommitted drafts, in-flight Apply, unresolved commit-unknown summary, or open cleanup/report modal.
    if (ev.key === 'F5' && !mod && !ev.altKey) {
      const tab = wsStore.activeTab
      const browseTab = tab && tab.kind === 'browse' ? tab : null
      const overviewTab = tab && tab.kind === 'overview' ? tab : null
      const hasProtectedBrowseState =
        wsStore.hasSubmittingTabs() ||
        wsStore.tabs.some((t) => t.kind === 'browse' && wsStore.isBrowseTabDirty(t))
      if (
        browseTab ||
        overviewTab ||
        Boolean(uiStore.changePlanTabId) ||
        Boolean(uiStore.cleanupModal) ||
        Boolean(uiStore.ddlReportModal) ||
        hasProtectedBrowseState
      ) {
        ev.preventDefault()
        if (
          browseTab &&
          !uiStore.hasOpenModal &&
          !isEditableTarget(ev.target) &&
          !browseTab.loading &&
          !gridEdit.isSubmitting(browseTab.id) &&
          !gridEdit.isCommitUnknown(browseTab.id)
        ) {
          void wsStore.refreshBrowseTab(browseTab.id)
        } else if (overviewTab && !uiStore.hasOpenModal && !isEditableTarget(ev.target)) {
          const schemaStore = useSchemaStore()
          const connStore = useConnectionsStore()
          const active = connStore.getActive(overviewTab.connectionId)
          if (active?.capabilities.hasSchemas && overviewTab.database) {
            void schemaStore.loadSchemas(overviewTab.connectionId, overviewTab.database, true).catch(() => {})
          }
          void schemaStore.loadObjects(overviewTab.connectionId, overviewTab.database, overviewTab.schema, true).catch(() => {})
        }
        return
      }
    }

    // Ignore other global shortcuts while any modal is open
    if (uiStore.hasOpenModal) return

    // 5. Mod+Z / Mod+Shift+Z / Mod+Y: Grid Draft Undo/Redo (ONLY outside text inputs so input native undo stays intact!)
    if (mod && !ev.altKey && !isEditableTarget(ev.target)) {
      const tab = wsStore.activeTab
      if (tab && tab.kind === 'browse' && !tab.loading && !gridEdit.isDraftLocked(tab.id) && !wsStore.isBrowseTabStale(tab)) {
        if (key === 'z' && !ev.shiftKey) {
          if (gridEdit.undo(tab.id)) {
            ev.preventDefault()
          }
          return
        }
        if ((key === 'z' && ev.shiftKey) || (key === 'y' && !ev.shiftKey)) {
          if (gridEdit.redo(tab.id)) {
            ev.preventDefault()
          }
          return
        }
      }
    }

    // 6. Mod+, : Settings Modal
    if (mod && !ev.shiftKey && !ev.altKey && ev.key === ',') {
      ev.preventDefault()
      uiStore.openSettingsModal()
      return
    }

    // 7. Mod+N : New Query Tab
    if (mod && !ev.shiftKey && !ev.altKey && key === 'n') {
      ev.preventDefault()
      wsStore.openQuickQuery()
      return
    }

    // 8. Mod+W : Close Active Tab (with dirty-SQL / dirty-draft confirmation)
    if (mod && !ev.shiftKey && !ev.altKey && key === 'w') {
      const tab = wsStore.activeTab
      if (tab) {
        ev.preventDefault()
        void wsStore.closeTab(tab.id, { confirmDirty: true })
      }
      return
    }

    // 9. Mod+. : Cancel Running Query
    if (mod && !ev.shiftKey && !ev.altKey && ev.key === '.') {
      const tab = wsStore.activeTab
      if (tab && tab.kind === 'query' && tab.running) {
        ev.preventDefault()
        void wsStore.cancelQuery(tab.id)
      }
      return
    }
  }

  onMounted(() => window.addEventListener('keydown', handleKeydown))
  onBeforeUnmount(() => window.removeEventListener('keydown', handleKeydown))

  return { handleKeydown }
}
