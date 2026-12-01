import { defineStore } from 'pinia'
import { markRaw, ref } from 'vue'
import { api, parseAppError } from '@/api/client'
import type { CompletionCatalog, DatabaseInfo, ObjectSummary, SchemaChanges, TableSummary } from '@/api/types'
import { useConnectionsStore } from './connections'
import { useUiStore } from './ui'

export interface SchemaObjects {
  tables: TableSummary[]
  views: ObjectSummary[]
  sequences: ObjectSummary[]
  loaded: boolean
  loading: boolean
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
  const schemasMap = ref<Record<string, string[]>>({}) // key: `${connId}::${db}`
  const objectsMap = ref<Record<string, SchemaObjects>>({}) // key: `${connId}::${db}::${schema}`
  const catalogMap = ref<Record<string, CompletionCatalog>>({}) // key: `${connId}::${db}::${schema}`

  // Non-reactive in-flight Promise maps and monotonicity guards
  const inflightDatabases = new Map<string, Promise<DatabaseInfo[] | null>>()
  const inflightSchemas = new Map<string, Promise<string[] | null>>()
  const inflightObjects = new Map<string, Promise<SchemaObjects | null>>()
  const inflightCatalog = new Map<string, Promise<CompletionCatalog | null>>()

  const connEpochs = new Map<string, number>()
  const reqSeqs = new Map<string, number>()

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
    run: (checkCurrent: () => boolean) => Promise<T>
  }): Promise<T> {
    if (!opts.force && opts.inflight.has(opts.key)) {
      return opts.inflight.get(opts.key)!
    }

    const epoch = getEpoch(opts.connId)
    const seqKey = `${opts.seqPrefix}::${opts.key}`
    const seq = nextSeq(seqKey)
    const checkCurrent = () => isCurrent(opts.connId, epoch, seqKey, seq)

    let promise!: Promise<T>
    promise = opts.run(checkCurrent).finally(() => {
      if (opts.inflight.get(opts.key) === promise) {
        opts.inflight.delete(opts.key)
      }
    })

    opts.inflight.set(opts.key, promise)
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
    const parts = [`连接 ${conn?.name || connId}`]
    if (caps?.hasDatabases === false) {
      if (conn?.params.filePath) parts.push(`文件 ${conn.params.filePath}`)
    } else if (db) {
      parts.push(`库 ${db}`)
    }
    if (caps?.hasSchemas && schema) parts.push(`Schema ${schema}`)
    return parts.join(' · ')
  }

  /** The schema list load of one database still in flight, if any. */
  function pendingSchemas(connId: string, db: string): Promise<string[] | null> | undefined {
    return inflightSchemas.get(dbKey(connId, db))
  }

  async function loadSchemas(connId: string, db: string, force = false): Promise<string[] | null> {
    const key = dbKey(connId, db)
    if (!force && schemasMap.value[key]) {
      return schemasMap.value[key]
    }
    return runDeduped({
      connId,
      key,
      seqPrefix: 'sch',
      force,
      inflight: inflightSchemas,
      run: async (checkCurrent) => {
        const list = await api.listSchemas(connId, db)
        if (!checkCurrent()) return null
        schemasMap.value[key] = list
        return list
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
        }
        try {
          const [tables, views, sequences] = await Promise.all([
            api.listTables(connId, effectiveDb, schema),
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
          }
          objectsMap.value[key] = result
          return result
        } catch (err) {
          if (!checkCurrent()) return null
          objectsMap.value[key] = {
            tables: [],
            views: [],
            sequences: [],
            loaded: false,
            loading: false,
          }
          // The one notice for a real failure of this shared tree, whoever started the load.
          const e = parseAppError(err)
          uiStore.notify('error', '加载对象列表失败', `${describeScope(connId, effectiveDb, schema)}：${e.message}`)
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
    delete schemasMap.value[dKey]
    inflightSchemas.delete(dKey)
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
  }

  /**
   * Invalidates object and completion caches for all OTHER schemas within the same database
   * (e.g. after PostgreSQL DROP ... CASCADE may have removed dependent views in sibling schemas).
   */
  function invalidateDatabaseOtherSchemas(connId: string, db: string, excludeSchema: string) {
    if (!connId) return
    const matchesOtherSchema = (k: string): boolean => {
      const parsed = parseObjKey(k)
      if (!parsed || parsed[0] !== connId) return false
      if (db && parsed[1] !== db) return false
      return parsed[2] !== excludeSchema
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
      for (const db of changes.changedSchemas ?? []) {
        if (!db || droppedSet.has(db)) continue
        const dKey = dbKey(connId, db)
        // Same rule as refreshSchemaAfterDDL: a first load still in flight predates the DDL too.
        if (schemasMap.value[dKey] !== undefined || inflightSchemas.has(dKey)) {
          tasks.push(loadSchemas(connId, db, true).catch(() => {}))
        }
      }
    }

    for (const scope of changes.changedObjects ?? []) {
      const effectiveDb = resolveEffectiveDatabase(connId, scope.database)
      if (effectiveDb && droppedSet.has(effectiveDb)) continue
      const effectiveSchema = active.capabilities.hasSchemas ? (scope.schema ?? '') : ''
      tasks.push(refreshSchemaAfterDDL(connId, effectiveDb, effectiveSchema))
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
    for (const k of Object.keys(objectsMap.value)) {
      if (matchesConnObj(k)) delete objectsMap.value[k]
    }
    for (const k of Object.keys(catalogMap.value)) {
      if (matchesConnObj(k)) delete catalogMap.value[k]
    }
    for (const k of inflightSchemas.keys()) {
      if (matchesConnDb(k)) inflightSchemas.delete(k)
    }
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
    objectsMap,
    catalogMap,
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
    loadSchemas,
    loadObjects,
    loadCompletionCatalog,
    evictDatabaseCache,
    invalidateDatabaseOtherSchemas,
    refreshSchemaAfterDDL,
    applySchemaChanges,
    clearConnectionCache,
  }
})
