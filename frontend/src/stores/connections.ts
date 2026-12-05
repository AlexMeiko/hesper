import { defineStore } from 'pinia'
import { reactive, ref } from 'vue'
import { api, parseAppError } from '@/api/client'
import { EngineType, type ConnectionDTO, type ConnectResult, type SaveConnectionRequest } from '@/api/types'
import { t } from '@/i18n'
import { runWithSSHChallenges } from '@/utils/sshChallenge'
import { useSchemaStore } from './schema'
import { useTransferStore } from './transfer'
import { useUiStore } from './ui'
import { useWorkspaceStore } from './workspace'

function isSameEngineFamily(a: EngineType, b: EngineType): boolean {
  return (
    a === b ||
    ((a === EngineType.EngineMySQL || a === EngineType.EngineMariaDB) &&
      (b === EngineType.EngineMySQL || b === EngineType.EngineMariaDB))
  )
}

export const useConnectionsStore = defineStore('connections', () => {
  const connections = ref<ConnectionDTO[]>([])
  const activeMap = ref<Record<string, ConnectResult>>({})
  const connectingMap = ref<Record<string, boolean>>({})
  const savingConnectionMap = ref<Record<string, boolean>>({})

  // Coalesce concurrent connect(connId) calls so clicking Connect then New Query
  // awaits the same in-flight connection instead of returning null.
  const inflightConnects = new Map<string, Promise<ConnectResult | null>>()
  // Monotonic reactive per-connection lifecycle epoch bumped on every connect/disconnect/delete
  // and existing-connection config update so stale browse tabs, previews, and async callbacks
  // immediately detect connection state transitions.
  const connEpochs = reactive<Record<string, number>>({})
  // Per-connection pending teardown guard active while beforeClose / beforeDelete callbacks run.
  // Blocks concurrent openQueryTab / connect / TableDesigner Apply WITHOUT prematurely bumping connEpochs
  // so vetoed or pre-RPC-failed teardowns never falsely mark in-flight previews or browse tabs stale.
  interface PendingTeardownGroup {
    count: number
    savedActive: ConnectResult | undefined
    startEpoch: number
    committed: boolean
  }
  const pendingTeardownMap = reactive<Record<string, number>>({})
  const pendingTeardownGroups = new Map<string, PendingTeardownGroup>()
  let teardownGenCounter = 0
  const latestTeardownGen: Record<string, number> = {}
  // Per-connection serialization chain so backend connect / disconnect / delete RPCs for the
  // same connId never overlap or reorder (a late disconnect can never tear down a newer connect).
  const lifecycleChains = new Map<string, Promise<void>>()

  function getConnectionEpoch(connId: string): number {
    return connEpochs[connId] ?? 0
  }

  function bumpConnectionEpoch(connId: string): number {
    const next = getConnectionEpoch(connId) + 1
    connEpochs[connId] = next
    return next
  }

  function isPendingTeardown(connId: string): boolean {
    return (pendingTeardownMap[connId] ?? 0) > 0
  }

  function isConnectionCurrent(connId: string, epoch: number): boolean {
    return !isPendingTeardown(connId) && getConnectionEpoch(connId) === epoch && Boolean(activeMap.value[connId])
  }

  function beginPendingTeardown(connId: string): { group: PendingTeardownGroup; startEpoch: number } {
    const existing = pendingTeardownGroups.get(connId)
    const curEpoch = getConnectionEpoch(connId)
    let group: PendingTeardownGroup
    if (existing && existing.count > 0 && existing.startEpoch === curEpoch) {
      // Overlapping teardown on the same epoch: preserve the first teardown's savedActive until all finish.
      existing.count += 1
      group = existing
    } else {
      group = {
        count: 1,
        savedActive: activeMap.value[connId],
        startEpoch: curEpoch,
        committed: false,
      }
      pendingTeardownGroups.set(connId, group)
    }
    pendingTeardownMap[connId] = (pendingTeardownMap[connId] ?? 0) + 1
    latestTeardownGen[connId] = ++teardownGenCounter
    delete activeMap.value[connId]
    connectingMap.value[connId] = false
    inflightConnects.delete(connId)
    return { group, startEpoch: group.startEpoch }
  }

  function endPendingTeardown(connId: string) {
    const cur = pendingTeardownMap[connId] ?? 0
    if (cur <= 1) {
      delete pendingTeardownMap[connId]
    } else {
      pendingTeardownMap[connId] = cur - 1
    }
  }

  function finishPendingTeardown(connId: string, group: PendingTeardownGroup) {
    endPendingTeardown(connId)
    group.count -= 1
    if (group.count <= 0) {
      if (pendingTeardownGroups.get(connId) === group) {
        pendingTeardownGroups.delete(connId)
      }
      // Restore original activeMap ONLY when every overlapping teardown in the group finished without
      // committing to an RPC, no newer pending teardown is active, and the connection epoch never changed.
      if (
        !group.committed &&
        group.savedActive &&
        !isPendingTeardown(connId) &&
        getConnectionEpoch(connId) === group.startEpoch
      ) {
        activeMap.value[connId] = group.savedActive
      }
    }
  }

  function isSavingConnection(connId: string): boolean {
    return Boolean(savingConnectionMap.value[connId])
  }

  function invalidateConnection(connId: string, clearCache = true): number {
    const nextEpoch = bumpConnectionEpoch(connId)
    delete activeMap.value[connId]
    connectingMap.value[connId] = false
    inflightConnects.delete(connId)
    if (clearCache) {
      useSchemaStore().clearConnectionCache(connId)
    }
    return nextEpoch
  }

  function enqueueLifecycle<T>(connId: string, task: () => Promise<T>): Promise<T> {
    const prev = lifecycleChains.get(connId)
    const run = () => {
      try {
        return Promise.resolve(task())
      } catch (err) {
        return Promise.reject(err)
      }
    }
    const resultPromise = prev ? prev.then(run, run) : run()
    const tail = resultPromise.then(
      () => undefined,
      () => undefined,
    )
    lifecycleChains.set(connId, tail)
    void tail.finally(() => {
      if (lifecycleChains.get(connId) === tail) {
        lifecycleChains.delete(connId)
      }
    })
    return resultPromise
  }

  async function loadConnections() {
    const uiStore = useUiStore()
    try {
      connections.value = await api.listConnections()
    } catch (err) {
      const e = parseAppError(err)
      uiStore.notify('error', t('core.connStore.loadFailed'), e.message)
    }
  }

  function upsertLocalConnection(saved: ConnectionDTO) {
    const idx = connections.value.findIndex((c) => c.id === saved.id)
    if (idx >= 0) {
      connections.value.splice(idx, 1, saved)
    } else {
      connections.value.push(saved)
    }
  }

  async function saveConnection(req: SaveConnectionRequest): Promise<ConnectionDTO> {
    const uiStore = useUiStore()
    const targetId = req.id
    const prevDriver = targetId ? getConnection(targetId)?.driver : undefined
    if (targetId) {
      savingConnectionMap.value[targetId] = true
    }
    let saved: ConnectionDTO
    try {
      saved = await api.saveConnection(req)
      // Synchronously update local connection entry so the UI and any subsequent target summaries
      // immediately reflect the new host/port/filePath even if loadConnections() later fails.
      upsertLocalConnection(saved)
      if (targetId) {
        // Synchronously bump lifecycle epoch & invalidate old browse tabs/caches BEFORE
        // releasing the saving lock or awaiting connection list refresh.
        // When the driver changes (e.g. Oracle <-> MySQL), also drop the stale activeMap entry
        // so engine capabilities like viewDefinitionsOnly never carry over to the new driver.
        const active = activeMap.value[saved.id]
        const driverChanged =
          (prevDriver !== undefined && prevDriver !== saved.driver) ||
          (active !== undefined && !isSameEngineFamily(active.detectedType, saved.driver))
        if (driverChanged) {
          invalidateConnection(saved.id)
        } else {
          bumpConnectionEpoch(saved.id)
          useSchemaStore().clearConnectionCache(saved.id)
        }
        useWorkspaceStore().invalidateBrowseTabsForConnection(saved.id)
      }
    } finally {
      if (targetId) {
        delete savingConnectionMap.value[targetId]
      }
    }
    await loadConnections()
    uiStore.notify('success', req.id ? t('core.connStore.updated') : t('core.connStore.saved'), saved.name)
    return saved
  }

  async function deleteConnection(
    id: string,
    opts?: { beforeDelete?: () => Promise<boolean | void>; canProceed?: () => boolean },
  ): Promise<boolean> {
    const uiStore = useUiStore()
    if (useWorkspaceStore().hasSubmittingTabs(id) || (opts?.canProceed && !opts.canProceed())) {
      uiStore.notify('warning', t('core.connStore.submittingTitle'), t('core.connStore.waitBeforeDelete'))
      return false
    }
    const usePendingTeardown = Boolean(opts?.beforeDelete || opts?.canProceed || isPendingTeardown(id))
    let group: PendingTeardownGroup | null = null
    let startEpoch = getConnectionEpoch(id)
    let delEpoch = -1
    let abortedByBeforeDelete = false
    let rpcDispatched = false
    let teardownEnded = false
    const releaseTeardown = () => {
      if (!teardownEnded && group) {
        teardownEnded = true
        finishPendingTeardown(id, group)
      }
    }
    if (usePendingTeardown) {
      const pending = beginPendingTeardown(id)
      group = pending.group
      startEpoch = pending.startEpoch
    } else {
      delEpoch = invalidateConnection(id, true)
      rpcDispatched = true
    }
    try {
      await enqueueLifecycle(id, async () => {
        try {
          if (usePendingTeardown) {
            if (useWorkspaceStore().hasSubmittingTabs(id) || (opts?.canProceed && !opts.canProceed())) {
              abortedByBeforeDelete = true
              uiStore.notify('warning', t('core.connStore.submittingTitle'), t('core.connStore.waitBeforeDelete'))
              return
            }
            if (opts?.beforeDelete) {
              const ok = await opts.beforeDelete()
              if (ok === false) {
                abortedByBeforeDelete = true
                return
              }
            }
            if (group) group.committed = true
            rpcDispatched = true
            if (getConnectionEpoch(id) === startEpoch) {
              delEpoch = invalidateConnection(id, true)
            } else {
              useSchemaStore().clearConnectionCache(id)
            }
          }
          await api.deleteConnection(id)
        } finally {
          releaseTeardown()
        }
      })
      if (abortedByBeforeDelete) {
        return false
      }
      await loadConnections()
      uiStore.notify('info', t('core.connStore.deleted'))
      return true
    } catch (err) {
      if (rpcDispatched && delEpoch >= 0 && getConnectionEpoch(id) === delEpoch) {
        useSchemaStore().clearConnectionCache(id)
      }
      const e = parseAppError(err)
      uiStore.notify('error', t('core.connStore.deleteFailed'), e.message)
      return false
    } finally {
      releaseTeardown()
    }
  }

  async function connect(connId: string): Promise<ConnectResult | null> {
    if (isPendingTeardown(connId)) {
      return null
    }
    if (inflightConnects.has(connId)) {
      return inflightConnects.get(connId)!
    }

    const uiStore = useUiStore()
    const schemaStore = useSchemaStore()
    const epoch = bumpConnectionEpoch(connId)
    const connectTeardownGen = latestTeardownGen[connId] ?? 0
    const isConnectStillCurrent = () =>
      getConnectionEpoch(connId) === epoch && (latestTeardownGen[connId] ?? 0) === connectTeardownGen
    connectingMap.value[connId] = true

    let promise!: Promise<ConnectResult | null>
    promise = (async (): Promise<ConnectResult | null> => {
      try {
        const outcome = await runWithSSHChallenges<ConnectResult>({
          run: (secret) =>
            enqueueLifecycle(connId, async () => {
              if (!isConnectStillCurrent()) {
                return null
              }
              return secret
                ? api.connectWithSSHSecret(connId, secret.secret, secret.saveSecret)
                : api.connect(connId)
            }),
          isStillCurrent: isConnectStillCurrent,
          onTrustHostKey: (hostPort, algorithm, fingerprint) =>
            enqueueLifecycle(connId, async () => {
              if (!isConnectStillCurrent()) return
              await api.trustSSHHostKey(hostPort, algorithm, fingerprint)
            }),
          onCredentialSaved: () => {
            void loadConnections()
          },
        })

        if (!outcome.ok) {
          if (outcome.aborted || outcome.canceled || !isConnectStillCurrent()) {
            return null
          }
          if (outcome.error) {
            const e = outcome.error
            uiStore.notify('error', t('core.connStore.connectFailed'), e.detail ? `${e.message} (${e.detail})` : e.message, 5500)
          }
          return null
        }

        const res = outcome.value
        if (!isConnectStillCurrent()) {
          return null
        }
        activeMap.value[connId] = res
        if (res.capabilities.hasDatabases) {
          await schemaStore.loadDatabases(connId, true)
        } else {
          schemaStore.setDatabases(connId, [])
          await schemaStore.loadObjects(connId, res.currentDb, '')
        }
        if (!isConnectStillCurrent() || !isConnectionCurrent(connId, epoch)) {
          return null
        }
        return res
      } catch (err) {
        if (!isConnectStillCurrent()) {
          return null
        }
        const e = parseAppError(err)
        uiStore.notify('error', t('core.connStore.connectFailed'), e.detail ? `${e.message} (${e.detail})` : e.message, 5500)
        return null
      } finally {
        if (inflightConnects.get(connId) === promise) {
          connectingMap.value[connId] = false
          inflightConnects.delete(connId)
        }
      }
    })()

    inflightConnects.set(connId, promise)
    return promise
  }

  async function disconnect(
    connId: string,
    opts?: {
      beforeClose?: () => Promise<boolean | void>
      canProceed?: () => boolean
      confirmActiveTransfer?: boolean
    },
  ): Promise<boolean> {
    const uiStore = useUiStore()
    const schemaStore = useSchemaStore()
    const transferStore = useTransferStore()
    const wsStore = useWorkspaceStore()
    let shouldCancelTransfers = false
    if (opts?.confirmActiveTransfer && transferStore.hasActiveTransfers(connId)) {
      const conn = getConnection(connId)
      const confirmed = await uiStore.requestConfirm({
        title: t('core.connStore.disconnectTransferTitle'),
        message: t('core.connStore.disconnectTransferMsg', { name: conn?.name ?? connId }),
        tone: 'danger',
        confirmLabel: t('core.connStore.cancelTransferAndDisconnect'),
        cancelLabel: t('core.connStore.keepConnection'),
      })
      if (!confirmed) return false
      shouldCancelTransfers = true
    }
    if (wsStore.hasSubmittingTabs(connId) || (opts?.canProceed && !opts.canProceed())) {
      uiStore.notify('warning', t('core.connStore.submittingTitle'), t('core.connStore.waitBeforeDisconnect'))
      return false
    }
    const usePendingTeardown = Boolean(
      opts?.beforeClose || shouldCancelTransfers || opts?.canProceed || isPendingTeardown(connId),
    )
    let group: PendingTeardownGroup | null = null
    let startEpoch = getConnectionEpoch(connId)
    let discEpoch = -1
    let abortedByBeforeClose = false
    let rpcDispatched = false
    let teardownEnded = false
    const releaseTeardown = () => {
      if (!teardownEnded && group) {
        teardownEnded = true
        finishPendingTeardown(connId, group)
      }
    }
    if (usePendingTeardown) {
      const pending = beginPendingTeardown(connId)
      group = pending.group
      startEpoch = pending.startEpoch
    } else {
      discEpoch = invalidateConnection(connId, false)
      rpcDispatched = true
    }
    try {
      await enqueueLifecycle(connId, async () => {
        try {
          if (usePendingTeardown) {
            if (wsStore.hasSubmittingTabs(connId) || (opts?.canProceed && !opts.canProceed())) {
              abortedByBeforeClose = true
              uiStore.notify('warning', t('core.connStore.submittingTitle'), t('core.connStore.waitBeforeDisconnect'))
              return
            }
            if (shouldCancelTransfers) {
              await transferStore.cancelActiveTransfers(connId)
              if (wsStore.hasSubmittingTabs(connId) || (opts?.canProceed && !opts.canProceed())) {
                abortedByBeforeClose = true
                uiStore.notify('warning', t('core.connStore.submittingTitle'), t('core.connStore.waitBeforeDisconnect'))
                return
              }
            }
            if (opts?.beforeClose) {
              const ok = await opts.beforeClose()
              if (ok === false) {
                abortedByBeforeClose = true
                return
              }
            }
            if (group) group.committed = true
            rpcDispatched = true
            if (getConnectionEpoch(connId) === startEpoch) {
              discEpoch = invalidateConnection(connId, false)
            }
          }
          await api.disconnect(connId)
        } finally {
          releaseTeardown()
        }
      })
    } finally {
      releaseTeardown()
      if (!abortedByBeforeClose && rpcDispatched && discEpoch >= 0 && getConnectionEpoch(connId) === discEpoch) {
        // Never wipe state/caches belonging to a newer reconnect that started after this disconnect!
        delete activeMap.value[connId]
        schemaStore.clearConnectionCache(connId)
        uiStore.notify('info', t('core.connStore.disconnected'))
      }
    }
    return !abortedByBeforeClose
  }

  function getConnection(connId: string): ConnectionDTO | undefined {
    return connections.value.find((c) => c.id === connId)
  }

  function getActive(connId: string): ConnectResult | undefined {
    return activeMap.value[connId]
  }

  return {
    connections,
    activeMap,
    connectingMap,
    savingConnectionMap,
    getConnectionEpoch,
    isPendingTeardown,
    isConnectionCurrent,
    isSavingConnection,
    loadConnections,
    saveConnection,
    deleteConnection,
    connect,
    disconnect,
    getConnection,
    getActive,
  }
})
