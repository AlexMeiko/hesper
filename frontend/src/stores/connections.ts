import { defineStore } from 'pinia'
import { reactive, ref } from 'vue'
import { api, parseAppError } from '@/api/client'
import { EngineType, type ConnectionDTO, type ConnectResult, type SaveConnectionRequest } from '@/api/types'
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

  function isConnectionCurrent(connId: string, epoch: number): boolean {
    return getConnectionEpoch(connId) === epoch && Boolean(activeMap.value[connId])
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
      uiStore.notify('error', '加载连接列表失败', e.message)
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
    uiStore.notify('success', req.id ? '连接配置已更新' : '连接配置已保存', saved.name)
    return saved
  }

  async function deleteConnection(
    id: string,
    opts?: { beforeDelete?: () => Promise<boolean | void>; canProceed?: () => boolean },
  ): Promise<boolean> {
    const uiStore = useUiStore()
    if (useWorkspaceStore().hasSubmittingTabs(id) || (opts?.canProceed && !opts.canProceed())) {
      uiStore.notify('warning', '该连接有变更正在提交中', '请等待当前提交结果返回后再删除连接')
      return false
    }
    const prevActive = activeMap.value[id]
    // Immediately invalidate epoch, active state, and connecting spinner BEFORE closing tabs
    // or calling backend RPC so in-flight connect/openQueryTab cannot resurrect tabs or stay spinning.
    // Defer clearing schema cache until beforeDelete confirms teardown can proceed.
    const delEpoch = invalidateConnection(id, false)
    try {
      let abortedByBeforeDelete = false
      await enqueueLifecycle(id, async () => {
        if (opts?.beforeDelete) {
          const ok = await opts.beforeDelete()
          if (ok === false) {
            abortedByBeforeDelete = true
            return
          }
        }
        useSchemaStore().clearConnectionCache(id)
        await api.deleteConnection(id)
      })
      if (abortedByBeforeDelete) {
        if (getConnectionEpoch(id) === delEpoch && prevActive) {
          activeMap.value[id] = prevActive
        }
        return false
      }
      await loadConnections()
      uiStore.notify('info', '已删除连接配置')
      return true
    } catch (err) {
      if (getConnectionEpoch(id) === delEpoch) {
        useSchemaStore().clearConnectionCache(id)
      }
      const e = parseAppError(err)
      uiStore.notify('error', '删除连接失败', e.message)
      return false
    }
  }

  async function connect(connId: string): Promise<ConnectResult | null> {
    if (inflightConnects.has(connId)) {
      return inflightConnects.get(connId)!
    }

    const uiStore = useUiStore()
    const schemaStore = useSchemaStore()
    const epoch = bumpConnectionEpoch(connId)
    connectingMap.value[connId] = true

    let promise!: Promise<ConnectResult | null>
    promise = (async (): Promise<ConnectResult | null> => {
      try {
        const outcome = await runWithSSHChallenges<ConnectResult>({
          run: (secret) =>
            enqueueLifecycle(connId, async () => {
              if (getConnectionEpoch(connId) !== epoch) {
                return null
              }
              return secret
                ? api.connectWithSSHSecret(connId, secret.secret, secret.saveSecret)
                : api.connect(connId)
            }),
          isStillCurrent: () => getConnectionEpoch(connId) === epoch,
          onTrustHostKey: (hostPort, algorithm, fingerprint) =>
            enqueueLifecycle(connId, async () => {
              if (getConnectionEpoch(connId) !== epoch) return
              await api.trustSSHHostKey(hostPort, algorithm, fingerprint)
            }),
          onCredentialSaved: () => {
            void loadConnections()
          },
        })

        if (!outcome.ok) {
          if (outcome.aborted || outcome.canceled || getConnectionEpoch(connId) !== epoch) {
            return null
          }
          if (outcome.error) {
            const e = outcome.error
            uiStore.notify('error', '连接数据库失败', e.detail ? `${e.message} (${e.detail})` : e.message, 5500)
          }
          return null
        }

        const res = outcome.value
        if (getConnectionEpoch(connId) !== epoch) {
          return null
        }
        activeMap.value[connId] = res
        if (res.capabilities.hasDatabases) {
          await schemaStore.loadDatabases(connId, true)
        } else {
          schemaStore.setDatabases(connId, [])
          await schemaStore.loadObjects(connId, res.currentDb, '')
        }
        if (!isConnectionCurrent(connId, epoch)) {
          return null
        }
        return res
      } catch (err) {
        if (getConnectionEpoch(connId) !== epoch) {
          return null
        }
        const e = parseAppError(err)
        uiStore.notify('error', '连接数据库失败', e.detail ? `${e.message} (${e.detail})` : e.message, 5500)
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
    if (opts?.confirmActiveTransfer && transferStore.hasActiveTransfers(connId)) {
      const conn = getConnection(connId)
      const confirmed = await uiStore.requestConfirm({
        title: '断开含运行中 SQL 传输的连接',
        message: `连接「${conn?.name ?? connId}」当前有正在进行的 SQL 文件导出或导入任务，断开连接将请求取消并中断传输，确认继续断开吗？`,
        tone: 'danger',
        confirmLabel: '取消任务并断开',
        cancelLabel: '保留连接',
      })
      if (!confirmed) return false
      await transferStore.cancelActiveTransfers(connId)
    }
    if (wsStore.hasSubmittingTabs(connId) || (opts?.canProceed && !opts.canProceed())) {
      uiStore.notify('warning', '该连接有变更正在提交中', '请等待当前提交结果返回后再断开连接')
      return false
    }
    const prevActive = activeMap.value[connId]
    // Invalidate epoch & active state immediately BEFORE closing tabs so concurrent openQueryTab/connect
    // aborts cleanly, while deferring schema cache wipe until beforeClose confirms teardown can proceed.
    const discEpoch = invalidateConnection(connId, false)
    let abortedByBeforeClose = false
    try {
      await enqueueLifecycle(connId, async () => {
        if (opts?.beforeClose) {
          const ok = await opts.beforeClose()
          if (ok === false) {
            abortedByBeforeClose = true
            return
          }
        }
        await api.disconnect(connId)
      })
    } finally {
      if (abortedByBeforeClose) {
        if (getConnectionEpoch(connId) === discEpoch && prevActive) {
          activeMap.value[connId] = prevActive
        }
      } else if (getConnectionEpoch(connId) === discEpoch) {
        // Never wipe state/caches belonging to a newer reconnect that started after this disconnect!
        delete activeMap.value[connId]
        schemaStore.clearConnectionCache(connId)
        uiStore.notify('info', '已断开连接并释放会话与缓存')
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
