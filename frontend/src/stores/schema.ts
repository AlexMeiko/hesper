import { defineStore } from 'pinia'
import { markRaw, reactive, ref } from 'vue'
import { api, parseAppError } from '@/api/client'
import {
  EngineType,
  ObjectKind,
  type CompletionCatalog,
  type DatabaseInfo,
  type ObjectSummary,
  type SchemaChanges,
  type SchemaInfo,
  type TableSummary,
} from '@/api/types'
import { useConnectionsStore } from './connections'
import { useUiStore } from './ui'
import { useWorkspaceStore, type TabTitleI18n } from './workspace'
import { t } from '@/i18n'

export interface CleanupTargetRef {
  kind: ObjectKind
  name: string
  initialOid?: number
}

export type CleanupCatalogStatus = 'valid' | 'refreshing' | 'failed' | 'invalidated'

export interface CleanupTargetEvaluation {
  status: CleanupCatalogStatus
  reason?: string
}

export interface UncertainCleanupNotice {
  reason: string
  targets: string[]
  errorMessage?: string
}

export type SchemaLoadRaceResult =
  | { kind: 'done'; list: string[] | null }
  | { kind: 'err'; err: unknown }
  | { kind: 'wakeup' }

export interface SchemaObjects {
  tables: TableSummary[]
  views: ObjectSummary[]
  sequences: ObjectSummary[]
  loaded: boolean
  loading: boolean
  error?: string
}

/**
 * What reloading one cache after DDL achieved:
 * - `refreshed`: the reload stored fresh data;
 * - `failed`: the reload itself failed (the object list loader has already announced such a failure, naming
 *   its scope);
 * - `superseded`: a later load of the same cache took over, and whoever started that load owns its outcome;
 * - `skipped`: the cache was neither cached nor loading, so it was not reloaded.
 */
export type CacheRefreshOutcome = 'refreshed' | 'failed' | 'superseded' | 'skipped'

/**
 * Outcome of reloading one schema after DDL, per cache, as of when each reload settled. `current()` judges the
 * outcomes again at the moment they are reported: a cache that another load of the same connection, database
 * and schema has taken over since (or whose connection was reset) counts as superseded, so an older task never
 * reports a state that a newer load replaced.
 */
export interface SchemaRefreshResult {
  objects: CacheRefreshOutcome
  catalog: CacheRefreshOutcome
  current(): { objects: CacheRefreshOutcome; catalog: CacheRefreshOutcome }
}

type LoadOutcome = 'stored' | 'failed' | 'superseded'

/**
 * Dedicated metadata & explorer cache store (per docs/03).
 * Deduplicates concurrent in-flight requests and guards writes with per-connection epochs
 * and per-key request tokens so stale refreshes or post-disconnect responses never corrupt state.
 */
export const useSchemaStore = defineStore('schema', () => {
  const databasesMap = ref<Record<string, DatabaseInfo[]>>({})
  const schemasMap = ref<Record<string, string[]>>({}) // key: dbKey(connId, db)
  // Prototype-free Map<dbKey, Map<schemaName, oid>> so schema names like "__proto__" work identically to any normal name.
  const schemaOidsMap = new Map<string, Map<string, number>>()
  const objectsMap = ref<Record<string, SchemaObjects>>({}) // key: objKey(connId, db, schema)
  const catalogMap = ref<Record<string, CompletionCatalog>>({}) // key: objKey(connId, db, schema)
  // Per-schema monotonic invalidation version (bumped on disappearance, OID replacement, or known schema DDL)
  // so modals and context menus can reactively invalidate stale targets via one single source of truth.
  const schemaInvalidationVer = reactive<Record<string, number>>({})

  // Non-reactive in-flight Promise maps and monotonicity guards
  const inflightDatabases = new Map<string, Promise<DatabaseInfo[] | null>>()
  const inflightSchemas = new Map<string, Promise<string[] | null>>()
  const inflightObjects = new Map<string, Promise<SchemaObjects | null>>()
  const inflightCatalog = new Map<string, Promise<CompletionCatalog | null>>()
  const schemaSettleWaiters = new Map<string, Set<{ afterSeq: number; wake: () => void }>>()
  const objectsLoadVer = reactive<Record<string, number>>({})
  // Persists unverified cleanup outcomes per (connId, effectiveDb, schema) across modal close/reopen
  // until the user explicitly acknowledges after inspecting live objects or the connection/DB resets.
  const uncertainCleanupMap = reactive<Record<string, UncertainCleanupNotice>>({})

  const connEpochs = new Map<string, number>()
  const reqSeqs = new Map<string, number>()
  const dbEvictSeqs = new Map<string, number>()
  const schemaStaleAfterSeq = new Map<string, number>()
  const schemaLatestFailure = new Map<string, { seq: number; epoch: number; err: unknown; notified: boolean }>()
  const schemaFailureBySeq = new Map<string, { seq: number; epoch: number; err: unknown; notified: boolean }>()
  // Reactive tick bumped when inflightSchemas or schemaStaleAfterSeq changes so Vue computeds stay in sync.
  const schemaLoadStateVer = ref(0)

  function notifySchemaWaiters(key: string, settledSeq: number) {
    const set = schemaSettleWaiters.get(key)
    if (!set || set.size === 0) return
    const toWake: Array<{ afterSeq: number; wake: () => void }> = []
    for (const entry of set) {
      if (settledSeq === 0 || settledSeq > entry.afterSeq) {
        toWake.push(entry)
      }
    }
    for (const entry of toWake) {
      set.delete(entry)
    }
    if (set.size === 0) {
      schemaSettleWaiters.delete(key)
    }
    for (const entry of toWake) {
      entry.wake()
    }
  }

  /**
   * Resolves as soon as a NEWER loadSchemas (seq > afterSeq) settles (succeeds or fails) or the database
   * cache is evicted/cleared, without racing against the exact same request (afterSeq) that the caller is
   * already awaiting. Returns a cancel callback so callers clean up their registration once settled.
   */
  function waitForSchemaSettle(connId: string, db: string, afterSeq: number): { promise: Promise<void>; cancel: () => void } {
    const key = dbKey(connId, db)
    let entry: { afterSeq: number; wake: () => void } | null = null
    const promise = new Promise<void>((resolve) => {
      entry = { afterSeq, wake: resolve }
      let set = schemaSettleWaiters.get(key)
      if (!set) {
        set = new Set()
        schemaSettleWaiters.set(key, set)
      }
      set.add(entry)
    })
    const cancel = () => {
      if (!entry) return
      const set = schemaSettleWaiters.get(key)
      if (set) {
        set.delete(entry)
        if (set.size === 0) schemaSettleWaiters.delete(key)
      }
      entry = null
    }
    return { promise, cancel }
  }

  /**
   * Shared wakeup-aware awaiter used by both schema-load initiators and joiners (OverviewTab and
   * ExplorerSidebar browse sync) so a newer refresh finishing or failing wakes up callers immediately
   * even if an earlier slow loadSchemas request never resolves.
   */
  async function awaitSchemaLoad(
    connId: string,
    db: string,
    promise: Promise<string[] | null>,
    waitedSeq: number,
  ): Promise<SchemaLoadRaceResult> {
    const waiter = waitForSchemaSettle(connId, db, waitedSeq)
    try {
      return await Promise.race<SchemaLoadRaceResult>([
        promise.then(
          (list) => ({ kind: 'done', list }),
          (err) => ({ kind: 'err', err }),
        ),
        waiter.promise.then(() => ({ kind: 'wakeup' })),
      ])
    } finally {
      waiter.cancel()
    }
  }

  function getSchemaInvalidationVer(connId: string, db: string, schema: string): number {
    return schemaInvalidationVer[objKey(connId, db, schema)] ?? 0
  }

  function getObjectsLoadVer(connId: string, db: string, schema: string): number {
    const effectiveDb = resolveEffectiveDatabase(connId, db)
    return objectsLoadVer[objKey(connId, effectiveDb, schema)] ?? 0
  }

  function isObjectsLoading(connId: string, db: string, schema: string): boolean {
    const effectiveDb = resolveEffectiveDatabase(connId, db)
    return Boolean(objectsMap.value[objKey(connId, effectiveDb, schema)]?.loading)
  }

  function buildCatalogObjectLookup(entry: SchemaObjects): {
    tables: Map<string, number | undefined>
    views: Map<string, number | undefined>
    matviews: Map<string, number | undefined>
    sequences: Map<string, number | undefined>
  } {
    const tables = new Map<string, number | undefined>()
    for (const t of entry.tables) {
      tables.set(t.name, t.oid)
    }
    const views = new Map<string, number | undefined>()
    const matviews = new Map<string, number | undefined>()
    for (const v of entry.views) {
      if (v.kind === 'matview') {
        matviews.set(v.name, v.oid)
      } else {
        views.set(v.name, v.oid)
      }
    }
    const sequences = new Map<string, number | undefined>()
    for (const s of entry.sequences) {
      sequences.set(s.name, s.oid)
    }
    return { tables, views, matviews, sequences }
  }

  function lookupCatalogObjectInIndex(
    idx: ReturnType<typeof buildCatalogObjectLookup>,
    kind: ObjectKind,
    name: string,
  ): { exists: boolean; oid?: number } {
    switch (kind) {
      case ObjectKind.ObjectTable:
        return idx.tables.has(name) ? { exists: true, oid: idx.tables.get(name) } : { exists: false }
      case ObjectKind.ObjectView:
        return idx.views.has(name) ? { exists: true, oid: idx.views.get(name) } : { exists: false }
      case ObjectKind.ObjectMatView:
        return idx.matviews.has(name) ? { exists: true, oid: idx.matviews.get(name) } : { exists: false }
      case ObjectKind.ObjectSequence:
        return idx.sequences.has(name) ? { exists: true, oid: idx.sequences.get(name) } : { exists: false }
      default:
        return { exists: false }
    }
  }

  /**
   * Looks up one object strictly by its exact ObjectKind in the cached object list for (connId, db, schema)
   * without mixing tables, views, materialized views, and sequences.
   */
  function findCatalogObject(
    connId: string,
    db: string,
    schema: string,
    kind: ObjectKind,
    name: string,
  ): { loaded: boolean; exists: boolean; oid?: number } {
    const effectiveDb = resolveEffectiveDatabase(connId, db)
    const entry = objectsMap.value[objKey(connId, effectiveDb, schema)]
    if (!entry || !entry.loaded) {
      return { loaded: false, exists: false }
    }
    switch (kind) {
      case ObjectKind.ObjectTable: {
        const match = entry.tables.find((t) => t.name === name)
        return { loaded: true, exists: Boolean(match), oid: match?.oid }
      }
      case ObjectKind.ObjectView: {
        const match = entry.views.find((v) => v.name === name && v.kind !== 'matview')
        return { loaded: true, exists: Boolean(match), oid: match?.oid }
      }
      case ObjectKind.ObjectMatView: {
        const match = entry.views.find((v) => v.name === name && v.kind === 'matview')
        return { loaded: true, exists: Boolean(match), oid: match?.oid }
      }
      case ObjectKind.ObjectSequence: {
        const match = entry.sequences.find((s) => s.name === name)
        return { loaded: true, exists: Boolean(match), oid: match?.oid }
      }
      default:
        return { loaded: true, exists: false }
    }
  }

  function hasCurrentSchemaFailure(connId: string, db: string): boolean {
    void schemaLoadStateVer.value
    const key = dbKey(connId, db)
    const f = schemaLatestFailure.get(key)
    return Boolean(f && f.epoch === getEpoch(connId) && f.seq === reqSeqs.get(`sch::${key}`))
  }

  /**
   * Single shared cleanup target validator used by both ExplorerSidebar context menu and CleanupConfirmModal
   * (before first dispatch and before every SSH challenge retry). Strictly distinguishes refreshing, failed,
   * invalidated, and valid states, matches objects strictly by ObjectKind, and verifies PostgreSQL relation OIDs.
   */
  function evaluateCleanupTargets(params: {
    connectionId: string
    database: string
    schema: string
    targets: CleanupTargetRef[]
    initialDbEvictSeq?: number
    initialSchemaInvalidationVer?: number
    initialSchemaOid?: number
  }): CleanupTargetEvaluation {
    void schemaLoadStateVer.value
    const connStore = useConnectionsStore()
    const conn = connStore.getConnection(params.connectionId)
    const active = connStore.getActive(params.connectionId)
    if (!active) {
      return { status: 'invalidated', reason: t('wb.schema.connDisconnected') }
    }
    const effectiveDb = resolveEffectiveDatabase(params.connectionId, params.database)
    const hasSchemas = Boolean(active.capabilities.hasSchemas)
    const isPostgres = (active.detectedType ?? conn?.driver) === EngineType.EnginePostgres
    const oKey = objKey(params.connectionId, effectiveDb, params.schema)
    const objEntry = objectsMap.value[oKey]
    void objectsLoadVer[oKey]

    if (
      params.initialDbEvictSeq !== undefined &&
      getDatabaseEvictSeq(params.connectionId, effectiveDb) !== params.initialDbEvictSeq
    ) {
      return {
        status: 'invalidated',
        reason: t('wb.schema.dbCacheInvalidated', { db: effectiveDb }),
      }
    }

    if (hasSchemas && effectiveDb && params.schema) {
      const curVer = getSchemaInvalidationVer(params.connectionId, effectiveDb, params.schema)
      if (
        params.initialSchemaInvalidationVer !== undefined &&
        curVer !== params.initialSchemaInvalidationVer
      ) {
        return {
          status: 'invalidated',
          reason: t('wb.schema.schemaDisappeared', { schema: params.schema }),
        }
      }
      if (
        params.initialSchemaOid !== undefined &&
        getSchemaOid(params.connectionId, effectiveDb, params.schema) !== params.initialSchemaOid
      ) {
        return {
          status: 'invalidated',
          reason: t('wb.schema.schemaOidChanged', { schema: params.schema }),
        }
      }
    }

    if (
      (hasSchemas && effectiveDb && isSchemasLoading(params.connectionId, effectiveDb)) ||
      Boolean(objEntry?.loading)
    ) {
      return {
        status: 'refreshing',
        reason: t('wb.schema.catalogRefreshing'),
      }
    }

    if (hasSchemas && effectiveDb && params.schema) {
      if (hasFreshSchemas(params.connectionId, effectiveDb)) {
        const fresh = schemasMap.value[dbKey(params.connectionId, effectiveDb)] ?? []
        if (!fresh.includes(params.schema)) {
          return {
            status: 'invalidated',
            reason: t('wb.schema.schemaNotInLatest', { schema: params.schema }),
          }
        }
      } else if (hasCurrentSchemaFailure(params.connectionId, effectiveDb)) {
        return {
          status: 'failed',
          reason: t('wb.schema.schemaRefreshFailed'),
        }
      } else {
        return {
          status: 'invalidated',
          reason: t('wb.schema.schemaUnconfirmed'),
        }
      }
    }

    if (objEntry?.error) {
      return {
        status: 'failed',
        reason: t('wb.schema.objectsRefreshFailed', { error: objEntry.error }),
      }
    }
    if (!objEntry || !objEntry.loaded) {
      return {
        status: 'invalidated',
        reason: t('wb.schema.objectsNotLoaded'),
      }
    }

    const lookupIndex = buildCatalogObjectLookup(objEntry)
    for (const target of params.targets) {
      const found = lookupCatalogObjectInIndex(lookupIndex, target.kind, target.name)
      if (!found.exists) {
        return {
          status: 'invalidated',
          reason: t('wb.schema.targetRemovedOrKindChanged', { name: target.name }),
        }
      }
      if (isPostgres) {
        if (!found.oid || !target.initialOid || found.oid !== target.initialOid) {
          return {
            status: 'invalidated',
            reason: t('wb.schema.pgOidMismatch', { name: target.name }),
          }
        }
      }
    }

    return { status: 'valid' }
  }

  function getDatabaseEvictSeq(connId: string, db: string): number {
    void schemaLoadStateVer.value
    return dbEvictSeqs.get(dbKey(connId, db)) ?? 0
  }

  function getSchemaOid(connId: string, db: string, schema: string): number | undefined {
    void schemaLoadStateVer.value
    if (!connId || !schema) return undefined
    const effectiveDb = resolveEffectiveDatabase(connId, db)
    return schemaOidsMap.get(dbKey(connId, effectiveDb))?.get(schema)
  }

  function getSchemaSeq(connId: string, db: string): number {
    return reqSeqs.get(`sch::${dbKey(connId, db)}`) ?? 0
  }

  function isSchemasLoading(connId: string, db: string): boolean {
    void schemaLoadStateVer.value
    return inflightSchemas.has(dbKey(connId, db))
  }

  function hasFreshSchemas(connId: string, db: string): boolean {
    void schemaLoadStateVer.value
    const key = dbKey(connId, db)
    return schemasMap.value[key] !== undefined && !schemaStaleAfterSeq.has(key) && !inflightSchemas.has(key)
  }

  function clearSchemaFailureHistory(key: string) {
    schemaLatestFailure.delete(key)
    const prefix = `${key}::`
    for (const k of schemaFailureBySeq.keys()) {
      if (k.startsWith(prefix)) schemaFailureBySeq.delete(k)
    }
  }

  function getLatestSchemaFailure(connId: string, db: string, afterSeq: number): { seq: number; err: unknown } | undefined {
    const key = dbKey(connId, db)
    const f = schemaLatestFailure.get(key)
    if (!f) return undefined
    if (f.epoch !== getEpoch(connId) || f.seq !== reqSeqs.get(`sch::${key}`) || f.seq <= afterSeq) {
      return undefined
    }
    return { seq: f.seq, err: f.err }
  }

  /**
   * Claims the single error toast slot for one failed loadSchemas request (identified by seq).
   * Only the first active observer emits a scoped error notice; any other observer waiting on the same
   * failed request returns false without duplicating the toast. Callers whose tab was closed or superseded
   * must NOT invoke this helper so late failures stay silent.
   */
  function notifySchemaLoadFailureOnce(connId: string, db: string, seq: number, err: unknown): boolean {
    const key = dbKey(connId, db)
    const failure = seq > 0 ? schemaFailureBySeq.get(`${key}::${seq}`) : schemaLatestFailure.get(key)
    if (failure) {
      if (failure.notified) return false
      failure.notified = true
    }
    useUiStore().notify(
      'error',
      t('wb.schema.loadSchemasFailedTitle'),
      t('wb.schema.scopeErrorDetail', { scope: describeScope(connId, db, ''), message: parseAppError(err).message }),
    )
    return true
  }

  function getEpoch(connId: string): number {
    return connEpochs.get(connId) ?? 0
  }

  function nextSeq(scopedKey: string): number {
    const next = (reqSeqs.get(scopedKey) ?? 0) + 1
    reqSeqs.set(scopedKey, next)
    return next
  }

  function isCurrent(connId: string, epoch: number, scopedKey: string, seq: number): boolean {
    return getEpoch(connId) === epoch && reqSeqs.get(scopedKey) === seq
  }

  /**
   * Shared in-flight coalescing, epoch/sequence validity check, and own-promise cleanup across
   * all 4 metadata caches. Loaders check `checkCurrent()` and return `null` when invalidated
   * (e.g. after disconnect) or superseded by a newer forced refresh so callers stop cleanly.
   */
  function runDeduped<T>(opts: {
    connId: string
    key: string
    seqPrefix: string
    force: boolean
    inflight: Map<string, Promise<T>>
    run: (checkCurrent: () => boolean, seq: number, epoch: number) => Promise<T>
  }): Promise<T> {
    if (!opts.force && opts.inflight.has(opts.key)) {
      return opts.inflight.get(opts.key)!
    }

    const epoch = getEpoch(opts.connId)
    const seqKey = `${opts.seqPrefix}::${opts.key}`
    const seq = nextSeq(seqKey)
    const checkCurrent = () => isCurrent(opts.connId, epoch, seqKey, seq)

    let promise!: Promise<T>
    promise = opts.run(checkCurrent, seq, epoch).finally(() => {
      if (opts.inflight.get(opts.key) === promise) {
        opts.inflight.delete(opts.key)
        if (opts.inflight === (inflightSchemas as unknown)) {
          schemaLoadStateVer.value++
        }
      }
    })

    opts.inflight.set(opts.key, promise)
    if (opts.inflight === (inflightSchemas as unknown)) {
      schemaLoadStateVer.value++
    }
    return promise
  }

  function dbKey(connId: string, db: string): string {
    return JSON.stringify([connId, db])
  }

  function objKey(connId: string, db: string, schema: string): string {
    return JSON.stringify([connId, db, schema])
  }

  function parseDbKey(key: string): [string, string] | null {
    try {
      const parsed = JSON.parse(key)
      if (Array.isArray(parsed) && parsed.length === 2 && typeof parsed[0] === 'string' && typeof parsed[1] === 'string') {
        return [parsed[0], parsed[1]]
      }
    } catch {
      // ignore invalid key
    }
    return null
  }

  function parseObjKey(key: string): [string, string, string] | null {
    try {
      const parsed = JSON.parse(key)
      if (
        Array.isArray(parsed) &&
        parsed.length === 3 &&
        typeof parsed[0] === 'string' &&
        typeof parsed[1] === 'string' &&
        typeof parsed[2] === 'string'
      ) {
        return [parsed[0], parsed[1], parsed[2]]
      }
    } catch {
      // ignore invalid key
    }
    return null
  }

  /**
   * Resolves the effective database identifier from backend-authoritative ConnectResult
   * without scattering engine-specific literals across UI components.
   */
  function resolveEffectiveDatabase(connId: string, db?: string): string {
    if (db) return db
    const connStore = useConnectionsStore()
    const active = connStore.getActive(connId)
    const conn = connStore.getConnection(connId)
    return active?.currentDb || conn?.params.defaultDatabase || ''
  }

  /**
   * Picks a fallback schema from backend-returned schema list when no schema was reported.
   */
  function resolveDefaultSchema(schemas: string[], preferred?: string): string {
    if (preferred) return preferred
    if (schemas.length === 0) return ''
    return schemas.includes('public') ? 'public' : schemas[0]
  }

  function setDatabases(connId: string, list: DatabaseInfo[]) {
    databasesMap.value[connId] = list
  }

  async function loadDatabases(connId: string, force = false): Promise<DatabaseInfo[] | null> {
    if (!force && databasesMap.value[connId]) {
      return databasesMap.value[connId]
    }
    return runDeduped({
      connId,
      key: connId,
      seqPrefix: 'db',
      force,
      inflight: inflightDatabases,
      run: async (checkCurrent) => {
        const list = await api.listDatabases(connId)
        if (!checkCurrent()) return null
        databasesMap.value[connId] = list
        return list
      },
    })
  }

  /**
   * Names the object tree a load belongs to so a failure notice cannot be mistaken for another one: the
   * connection, then the database and schema where the engine has them, or the file of a SQLite connection.
   */
  function describeScope(connId: string, db: string, schema: string): string {
    const connStore = useConnectionsStore()
    const conn = connStore.getConnection(connId)
    const caps = connStore.getActive(connId)?.capabilities
    const parts = [t('wb.schema.scopeConnection', { name: conn?.name || connId })]
    if (caps?.hasDatabases === false) {
      if (conn?.params.filePath) parts.push(t('wb.schema.scopeFile', { path: conn.params.filePath }))
    } else if (db) {
      parts.push(t('wb.schema.scopeDatabase', { db }))
    }
    if (caps?.hasSchemas && schema) parts.push(t('wb.schema.scopeSchema', { schema }))
    return parts.join(' · ')
  }

  /** The schema list load of one database still in flight, if any. */
  function pendingSchemas(connId: string, db: string): Promise<string[] | null> | undefined {
    return inflightSchemas.get(dbKey(connId, db))
  }

  /**
   * Purges cached objects, cached completion catalogs, and in-flight object/catalog loads for a specific set of
   * invalidated schemas (disappeared, OID-replaced under the same name, or directly mutated by known Schema DDL),
   * bumps reactive per-schema invalidation counters, and notifies the workspace store so OverviewTab, BrowseTab,
   * drafts, commit-unknown contexts, and open preview/cleanup modals are invalidated uniformly.
   */
  function invalidateSchemas(
    connId: string,
    db: string,
    schemas: Iterable<string>,
    reason: string,
    reasonI18n?: TabTitleI18n,
  ) {
    if (!connId || !db) return
    const targetSet = new Set<string>()
    for (const s of schemas) {
      if (s) targetSet.add(s)
    }
    if (targetSet.size === 0) return

    const matchesTarget = (k: string): boolean => {
      const parsed = parseObjKey(k)
      return parsed !== null && parsed[0] === connId && parsed[1] === db && targetSet.has(parsed[2])
    }

    for (const k of Object.keys(objectsMap.value)) {
      if (matchesTarget(k)) {
        delete objectsMap.value[k]
        nextSeq(`obj::${k}`)
      }
    }
    for (const k of Object.keys(catalogMap.value)) {
      if (matchesTarget(k)) {
        delete catalogMap.value[k]
        nextSeq(`cat::${k}`)
      }
    }
    for (const k of inflightObjects.keys()) {
      if (matchesTarget(k)) {
        nextSeq(`obj::${k}`)
        inflightObjects.delete(k)
      }
    }
    for (const k of inflightCatalog.keys()) {
      if (matchesTarget(k)) {
        nextSeq(`cat::${k}`)
        inflightCatalog.delete(k)
      }
    }
    for (const s of targetSet) {
      const k = objKey(connId, db, s)
      nextSeq(`obj::${k}`)
      nextSeq(`cat::${k}`)
      delete uncertainCleanupMap[k]
      schemaInvalidationVer[k] = (schemaInvalidationVer[k] ?? 0) + 1
    }

    useWorkspaceStore().handleInvalidatedSchemas(connId, db, targetSet, reason, reasonI18n)
  }

  /**
   * Collects every schema name that vanished from currentSchemas OR changed its PG pg_namespace.oid between
   * refreshes (detecting external drop-and-recreate even when two consecutive lists contain the same name).
   */
  function collectInvalidatedSchemas(
    connId: string,
    db: string,
    oldSchemas: string[] | undefined,
    oldOids: Map<string, number> | undefined,
    currentInfos: SchemaInfo[],
  ): { disappeared: Set<string>; oidReplaced: Set<string> } {
    const validSet = new Set(currentInfos.map((s) => s.name))
    const disappeared = new Set<string>()
    const oidReplaced = new Set<string>()

    for (const s of oldSchemas ?? []) {
      if (s && !validSet.has(s)) disappeared.add(s)
    }
    if (oldOids) {
      for (const s of oldOids.keys()) {
        if (s && !validSet.has(s)) disappeared.add(s)
      }
    }

    const scanMissing = (keys: Iterable<string>) => {
      for (const k of keys) {
        const parsed = parseObjKey(k)
        if (!parsed || parsed[0] !== connId || parsed[1] !== db) continue
        if (parsed[2] !== '' && !validSet.has(parsed[2])) {
          disappeared.add(parsed[2])
        }
      }
    }
    scanMissing(Object.keys(objectsMap.value))
    scanMissing(Object.keys(catalogMap.value))
    scanMissing(inflightObjects.keys())
    scanMissing(inflightCatalog.keys())

    if (oldOids) {
      for (const info of currentInfos) {
        const prevOid = oldOids.get(info.name)
        if (prevOid && info.oid && prevOid !== info.oid) {
          oidReplaced.add(info.name)
        }
      }
    }
    return { disappeared, oidReplaced }
  }

  async function loadSchemas(connId: string, db: string, force = false): Promise<string[] | null> {
    const key = dbKey(connId, db)
    if (!force && schemasMap.value[key] && !schemaStaleAfterSeq.has(key)) {
      return schemasMap.value[key]
    }
    return runDeduped({
      connId,
      key,
      seqPrefix: 'sch',
      force,
      inflight: inflightSchemas,
      run: async (checkCurrent, seq, epoch) => {
        // A forced reload marks any pre-existing cached schema list stale immediately using this request's
        // sequence number so waiting callers cannot fall back to a pre-DDL list if this reload fails.
        // Do not bump schemaLoadStateVer until runDeduped registers inflightSchemas synchronously right
        // after opts.run() starts; otherwise sync watchers observe stale-without-inflight as invalidated.
        schemaLatestFailure.delete(key)
        if (force && schemasMap.value[key] !== undefined) {
          schemaStaleAfterSeq.set(key, seq)
        }
        try {
          const infos = await api.listSchemaInfos(connId, db)
          if (!checkCurrent()) return null
          const list = infos.map((s) => s.name)
          const nextOids = new Map<string, number>()
          for (const info of infos) {
            if (info.oid) nextOids.set(info.name, info.oid)
          }
          const oldSchemas = schemasMap.value[key]
          const oldOids = schemaOidsMap.get(key)
          const { disappeared, oidReplaced } = collectInvalidatedSchemas(connId, db, oldSchemas, oldOids, infos)

          schemasMap.value[key] = list
          schemaOidsMap.set(key, nextOids)
          schemaStaleAfterSeq.delete(key)
          clearSchemaFailureHistory(key)

          if (disappeared.size > 0) {
            invalidateSchemas(
              connId,
              db,
              disappeared,
              t('wb.schema.schemaRemovedStale'),
              { key: 'wb.schema.schemaRemovedStale' },
            )
          }
          if (oidReplaced.size > 0) {
            invalidateSchemas(
              connId,
              db,
              oidReplaced,
              t('wb.schema.schemaRecreatedStale'),
              { key: 'wb.schema.schemaRecreatedStale' },
            )
          }
          useWorkspaceStore().reconcileOverviewTabsForSchemas(connId, db, list)
          schemaLoadStateVer.value++
          notifySchemaWaiters(key, seq)
          return list
        } catch (err) {
          if (!checkCurrent()) return null
          if (schemaStaleAfterSeq.has(key)) {
            delete schemasMap.value[key]
            schemaStaleAfterSeq.delete(key)
          }
          const failure = { seq, epoch, err, notified: false }
          schemaLatestFailure.set(key, failure)
          schemaFailureBySeq.set(`${key}::${seq}`, failure)
          schemaLoadStateVer.value++
          notifySchemaWaiters(key, seq)
          throw err
        }
      },
    })
  }

  async function loadObjects(connId: string, db: string, schema: string, force = false): Promise<SchemaObjects | null> {
    const effectiveDb = resolveEffectiveDatabase(connId, db)
    const key = objKey(connId, effectiveDb, schema)
    const existing = objectsMap.value[key]
    if (existing && existing.loaded && !force) {
      return existing
    }

    const connStore = useConnectionsStore()
    const uiStore = useUiStore()
    const caps = connStore.getActive(connId)?.capabilities

    return runDeduped({
      connId,
      key,
      seqPrefix: 'obj',
      force,
      inflight: inflightObjects,
      run: async (checkCurrent) => {
        objectsMap.value[key] = {
          tables: existing?.tables ?? [],
          views: existing?.views ?? [],
          sequences: existing?.sequences ?? [],
          loaded: existing?.loaded ?? false,
          loading: true,
          error: undefined,
        }
        try {
          const [tables, views, sequences] = await Promise.all([
            caps?.viewDefinitionsOnly ? Promise.resolve([]) : api.listTables(connId, effectiveDb, schema),
            caps?.supportsViews ? api.listViews(connId, effectiveDb, schema) : Promise.resolve([]),
            caps?.supportsSequences ? api.listSequences(connId, effectiveDb, schema) : Promise.resolve([]),
          ])
          if (!checkCurrent()) return null
          const result: SchemaObjects = {
            tables: markRaw(tables),
            views: markRaw(views),
            sequences: markRaw(sequences),
            loaded: true,
            loading: false,
            error: undefined,
          }
          objectsMap.value[key] = result
          objectsLoadVer[key] = (objectsLoadVer[key] ?? 0) + 1
          return result
        } catch (err) {
          if (!checkCurrent()) return null
          const e = parseAppError(err)
          objectsMap.value[key] = {
            tables: [],
            views: [],
            sequences: [],
            loaded: false,
            loading: false,
            error: e.message || t('wb.schema.loadObjectsFailedTitle'),
          }
          // The one notice for a real failure of this shared tree, whoever started the load.
          uiStore.notify(
            'error',
            t('wb.schema.loadObjectsFailedTitle'),
            t('wb.schema.scopeErrorDetail', { scope: describeScope(connId, effectiveDb, schema), message: e.message }),
          )
          throw e
        }
      },
    })
  }

  async function loadCompletionCatalog(
    connId: string,
    db: string,
    schema: string,
    force = false,
  ): Promise<CompletionCatalog | null> {
    return fetchCompletionCatalog(connId, db, schema, force)
  }

  /**
   * loadCompletionCatalog, which every caller sees return null both when the load failed and when a later load
   * superseded it. onOutcome tells the two apart for refreshSchemaAfterDDL; it is not called when no load ran.
   */
  async function fetchCompletionCatalog(
    connId: string,
    db: string,
    schema: string,
    force: boolean,
    onOutcome?: (outcome: LoadOutcome) => void,
  ): Promise<CompletionCatalog | null> {
    if (!connId) return null
    const connStore = useConnectionsStore()
    const active = connStore.getActive(connId)
    const effectiveDb = resolveEffectiveDatabase(connId, db)
    if (active?.capabilities.hasDatabases !== false && !effectiveDb) {
      return null
    }

    const key = objKey(connId, effectiveDb, schema)
    if (!force && catalogMap.value[key]) {
      return catalogMap.value[key]
    }
    return runDeduped({
      connId,
      key,
      seqPrefix: 'cat',
      force,
      inflight: inflightCatalog,
      run: async (checkCurrent) => {
        try {
          const cat = await api.fetchCompletionCatalog(connId, effectiveDb, schema)
          if (!checkCurrent()) {
            onOutcome?.('superseded')
            return null
          }
          if (!cat) {
            onOutcome?.('failed')
            return null
          }
          catalogMap.value[key] = markRaw(cat)
          onOutcome?.('stored')
          return catalogMap.value[key]
        } catch {
          onOutcome?.(checkCurrent() ? 'failed' : 'superseded')
          return null
        }
      },
    })
  }

  function evictDatabaseCache(connId: string, db: string) {
    if (!connId || !db) return
    const dKey = dbKey(connId, db)
    dbEvictSeqs.set(dKey, (dbEvictSeqs.get(dKey) ?? 0) + 1)
    delete schemasMap.value[dKey]
    schemaOidsMap.delete(dKey)
    schemaStaleAfterSeq.delete(dKey)
    clearSchemaFailureHistory(dKey)
    inflightSchemas.delete(dKey)
    schemaLoadStateVer.value++
    notifySchemaWaiters(dKey, 0)
    nextSeq(`sch::${dKey}`)

    const matchesDbObjKey = (k: string): boolean => {
      const parsed = parseObjKey(k)
      return parsed !== null && parsed[0] === connId && parsed[1] === db
    }
    for (const k of Object.keys(objectsMap.value)) {
      if (matchesDbObjKey(k)) {
        delete objectsMap.value[k]
        nextSeq(`obj::${k}`)
      }
    }
    for (const k of Object.keys(catalogMap.value)) {
      if (matchesDbObjKey(k)) {
        delete catalogMap.value[k]
        nextSeq(`cat::${k}`)
      }
    }
    // A first catalog load still in flight has no cache entry above, so advance in-flight sequences here
    // as well; otherwise its checkCurrent() still passes and the stale result is written back.
    for (const k of inflightObjects.keys()) {
      if (matchesDbObjKey(k)) {
        nextSeq(`obj::${k}`)
        inflightObjects.delete(k)
      }
    }
    for (const k of inflightCatalog.keys()) {
      if (matchesDbObjKey(k)) {
        nextSeq(`cat::${k}`)
        inflightCatalog.delete(k)
      }
    }
    for (const k of Object.keys(uncertainCleanupMap)) {
      if (matchesDbObjKey(k)) delete uncertainCleanupMap[k]
    }
  }

  /**
   * Records an unverified cleanup outcome for (connId, db, schema) and immediately evicts stale
   * object & completion caches for that scope so closing/reopening the cleanup modal cannot reuse
   * stale pre-cleanup catalog state or blindly re-dispatch the same targets.
   * When expectedConnEpoch, expectedDbEvictSeq, expectedSchemaInvalidationVer, or expectedSchemaOid
   * is provided, writes are skipped if the connection epoch, database eviction sequence, or PG schema
   * identity has already advanced (e.g. reconnect, DROP DATABASE, or PG schema replacement).
   */
  function markScopeCleanupUncertain(
    connId: string,
    db: string,
    schema: string,
    notice: UncertainCleanupNotice,
    expectedConnEpoch?: number,
    expectedDbEvictSeq?: number,
    expectedSchemaInvalidationVer?: number,
    expectedSchemaOid?: number,
  ): boolean {
    if (!connId) return false
    if (
      expectedConnEpoch !== undefined &&
      useConnectionsStore().getConnectionEpoch(connId) !== expectedConnEpoch
    ) {
      return false
    }
    const effectiveDb = resolveEffectiveDatabase(connId, db)
    if (expectedDbEvictSeq !== undefined && getDatabaseEvictSeq(connId, effectiveDb) !== expectedDbEvictSeq) {
      return false
    }
    if (
      expectedSchemaInvalidationVer !== undefined &&
      getSchemaInvalidationVer(connId, effectiveDb, schema) !== expectedSchemaInvalidationVer
    ) {
      return false
    }
    if (expectedSchemaOid !== undefined) {
      const currentOid = schemaOidsMap.get(dbKey(connId, effectiveDb))?.get(schema)
      if (currentOid !== expectedSchemaOid) {
        return false
      }
    }
    const key = objKey(connId, effectiveDb, schema)
    uncertainCleanupMap[key] = {
      reason: notice.reason,
      targets: [...notice.targets],
      ...(notice.errorMessage ? { errorMessage: notice.errorMessage } : {}),
    }
    delete objectsMap.value[key]
    delete catalogMap.value[key]
    nextSeq(`obj::${key}`)
    nextSeq(`cat::${key}`)
    inflightObjects.delete(key)
    inflightCatalog.delete(key)
    objectsLoadVer[key] = (objectsLoadVer[key] ?? 0) + 1
    return true
  }

  function getScopeCleanupUncertain(connId: string, db: string, schema: string): UncertainCleanupNotice | null {
    if (!connId) return null
    const effectiveDb = resolveEffectiveDatabase(connId, db)
    return uncertainCleanupMap[objKey(connId, effectiveDb, schema)] ?? null
  }

  function clearScopeCleanupUncertain(connId: string, db: string, schema: string) {
    if (!connId) return
    const effectiveDb = resolveEffectiveDatabase(connId, db)
    delete uncertainCleanupMap[objKey(connId, effectiveDb, schema)]
  }

  /**
   * Invalidates object and completion caches for all OTHER schemas within the same database
   * (e.g. after PostgreSQL DROP ... CASCADE may have removed dependent views in sibling schemas).
   */
  function invalidateDatabaseOtherSchemas(connId: string, db: string, excludeSchemas: string | ReadonlySet<string>) {
    if (!connId) return
    const matchesOtherSchema = (k: string): boolean => {
      const parsed = parseObjKey(k)
      if (!parsed || parsed[0] !== connId) return false
      if (db && parsed[1] !== db) return false
      if (typeof excludeSchemas === 'string') {
        return parsed[2] !== excludeSchemas
      }
      return !excludeSchemas.has(parsed[2])
    }
    for (const k of Object.keys(objectsMap.value)) {
      if (matchesOtherSchema(k)) {
        delete objectsMap.value[k]
        nextSeq(`obj::${k}`)
      }
    }
    for (const k of Object.keys(catalogMap.value)) {
      if (matchesOtherSchema(k)) {
        delete catalogMap.value[k]
        nextSeq(`cat::${k}`)
      }
    }
    // Same as evictDatabaseCache: invalidate first loads that are still in flight, not just cached keys.
    for (const k of inflightObjects.keys()) {
      if (matchesOtherSchema(k)) {
        nextSeq(`obj::${k}`)
        inflightObjects.delete(k)
      }
    }
    for (const k of inflightCatalog.keys()) {
      if (matchesOtherSchema(k)) {
        nextSeq(`cat::${k}`)
        inflightCatalog.delete(k)
      }
    }
  }

  /**
   * Reloads the cached metadata of one schema after DDL changed its objects, for every entry point that
   * runs DDL. Object lists and completion catalogs are reloaded when they are cached OR still loading: a
   * first load has no cache entry yet, but its response predates the DDL as well. The forced reloads are
   * dispatched before this returns, and dispatching advances the request sequence of the key, so a response
   * of any load started before the DDL can no longer write back. The old completion catalog is dropped first:
   * the editor must not offer objects the DDL removed, and if the reload fails the next access loads it again
   * instead of reusing the stale entry. A failed object list reload already leaves its entry unloaded. Scopes
   * that are neither cached nor loading are left alone so unopened databases are never connected in the
   * background; `reloadObjects` reloads the object list regardless.
   *
   * A reload superseded by a later load of the same cache is reported as such, not as a failure: the later
   * load's caller owns that outcome. Dispatching takes the request sequence synchronously, so it is captured
   * here and lets `current()` tell, when the outcome is reported, whether a newer load has started since.
   */
  function refreshSchemaAfterDDL(
    connId: string,
    db: string,
    schema: string,
    opts?: { reloadObjects?: boolean },
  ): Promise<SchemaRefreshResult> {
    const effectiveDb = resolveEffectiveDatabase(connId, db)
    const key = objKey(connId, effectiveDb, schema)
    const epoch = getEpoch(connId)
    let objects: Promise<CacheRefreshOutcome> = Promise.resolve('skipped')
    let catalog: Promise<CacheRefreshOutcome> = Promise.resolve('skipped')
    let objectsSeq: number | undefined
    let catalogSeq: number | undefined
    if (opts?.reloadObjects || objectsMap.value[key]?.loaded || inflightObjects.has(key)) {
      objects = loadObjects(connId, effectiveDb, schema, true).then(
        (res): CacheRefreshOutcome => (res !== null ? 'refreshed' : 'superseded'),
        (): CacheRefreshOutcome => 'failed',
      )
      objectsSeq = reqSeqs.get(`obj::${key}`)
    }
    if (catalogMap.value[key] || inflightCatalog.has(key)) {
      delete catalogMap.value[key]
      let outcome: CacheRefreshOutcome = 'skipped'
      catalog = fetchCompletionCatalog(connId, effectiveDb, schema, true, (o) => {
        outcome = o === 'stored' ? 'refreshed' : o
      }).then(() => outcome)
      catalogSeq = reqSeqs.get(`cat::${key}`)
    }
    // A settled reload still speaks for its cache only while no newer load of that cache has started, the
    // connection was not reset, and (for a refreshed one) the fresh data is still in place.
    const judge = (
      outcome: CacheRefreshOutcome,
      seqKey: string,
      seq: number | undefined,
      inPlace: () => boolean,
    ): CacheRefreshOutcome => {
      if (outcome !== 'refreshed' && outcome !== 'failed') return outcome
      if (seq === undefined || !isCurrent(connId, epoch, seqKey, seq)) return 'superseded'
      return outcome === 'refreshed' && !inPlace() ? 'superseded' : outcome
    }
    return Promise.all([objects, catalog]).then(([objectsOutcome, catalogOutcome]) => ({
      objects: objectsOutcome,
      catalog: catalogOutcome,
      current: () => ({
        objects: judge(objectsOutcome, `obj::${key}`, objectsSeq, () => objectsMap.value[key]?.loaded === true),
        catalog: judge(catalogOutcome, `cat::${key}`, catalogSeq, () => catalogMap.value[key] !== undefined),
      }),
    }))
  }

  /**
   * Applies backend-reported structural DDL changes to cached Explorer metadata.
   * Only refreshes schema/object nodes that are already loaded or loading so unopened PG databases are
   * never needlessly connected in the background.
   */
  async function applySchemaChanges(connId: string, changes: SchemaChanges | null | undefined) {
    if (!connId || !changes) return
    const connStore = useConnectionsStore()
    const active = connStore.getActive(connId)
    if (!active) return

    const droppedSet = new Set(changes.droppedDatabases ?? [])
    for (const db of droppedSet) {
      evictDatabaseCache(connId, db)
    }

    const tasks: Array<Promise<unknown>> = []

    if (changes.databasesChanged && active.capabilities.hasDatabases) {
      tasks.push(
        loadDatabases(connId, true).catch(() => {
          // Ignore transient refresh failures; user can manually refresh connection node.
        }),
      )
    }

    if (active.capabilities.hasSchemas) {
      // Treat changedSchemas and changedSchemaTargets strictly as refresh cues — NEVER blindly invalidate
      // drafts or commit-unknown batches on no-op Schema DDL (e.g. CREATE SCHEMA IF NOT EXISTS / ALTER OWNER).
      // loadSchemas compares the post-DDL catalog (actual disappearance or PG pg_namespace.oid change) and
      // invalidates only schemas whose real catalog identity disappeared or changed.
      const wsStore = useWorkspaceStore()
      const refreshDbs = new Set<string>()
      for (const db of changes.changedSchemas ?? []) {
        if (db && !droppedSet.has(db)) refreshDbs.add(db)
      }
      for (const scope of changes.changedSchemaTargets ?? []) {
        const targetDb = resolveEffectiveDatabase(connId, scope.database)
        if (targetDb && !droppedSet.has(targetDb)) refreshDbs.add(targetDb)
      }
      for (const db of refreshDbs) {
        const dKey = dbKey(connId, db)
        const hasOpenTabOnDb = wsStore.tabs.some(
          (t) => (t.kind === 'overview' || t.kind === 'browse') && t.connectionId === connId && t.database === db,
        )
        // Same rule as refreshSchemaAfterDDL: a first load still in flight predates the DDL too, and any open
        // overview/browse tab on this DB also needs the latest catalog to detect real drops or OID replacements.
        if (schemasMap.value[dKey] !== undefined || inflightSchemas.has(dKey) || hasOpenTabOnDb) {
          tasks.push(loadSchemas(connId, db, true).catch(() => {}))
        }
      }
    }

    const refreshedObjTargets = new Set<string>()
    const enqueueObjectRefresh = (effectiveDb: string, effectiveSchema: string) => {
      const dedupKey = objKey(connId, effectiveDb, effectiveSchema)
      if (refreshedObjTargets.has(dedupKey)) return
      refreshedObjTargets.add(dedupKey)
      tasks.push(
        refreshSchemaAfterDDL(connId, effectiveDb, effectiveSchema).then((res) => {
          if (res.current().catalog === 'failed') {
            useUiStore().notify(
              'warning',
              t('wb.cleanup.catalogAutoRefreshFailed'),
              t('wb.cleanup.catalogReloadNextUse', { target: describeScope(connId, effectiveDb, effectiveSchema) }),
            )
          }
        }),
      )
    }

    const wsStoreForObjs = useWorkspaceStore()
    if (active.capabilities.hasSchemas && (changes.crossSchemaDatabases?.length ?? 0) > 0) {
      // Schema-level DROP / CASCADE DDL may remove dependent objects in sibling schemas of the same DB.
      // Invalidate sibling object & completion caches (including in-flight first loads) and reload open/active
      // sibling scopes WITHOUT clearing user grid drafts on sibling browse tabs.
      const changedTargetsByDb = new Map<string, Set<string>>()
      for (const scope of changes.changedSchemaTargets ?? []) {
        const targetDb = resolveEffectiveDatabase(connId, scope.database)
        if (!targetDb || !scope.schema) continue
        let set = changedTargetsByDb.get(targetDb)
        if (!set) {
          set = new Set<string>()
          changedTargetsByDb.set(targetDb, set)
        }
        set.add(scope.schema)
      }
      for (const rawDb of changes.crossSchemaDatabases ?? []) {
        const effectiveDb = resolveEffectiveDatabase(connId, rawDb)
        if (!effectiveDb || droppedSet.has(effectiveDb)) continue
        const excludedTargets = changedTargetsByDb.get(effectiveDb) ?? new Set<string>()
        const siblingReloadObjects = new Set<string>()
        const siblingReloadCatalog = new Set<string>()
        const collectSibling = (k: string, into: Set<string>) => {
          const parsed = parseObjKey(k)
          if (parsed && parsed[0] === connId && parsed[1] === effectiveDb && parsed[2] && !excludedTargets.has(parsed[2])) {
            into.add(parsed[2])
          }
        }
        for (const k of Object.keys(objectsMap.value)) {
          if (objectsMap.value[k]?.loaded) collectSibling(k, siblingReloadObjects)
        }
        for (const k of inflightObjects.keys()) collectSibling(k, siblingReloadObjects)
        for (const k of Object.keys(catalogMap.value)) collectSibling(k, siblingReloadCatalog)
        for (const k of inflightCatalog.keys()) collectSibling(k, siblingReloadCatalog)
        for (const t of wsStoreForObjs.tabs) {
          if (t.connectionId === connId && t.database === effectiveDb && t.schema && !excludedTargets.has(t.schema)) {
            if (t.kind === 'overview' || t.kind === 'browse') {
              siblingReloadObjects.add(t.schema)
            } else if (t.kind === 'query' && t.schemaKnown) {
              siblingReloadCatalog.add(t.schema)
            }
          }
        }
        // Drop cached objects & completion catalogs and advance in-flight sequences across sibling schemas
        // (leaving changedSchemaTargets intact for loadSchemas to detect real disappearance/OID replacement).
        invalidateDatabaseOtherSchemas(connId, effectiveDb, excludedTargets)
        const allSiblings = new Set<string>([...siblingReloadObjects, ...siblingReloadCatalog])
        for (const sch of allSiblings) {
          const dedupKey = objKey(connId, effectiveDb, sch)
          if (refreshedObjTargets.has(dedupKey)) continue
          refreshedObjTargets.add(dedupKey)
          if (siblingReloadObjects.has(sch)) {
            tasks.push(
              loadObjects(connId, effectiveDb, sch, true).catch(() => {}),
            )
          }
          if (siblingReloadCatalog.has(sch)) {
            tasks.push(
              fetchCompletionCatalog(connId, effectiveDb, sch, true, (o) => {
                if (o === 'failed') {
                  useUiStore().notify(
                    'warning',
                    t('wb.cleanup.catalogAutoRefreshFailed'),
                    t('wb.cleanup.catalogReloadNextUse', { target: describeScope(connId, effectiveDb, sch) }),
                  )
                }
              }),
            )
          }
        }
      }
    }
    for (const scope of changes.changedObjects ?? []) {
      const effectiveDb = resolveEffectiveDatabase(connId, scope.database)
      if (effectiveDb && droppedSet.has(effectiveDb)) continue
      if (active.capabilities.hasSchemas && !scope.schema) {
        // Object DDL executed while PG schema attribution was unknown (e.g. SET LOCAL search_path before
        // first snapshot): refresh every already-loaded, in-flight, or open-tab schema of this database so
        // the real target schema (e.g. analytics) is never left stale while only public refreshes.
        const candidateSchemas = new Set<string>()
        const collectFromKey = (k: string) => {
          const parsed = parseObjKey(k)
          if (parsed && parsed[0] === connId && parsed[1] === effectiveDb && parsed[2]) {
            candidateSchemas.add(parsed[2])
          }
        }
        for (const k of Object.keys(objectsMap.value)) {
          if (objectsMap.value[k]?.loaded) collectFromKey(k)
        }
        for (const k of inflightObjects.keys()) collectFromKey(k)
        for (const k of Object.keys(catalogMap.value)) collectFromKey(k)
        for (const k of inflightCatalog.keys()) collectFromKey(k)
        for (const t of wsStoreForObjs.tabs) {
          if (t.connectionId === connId && t.database === effectiveDb && t.schema) {
            if (t.kind === 'overview' || t.kind === 'browse' || (t.kind === 'query' && t.schemaKnown)) {
              candidateSchemas.add(t.schema)
            }
          }
        }
        for (const sch of candidateSchemas) {
          enqueueObjectRefresh(effectiveDb, sch)
        }
        continue
      }
      const effectiveSchema = active.capabilities.hasSchemas ? (scope.schema ?? '') : ''
      enqueueObjectRefresh(effectiveDb, effectiveSchema)
    }

    if (tasks.length > 0) {
      await Promise.allSettled(tasks)
    }
  }

  function clearConnectionCache(connId: string) {
    // Bump connection epoch so any still-in-flight RPC responses are silently discarded
    connEpochs.set(connId, getEpoch(connId) + 1)

    delete databasesMap.value[connId]
    inflightDatabases.delete(connId)

    const matchesConnDb = (k: string) => parseDbKey(k)?.[0] === connId
    const matchesConnObj = (k: string) => parseObjKey(k)?.[0] === connId
    for (const k of Object.keys(schemasMap.value)) {
      if (matchesConnDb(k)) delete schemasMap.value[k]
    }
    for (const k of schemaOidsMap.keys()) {
      if (matchesConnDb(k)) schemaOidsMap.delete(k)
    }
    for (const k of Object.keys(schemaInvalidationVer)) {
      if (matchesConnObj(k)) delete schemaInvalidationVer[k]
    }
    for (const k of schemaStaleAfterSeq.keys()) {
      if (matchesConnDb(k)) schemaStaleAfterSeq.delete(k)
    }
    for (const k of schemaLatestFailure.keys()) {
      if (matchesConnDb(k)) clearSchemaFailureHistory(k)
    }
    for (const k of schemaFailureBySeq.keys()) {
      const idx = k.lastIndexOf('::')
      if (idx > 0 && matchesConnDb(k.slice(0, idx))) schemaFailureBySeq.delete(k)
    }
    for (const k of Object.keys(objectsMap.value)) {
      if (matchesConnObj(k)) delete objectsMap.value[k]
    }
    for (const k of Object.keys(catalogMap.value)) {
      if (matchesConnObj(k)) delete catalogMap.value[k]
    }
    for (const k of Object.keys(objectsLoadVer)) {
      if (matchesConnObj(k)) delete objectsLoadVer[k]
    }
    for (const k of Object.keys(uncertainCleanupMap)) {
      if (matchesConnObj(k)) delete uncertainCleanupMap[k]
    }
    for (const k of inflightSchemas.keys()) {
      if (matchesConnDb(k)) {
        inflightSchemas.delete(k)
        notifySchemaWaiters(k, 0)
      }
    }
    for (const k of schemaSettleWaiters.keys()) {
      if (matchesConnDb(k)) notifySchemaWaiters(k, 0)
    }
    schemaLoadStateVer.value++
    for (const k of inflightObjects.keys()) {
      if (matchesConnObj(k)) inflightObjects.delete(k)
    }
    for (const k of inflightCatalog.keys()) {
      if (matchesConnObj(k)) inflightCatalog.delete(k)
    }
  }

  return {
    databasesMap,
    schemasMap,
    schemaOidsMap,
    schemaInvalidationVer,
    objectsMap,
    catalogMap,
    uncertainCleanupMap,
    dbKey,
    objKey,
    parseDbKey,
    parseObjKey,
    resolveEffectiveDatabase,
    resolveDefaultSchema,
    describeScope,
    setDatabases,
    loadDatabases,
    pendingSchemas,
    waitForSchemaSettle,
    awaitSchemaLoad,
    getDatabaseEvictSeq,
    getSchemaOid,
    getSchemaSeq,
    getSchemaInvalidationVer,
    getObjectsLoadVer,
    objectsLoadVer,
    isSchemasLoading,
    isObjectsLoading,
    findCatalogObject,
    evaluateCleanupTargets,
    hasFreshSchemas,
    getLatestSchemaFailure,
    notifySchemaLoadFailureOnce,
    invalidateSchemas,
    loadSchemas,
    loadObjects,
    loadCompletionCatalog,
    evictDatabaseCache,
    markScopeCleanupUncertain,
    getScopeCleanupUncertain,
    clearScopeCleanupUncertain,
    invalidateDatabaseOtherSchemas,
    refreshSchemaAfterDDL,
    applySchemaChanges,
    clearConnectionCache,
  }
})
