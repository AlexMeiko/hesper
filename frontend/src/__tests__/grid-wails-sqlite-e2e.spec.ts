import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import { api } from '@/api/client'
import { CellInputMode, EngineType, ErrorCode } from '@/api/types'
import ChangePlanModal from '@/components/ChangePlanModal.vue'
import TableBrowseView from '@/components/TableBrowseView.vue'
import { useConnectionsStore } from '@/stores/connections'
import { useGridEditStore } from '@/stores/gridEdit'
import { useUiStore } from '@/stores/ui'
import { useWorkspaceStore } from '@/stores/workspace'
import { mockVirtualViewport } from './testHelpers'

const nodeEnv =
  (globalThis as unknown as { process?: { env?: Record<string, string | undefined> } }).process?.env ?? {}
const E2E_URL = nodeEnv.HESPER_E2E_URL || ''
const E2E_SQLITE = nodeEnv.HESPER_E2E_SQLITE || ''

/**
 * Real full-stack Gate 2 E2E test:
 * Frontend Vue components + Pinia stores + generated Wails v3 bindings + real @wailsio/runtime
 *   -> HTTP /wails/runtime -> compiled Go `hesper -tags server` binary -> real SQLite database file.
 *
 * Skipped during offline unit runs unless HESPER_E2E_URL and HESPER_E2E_SQLITE are provided.
 */
describe.runIf(Boolean(E2E_URL && E2E_SQLITE))('Gate 2 Real Frontend -> Wails -> SQLite E2E', () => {
  const originalHref = window.location.href
  const originalWebSocket = (window as unknown as { WebSocket?: unknown }).WebSocket
  let restoreViewport: (() => void) | null = null

  beforeEach(() => {
    setActivePinia(createPinia())
    localStorage.clear()
    restoreViewport = mockVirtualViewport(1280, 600)

    // Wails v3 server mode injects /wails/custom.js which opens an event WebSocket;
    // happy-dom does not provide window.WebSocket, so attach a benign stub to prevent
    // an unrelated unhandled rejection while keeping HTTP /wails/runtime calls 100% real.
    if (typeof (window as unknown as { WebSocket?: unknown }).WebSocket !== 'function') {
      class NoopWebSocket {
        readyState = 3
        close(): void {}
        send(): void {}
        addEventListener(): void {}
        removeEventListener(): void {}
      }
      ;(window as unknown as { WebSocket: unknown }).WebSocket = NoopWebSocket
    }

    // Point happy-dom's origin directly to the live hesper server so @wailsio/runtime
    // issues genuine same-origin POST /wails/runtime calls without any fetch stubbing.
    const happyDom = (window as unknown as { happyDOM?: { setURL: (url: string) => void } }).happyDOM
    happyDom?.setURL(`${E2E_URL.replace(/\/+$/, '')}/`)
  })

  afterEach(() => {
    const happyDom = (window as unknown as { happyDOM?: { setURL: (url: string) => void } }).happyDOM
    happyDom?.setURL(originalHref)
    ;(window as unknown as { WebSocket?: unknown }).WebSocket = originalWebSocket
    restoreViewport?.()
    restoreViewport = null
    document.body.innerHTML = ''
  })

  it('executes full Browse -> Edit -> Preview -> Apply -> Re-browse commit AND parses non-existent planId from real Wails Error.cause', async () => {
    const connStore = useConnectionsStore()
    const wsStore = useWorkspaceStore()
    const gridEdit = useGridEditStore()
    const uiStore = useUiStore()

    let savedId = ''
    let wrapper: ReturnType<typeof mount> | null = null
    try {
      // 1. Save & connect real SQLite file through real ConnectionBinding
      const saved = await connStore.saveConnection({
        name: 'gate2-e2e-sqlite',
        driver: EngineType.EngineSQLite,
        envColor: 'green',
        readOnly: false,
        params: {
          host: '',
          port: 0,
          username: '',
          defaultDatabase: '',
          filePath: E2E_SQLITE,
          tls: { mode: 'disable' },
          connectTimeoutS: 10,
        },
        password: '',
        updatePassword: false,
      })
      savedId = saved.id

      const connRes = await connStore.connect(saved.id)
      expect(connRes).not.toBeNull()
      expect(connRes?.detectedType).toBe(EngineType.EngineSQLite)

      // 2. Open live table browse through real QueryBinding.BrowseTable + SchemaBinding.GetTableDetail
      const tab = await wsStore.openTableBrowse(saved.id, connRes!.currentDb || 'main', '', 'users')
      expect(tab.error).toBeNull()
      expect(tab.tableDetailError).toBe('')
      expect(tab.response?.rows).toHaveLength(2)
      expect(tab.response?.rows?.[0]?.[1]?.text).toBe('alice')
      expect(tab.response?.rows?.[0]?.[2]?.text).toBe('10')
      expect(tab.response?.rows?.[0]?.[3]?.text).toBe('{"id":9007199254740993}')

      // 3. Stage real UPDATE + DELETE + INSERT via useGridEditStore
      gridEdit.setExistingCell(tab.id, 0, 'score', tab.response!.rows![0]![2], {
        mode: CellInputMode.CellInputLiteral,
        text: '20',
      })
      gridEdit.toggleDeleteExistingRow(tab.id, 1)
      const insKey = gridEdit.addInsertRow(tab.id)!
      gridEdit.setInsertCell(tab.id, insKey, 'name', { mode: CellInputMode.CellInputLiteral, text: 'carol' })
      gridEdit.setInsertCell(tab.id, insKey, 'score', { mode: CellInputMode.CellInputLiteral, text: '30' })

      wrapper = mount({
        components: { TableBrowseView, ChangePlanModal },
        setup: () => ({ tab }),
        template: '<div><TableBrowseView :tab="tab" /><ChangePlanModal /></div>',
      })

      // 4. Open ChangePlanModal -> triggers real ChangeBinding.PreviewGridChanges -> confirm -> real ChangeBinding.ApplyGridChanges
      uiStore.openChangePlanModal(tab.id)
      await flushPromises()
      // Wait briefly for real HTTP round-trip
      for (let i = 0; i < 20 && wrapper.find('[data-testid="change-plan-loading"]').exists(); i++) {
        await new Promise((r) => setTimeout(r, 25))
        await flushPromises()
      }

      const steps = wrapper.findAll('[data-testid="change-plan-step"]')
      expect(steps).toHaveLength(3)
      expect(steps[0].text().toLowerCase()).toContain('delete')
      expect(steps[1].text().toLowerCase()).toContain('update')
      expect(steps[2].text().toLowerCase()).toContain('insert')

      await wrapper.find('[data-testid="change-plan-submit-btn"]').trigger('click')
      for (let i = 0; i < 40 && (uiStore.changePlanTabId !== null || tab.loading); i++) {
        await new Promise((r) => setTimeout(r, 25))
        await flushPromises()
      }

      // 5. Verify committed data persisted in real SQLite and refreshed cleanly into the BrowseTab
      expect(uiStore.changePlanTabId).toBeNull()
      expect(gridEdit.hasChanges(tab.id)).toBe(false)
      expect(gridEdit.hasPostCommitRefreshError(tab.id)).toBe(false)
      expect(tab.response?.rows).toHaveLength(2)
      expect(tab.response?.rows?.[0]?.[1]?.text).toBe('alice')
      expect(tab.response?.rows?.[0]?.[2]?.text).toBe('20')
      expect(tab.response?.rows?.[0]?.[3]?.text).toBe('{"id":9007199254740993}')
      expect(tab.response?.rows?.[1]?.[1]?.text).toBe('carol')
      expect(tab.response?.rows?.[1]?.[2]?.text).toBe('30')

      // 6. Real Wails 3.1.0 Error.cause verification: non-existent planId MUST parse as ERR_PLAN_INVALIDATED (NOT unknown / ERR_INTERNAL)
      let caught: unknown = null
      try {
        await api.applyGridChanges({ connectionId: saved.id, planId: 'plan-does-not-exist-gate2' })
      } catch (err) {
        caught = err
      }
      expect(caught).not.toBeNull()
      expect((caught as { code?: string }).code).toBe(ErrorCode.ErrPlanInvalidated)
    } finally {
      wrapper?.unmount()
      if (savedId) {
        await connStore.disconnect(savedId).catch(() => {})
        await connStore.deleteConnection(savedId).catch(() => {})
      }
    }
  })
})
