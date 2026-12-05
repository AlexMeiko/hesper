package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/sqlsplit"
)

const (
	defaultMetaPoolConcurrency = 3
	defaultMetaPoolMaxIdle     = 1
	defaultMetaPoolIdleTTL     = 30 * time.Second
)

// ConfigResolver resolves decrypted ResolvedConfig for a given connectionID (and optional override database).
type ConfigResolver func(ctx context.Context, connID string, overrideDB string) (driver.ResolvedConfig, error)

// Manager owns both tracks of external database connections:
//   - Track A: Metadata & bypass-control pools per (connID, dbName)
//   - Track B: Dedicated physical TabSessions per open query tab
type Manager struct {
	registry *driver.Registry
	resolve  ConfigResolver

	epochSeq      atomic.Int64
	contextVerSeq atomic.Int64
	opSeq         atomic.Uint64

	mu                   sync.Mutex
	metaMaxIdle          int
	metaIdleTTL          time.Duration
	metaPools            map[string]*metaPool   // key: connID + "\x00" + db
	tabs                 map[string]*TabSession // key: tabID
	invalidatedTunnelGen map[string]uint64      // highest invalidated SSH tunnel generation per connID
	connLifecycle        map[string]uint64      // monotonically increasing lifecycle epoch per connID
	inFlightOps          map[string]*managedOp  // active short-lived managed operations (incl. dialing)
	onStateChanged       func(dto.SessionStateEvent)
}

func NewManager(registry *driver.Registry, resolve ConfigResolver) *Manager {
	return &Manager{
		registry:             registry,
		resolve:              resolve,
		metaMaxIdle:          defaultMetaPoolMaxIdle,
		metaIdleTTL:          defaultMetaPoolIdleTTL,
		metaPools:            make(map[string]*metaPool),
		tabs:                 make(map[string]*TabSession),
		invalidatedTunnelGen: make(map[string]uint64),
		connLifecycle:        make(map[string]uint64),
		inFlightOps:          make(map[string]*managedOp),
	}
}

// SetMetaPoolPolicy adjusts Track A idle connection retention (mainly for tests).
func (m *Manager) SetMetaPoolPolicy(maxIdle int, idleTTL time.Duration) {
	if maxIdle < 0 {
		maxIdle = 0
	}
	if idleTTL < 0 {
		idleTTL = 0
	}
	m.mu.Lock()
	m.metaMaxIdle = maxIdle
	m.metaIdleTTL = idleTTL
	m.mu.Unlock()
}

// SetOnStateChanged registers a callback invoked outside session locks whenever a tab's
// authoritative SessionState changes asynchronously (e.g. tunnel disconnect).
func (m *Manager) SetOnStateChanged(fn func(dto.SessionStateEvent)) {
	m.mu.Lock()
	m.onStateChanged = fn
	m.mu.Unlock()
}

func (m *Manager) nextSessionEpoch() int64 {
	return m.epochSeq.Add(1)
}

func (m *Manager) nextContextVersion() int64 {
	return m.contextVerSeq.Add(1)
}

func (m *Manager) emitStateChanged(evt dto.SessionStateEvent) {
	m.mu.Lock()
	fn := m.onStateChanged
	m.mu.Unlock()
	if fn != nil {
		fn(evt)
	}
}

func (m *Manager) isTunnelGenLost(connID string, gen uint64) bool {
	if gen == 0 {
		return false
	}
	m.mu.Lock()
	lost := m.invalidatedTunnelGen[connID]
	m.mu.Unlock()
	return gen <= lost
}

// OpenTransient opens a one-shot physical connection (used for TestConnection).
func (m *Manager) OpenTransient(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	opener, ok := m.registry.Get(cfg.Engine)
	if !ok {
		return nil, dto.NewAppError(dto.ErrUnsupported, fmt.Sprintf("暂不支持的数据库类型: %s", cfg.Engine), "")
	}
	return opener.Open(ctx, cfg)
}

// WithMetaConn borrows a connection from Track A (metadata & control pool) for (connID, db).
// Never executes user transactions, so slow queries on Track B never block tree browsing or KILL QUERY.
func (m *Manager) WithMetaConn(ctx context.Context, connID, db string, fn func(conn driver.Conn) error) error {
	pool, err := m.getOrCreateMetaPool(ctx, connID, db)
	if err != nil {
		return err
	}
	conn, gen, cfgVer, err := pool.acquire(ctx)
	if err != nil {
		return err
	}
	broken := false
	err = fn(conn)
	if err != nil {
		var ae *dto.AppError
		if errors.As(err, &ae) && ae.Code == dto.ErrSessionLost {
			broken = true
		} else if pingErr := conn.Ping(ctx); pingErr != nil {
			broken = true
		}
	}
	pool.release(conn, gen, cfgVer, broken)
	return err
}

// WithMetaConnPinned borrows a connection from Track A pinned strictly to expectedLifecycle
// and (when > 0) expectedConfigVer. If the connection's lifecycle epoch has advanced before,
// during, or after execution, or if pooled/resolved configVersion mismatches expectedConfigVer,
// it refuses to create/borrow a newer-lifecycle pool or mix configs and returns ErrPlanInvalidated.
func (m *Manager) WithMetaConnPinned(
	ctx context.Context,
	connID, db string,
	expectedLifecycle, expectedConfigVer uint64,
	fn func(conn driver.Conn) error,
) error {
	pool, err := m.getOrCreateMetaPoolPinned(connID, db, expectedLifecycle)
	if err != nil {
		return err
	}
	conn, gen, cfgVer, err := pool.acquirePinned(ctx, expectedConfigVer)
	if err != nil {
		return err
	}
	err = fn(conn)
	broken := false
	lifecycleMismatch := m.CurrentLifecycleEpoch(connID) != expectedLifecycle
	if lifecycleMismatch {
		broken = true
	} else if err != nil {
		var ae *dto.AppError
		if errors.As(err, &ae) && ae.Code == dto.ErrSessionLost {
			broken = true
		} else if pingErr := conn.Ping(ctx); pingErr != nil {
			broken = true
		}
	}
	pool.release(conn, gen, cfgVer, broken)
	if lifecycleMismatch {
		return dto.NewAppError(dto.ErrPlanInvalidated, "连接配置已变更或会话已重置，当前操作已失效", "")
	}
	return err
}

// TryWithIdleMetaConn borrows an already-idle open connection from Track A's metaPool
// for (connID, db) pinned to expectedLifecycle without resolving config, reading secrets,
// dialing SSH, or opening any new DB connection. Returns (false, nil) immediately when
// lifecycle has advanced or no current idle connection exists.
// If fn returns an error, the borrowed connection is closed/discarded without dialing a replacement.
func (m *Manager) TryWithIdleMetaConn(ctx context.Context, connID, db string, expectedLifecycle uint64, fn func(conn driver.Conn) error) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	key := connID + "\x00" + db
	m.mu.Lock()
	lifecycle := m.connLifecycle[connID]
	if lifecycle != expectedLifecycle {
		m.mu.Unlock()
		return false, nil
	}
	p := m.metaPools[key]
	if p != nil && p.lifecycle != lifecycle {
		p = nil
	}
	var defPool *metaPool
	if p == nil && db != "" {
		if dp := m.metaPools[connID+"\x00"]; dp != nil && dp.lifecycle == lifecycle {
			defPool = dp
		}
	}
	m.mu.Unlock()

	if p == nil && defPool != nil && defPool.matchesDatabase(db) {
		p = defPool
	}
	if p == nil {
		return false, nil
	}
	conn, gen, cfgVer, borrowed := p.tryAcquireIdle(ctx)
	if !borrowed {
		return false, nil
	}
	err := fn(conn)
	p.release(conn, gen, cfgVer, err != nil)
	return true, err
}

// AcquireBypassControlConn borrows an independent connection for sending server-side cancel commands (e.g. MySQL KILL QUERY).
// Uses metaPool's dedicated ctrlSem permit so saturated metadata traffic (p.sem) can never starve bypass cancellation.
func (m *Manager) AcquireBypassControlConn(ctx context.Context, connID, db string) (driver.Conn, func(broken bool), error) {
	pool, err := m.getOrCreateMetaPool(ctx, connID, db)
	if err != nil {
		return nil, nil, err
	}
	conn, gen, cfgVer, err := pool.acquireControl(ctx)
	if err != nil {
		return nil, nil, err
	}
	var once sync.Once
	return conn, func(broken bool) {
		once.Do(func() {
			pool.releaseControl(conn, gen, cfgVer, broken)
		})
	}, nil
}

// GetOrCreateTabSession returns the dedicated Track B session for tabID, opening a physical connection if needed.
func (m *Manager) GetOrCreateTabSession(ctx context.Context, tabID, connID, db, schema string) (*TabSession, error) {
	m.mu.Lock()
	ts, exists := m.tabs[tabID]
	if exists {
		ownerConnID := ts.connID
		m.mu.Unlock()
		if connID != "" && ownerConnID != connID {
			return nil, dto.NewAppError(
				dto.ErrInvalidArgument,
				"标签页会话归属连接不匹配，已拒绝执行",
				fmt.Sprintf("tab %s belongs to connection %s, got %s", tabID, ownerConnID, connID),
			)
		}
		if err := ts.EnsureConnected(ctx, db, schema); err != nil {
			return nil, err
		}
		return ts, nil
	}
	ts = &TabSession{
		mgr:            m,
		tabID:          tabID,
		connID:         connID,
		currentDB:      db,
		currentDBKnown: false,
		currentSchema:  schema,
		state:          dto.SessionLost,
		sessionEpoch:   m.nextSessionEpoch(),
	}
	m.tabs[tabID] = ts
	m.mu.Unlock()

	if err := ts.connectFresh(ctx, db, schema); err != nil {
		m.mu.Lock()
		if m.tabs[tabID] == ts {
			delete(m.tabs, tabID)
		}
		m.mu.Unlock()
		return nil, err
	}
	return ts, nil
}

// GetTabSession returns an existing TabSession without creating one.
func (m *Manager) GetTabSession(tabID string) (*TabSession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ts, ok := m.tabs[tabID]
	return ts, ok
}

// CloseTab closes the dedicated physical connection owned by tabID and removes it from tracking.
func (m *Manager) CloseTab(tabID string) error {
	m.mu.Lock()
	ts, ok := m.tabs[tabID]
	if ok {
		delete(m.tabs, tabID)
	}
	m.mu.Unlock()
	if !ok {
		return nil
	}
	return ts.Close()
}

// MarkConnectionLost handles an unexpected transport / SSH tunnel disconnect for (connID, lostGen).
// Unlike CloseConnection, every Track B TabSession is KEPT in m.tabs so the UI reflects SessionLost
// (or SessionCommitUnknown if a commit/write was in flight without response) and waits for explicit Reconnect.
func (m *Manager) MarkConnectionLost(connID string, lostGen uint64) {
	m.mu.Lock()
	if lostGen > m.invalidatedTunnelGen[connID] {
		m.invalidatedTunnelGen[connID] = lostGen
	}
	var pools []*metaPool
	for k, p := range m.metaPools {
		if p.connID == connID {
			pools = append(pools, p)
			if lostGen == 0 {
				delete(m.metaPools, k)
			}
		}
	}
	var tabs []*TabSession
	for _, ts := range m.tabs {
		if ts.connID == connID {
			tabs = append(tabs, ts)
		}
	}
	opHandles := m.detachOpsForTunnelLocked(connID, lostGen)
	m.mu.Unlock()

	abortOpHandles(opHandles)

	for _, p := range pools {
		if lostGen == 0 {
			p.closeAll()
		} else {
			p.evictGeneration(lostGen)
		}
	}

	for _, ts := range tabs {
		ts.markLostByTunnel(lostGen)
	}
}

// AdvanceConnectionLifecycle atomically increments the lifecycle epoch for connID and returns
// the new epoch. Callers updating persisted connection config (e.g. SaveConnection while holding
// cfgMu) invoke this BEFORE releasing their config lock so every in-flight or subsequent batch
// dispatch immediately observes the epoch bump with zero visibility gap.
func (m *Manager) AdvanceConnectionLifecycle(connID string) uint64 {
	m.mu.Lock()
	m.connLifecycle[connID]++
	next := m.connLifecycle[connID]
	m.mu.Unlock()
	return next
}

// TeardownConnectionForLifecycle closes Track A metadata pools, active short-lived operations,
// and Track B connections/dials belonging to connID that predate minLifecycle, while preserving
// any fresh Track B reconnect or operation already started at lifecycle >= minLifecycle.
func (m *Manager) TeardownConnectionForLifecycle(connID string, minLifecycle uint64) {
	m.mu.Lock()
	var pools []*metaPool
	for k, p := range m.metaPools {
		if p.connID == connID && (minLifecycle == 0 || p.lifecycle < minLifecycle) {
			pools = append(pools, p)
			delete(m.metaPools, k)
		}
	}
	var tabs []*TabSession
	for _, ts := range m.tabs {
		if ts.connID == connID {
			tabs = append(tabs, ts)
		}
	}
	opHandles := m.detachOpsForConnectionBeforeLocked(connID, minLifecycle)
	m.mu.Unlock()

	abortOpHandles(opHandles)

	for _, p := range pools {
		p.closeAll()
	}
	for _, ts := range tabs {
		ts.markLostByConfigChange(minLifecycle)
	}
}

// InvalidateConnectionForConfigChange advances connLifecycle and tears down stale pools,
// operations, and Track B sessions for connID while KEEPING Track B TabSessions in m.tabs
// in SessionLost (preserving SessionCommitUnknown if a write/commit was in flight) with a newly
// bumped positive SessionEpoch and emitting SessionStateEvent for each affected tab.
func (m *Manager) InvalidateConnectionForConfigChange(connID string) {
	life := m.AdvanceConnectionLifecycle(connID)
	m.TeardownConnectionForLifecycle(connID, life)
}

// CloseConnection closes every Track A metadata pool, Track B tab session, and active short-lived
// managed operation belonging to connID, while incrementing connLifecycle so older plans invalidate naturally.
func (m *Manager) CloseConnection(connID string) {
	m.mu.Lock()
	m.connLifecycle[connID]++
	var pools []*metaPool
	for k, p := range m.metaPools {
		if p.connID == connID {
			pools = append(pools, p)
			delete(m.metaPools, k)
		}
	}
	var tabs []*TabSession
	for id, ts := range m.tabs {
		if ts.connID == connID {
			tabs = append(tabs, ts)
			delete(m.tabs, id)
		}
	}
	opHandles := m.detachOpsForConnectionLocked(connID)
	m.mu.Unlock()

	abortOpHandles(opHandles)

	for _, ts := range tabs {
		_ = ts.Close()
	}
	for _, p := range pools {
		p.closeAll()
	}
}

// CloseAll closes all connections across all pools, tabs, and managed operations (called on app shutdown).
func (m *Manager) CloseAll() {
	m.mu.Lock()
	seenConnIDs := make(map[string]struct{}, len(m.connLifecycle)+len(m.metaPools)+len(m.tabs)+len(m.inFlightOps))
	for cid := range m.connLifecycle {
		seenConnIDs[cid] = struct{}{}
	}
	pools := make([]*metaPool, 0, len(m.metaPools))
	for k, p := range m.metaPools {
		seenConnIDs[p.connID] = struct{}{}
		pools = append(pools, p)
		delete(m.metaPools, k)
	}
	tabs := make([]*TabSession, 0, len(m.tabs))
	for id, ts := range m.tabs {
		seenConnIDs[ts.connID] = struct{}{}
		tabs = append(tabs, ts)
		delete(m.tabs, id)
	}
	opHandles := make([]abortedOpHandle, 0, len(m.inFlightOps))
	for id, op := range m.inFlightOps {
		seenConnIDs[op.connID] = struct{}{}
		op.aborted = true
		op.abortedByLifecycle = true
		opHandles = append(opHandles, abortedOpHandle{cancel: op.cancel})
		delete(m.inFlightOps, id)
	}
	for cid := range seenConnIDs {
		m.connLifecycle[cid]++
	}
	m.mu.Unlock()

	abortOpHandles(opHandles)

	for _, ts := range tabs {
		_ = ts.Close()
	}
	for _, p := range pools {
		p.closeAll()
	}
}

// ActiveTabCount returns how many dedicated query tab sessions are currently open.
func (m *Manager) ActiveTabCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.tabs)
}

// CloseDatabaseMetaPool closes and removes all Track A metadata pools for connID that target targetDB
// (including the default-DB pool if its resolved database equals targetDB).
func (m *Manager) CloseDatabaseMetaPool(connID, targetDB string) int {
	if connID == "" || targetDB == "" {
		return 0
	}
	type poolEntry struct {
		key  string
		pool *metaPool
	}
	m.mu.Lock()
	candidates := make([]poolEntry, 0, len(m.metaPools))
	for k, p := range m.metaPools {
		if p.connID == connID {
			candidates = append(candidates, poolEntry{key: k, pool: p})
		}
	}
	m.mu.Unlock()

	var matched []poolEntry
	for _, entry := range candidates {
		if entry.pool.matchesDatabase(targetDB) {
			matched = append(matched, entry)
		}
	}
	if len(matched) == 0 {
		return 0
	}

	var toClose []*metaPool
	m.mu.Lock()
	for _, entry := range matched {
		if m.metaPools[entry.key] == entry.pool {
			delete(m.metaPools, entry.key)
			toClose = append(toClose, entry.pool)
		}
	}
	m.mu.Unlock()

	for _, p := range toClose {
		p.closeAll()
	}
	return len(toClose)
}

func matchDBName(engine dto.EngineType, a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if engine == dto.EnginePostgres {
		return a == b
	}
	return strings.EqualFold(a, b)
}

func (m *Manager) getOrCreateMetaPool(_ context.Context, connID, db string) (*metaPool, error) {
	key := connID + "\x00" + db
	m.mu.Lock()
	lifecycle := m.connLifecycle[connID]
	var stale *metaPool
	if p, ok := m.metaPools[key]; ok {
		if p.lifecycle == lifecycle {
			m.mu.Unlock()
			return p, nil
		}
		stale = p
		delete(m.metaPools, key)
	}
	maxIdle := m.metaMaxIdle
	if maxIdle < 0 {
		maxIdle = 0
	}
	p := &metaPool{
		mgr:       m,
		connID:    connID,
		db:        db,
		lifecycle: lifecycle,
		sem:       make(chan struct{}, defaultMetaPoolConcurrency),
		ctrlSem:   make(chan struct{}, defaultMetaPoolConcurrency),
		maxIdle:   maxIdle,
		idleTTL:   m.metaIdleTTL,
		idle:      make([]pooledMetaConn, 0, maxIdle),
		inUse:     make(map[driver.Conn]inUseMetaConn),
	}
	m.metaPools[key] = p
	m.mu.Unlock()
	if stale != nil {
		stale.closeAll()
	}
	return p, nil
}

func (m *Manager) getOrCreateMetaPoolPinned(connID, db string, expectedLifecycle uint64) (*metaPool, error) {
	key := connID + "\x00" + db
	m.mu.Lock()
	lifecycle := m.connLifecycle[connID]
	if lifecycle != expectedLifecycle {
		m.mu.Unlock()
		return nil, dto.NewAppError(dto.ErrPlanInvalidated, "连接配置已变更或会话已重置，当前操作已失效", "")
	}
	var stale *metaPool
	if p, ok := m.metaPools[key]; ok {
		if p.lifecycle == lifecycle {
			m.mu.Unlock()
			return p, nil
		}
		stale = p
		delete(m.metaPools, key)
	}
	maxIdle := m.metaMaxIdle
	if maxIdle < 0 {
		maxIdle = 0
	}
	p := &metaPool{
		mgr:       m,
		connID:    connID,
		db:        db,
		lifecycle: lifecycle,
		sem:       make(chan struct{}, defaultMetaPoolConcurrency),
		ctrlSem:   make(chan struct{}, defaultMetaPoolConcurrency),
		maxIdle:   maxIdle,
		idleTTL:   m.metaIdleTTL,
		idle:      make([]pooledMetaConn, 0, maxIdle),
		inUse:     make(map[driver.Conn]inUseMetaConn),
	}
	m.metaPools[key] = p
	m.mu.Unlock()
	if stale != nil {
		stale.closeAll()
	}
	return p, nil
}

// --- Track A: Small Metadata / Control Pool ---

type pooledMetaConn struct {
	conn       driver.Conn
	tunnelGen  uint64
	configVer  uint64
	returnedAt time.Time
}

type inUseMetaConn struct {
	tunnelGen uint64
	configVer uint64
}

type metaPool struct {
	mgr       *Manager
	connID    string
	db        string
	lifecycle uint64
	sem       chan struct{}
	ctrlSem   chan struct{}
	maxIdle   int
	idleTTL   time.Duration

	mu        sync.Mutex
	engine    dto.EngineType
	actualDB  string
	idle      []pooledMetaConn
	inUse     map[driver.Conn]inUseMetaConn
	reapTimer *time.Timer
	closed    bool
}

func (p *metaPool) matchesDatabase(targetDB string) bool {
	p.mu.Lock()
	eng := p.engine
	actual := p.actualDB
	p.mu.Unlock()

	if p.db != "" && matchDBName(eng, p.db, targetDB) {
		return true
	}
	if actual != "" && matchDBName(eng, actual, targetDB) {
		return true
	}
	return false
}

func (p *metaPool) tryAcquireIdle(ctx context.Context) (driver.Conn, uint64, uint64, bool) {
	if !p.lifecycleCurrent() {
		return nil, 0, 0, false
	}
	select {
	case p.sem <- struct{}{}:
	default:
		return nil, 0, 0, false
	}
	if !p.lifecycleCurrent() {
		<-p.sem
		return nil, 0, 0, false
	}

	p.mu.Lock()
	if p.closed || !p.lifecycleCurrent() {
		p.mu.Unlock()
		<-p.sem
		return nil, 0, 0, false
	}
	for len(p.idle) > 0 {
		pc := p.idle[len(p.idle)-1]
		p.idle = p.idle[:len(p.idle)-1]
		expired := p.idleTTL > 0 && !pc.returnedAt.IsZero() && time.Since(pc.returnedAt) >= p.idleTTL
		if expired || p.mgr.isTunnelGenLost(p.connID, pc.tunnelGen) {
			p.mu.Unlock()
			_ = pc.conn.Close()
			p.mu.Lock()
			if p.closed || !p.lifecycleCurrent() {
				p.mu.Unlock()
				<-p.sem
				return nil, 0, 0, false
			}
			continue
		}
		// Track the borrowed connection in p.inUse before releasing p.mu and calling Ping(ctx)
		// so closeAll() or evictGeneration() can immediately interrupt a stalled Ping socket.
		p.inUse[pc.conn] = inUseMetaConn{tunnelGen: pc.tunnelGen, configVer: pc.configVer}
		p.mu.Unlock()

		if err := pc.conn.Ping(ctx); err == nil {
			p.mu.Lock()
			if p.closed || !p.lifecycleCurrent() || p.mgr.isTunnelGenLost(p.connID, pc.tunnelGen) {
				delete(p.inUse, pc.conn)
				p.mu.Unlock()
				_ = pc.conn.Close()
				<-p.sem
				return nil, 0, 0, false
			}
			p.mu.Unlock()
			return pc.conn, pc.tunnelGen, pc.configVer, true
		}

		p.mu.Lock()
		delete(p.inUse, pc.conn)
		p.mu.Unlock()
		_ = pc.conn.Close()

		p.mu.Lock()
		if p.closed || !p.lifecycleCurrent() {
			p.mu.Unlock()
			<-p.sem
			return nil, 0, 0, false
		}
	}
	p.mu.Unlock()
	<-p.sem
	return nil, 0, 0, false
}

func (p *metaPool) acquire(ctx context.Context) (driver.Conn, uint64, uint64, error) {
	return p.acquireInternal(ctx, p.sem, false, 0)
}

func (p *metaPool) acquirePinned(ctx context.Context, expectedConfigVer uint64) (driver.Conn, uint64, uint64, error) {
	return p.acquireInternal(ctx, p.sem, true, expectedConfigVer)
}

func (p *metaPool) acquireControl(ctx context.Context) (driver.Conn, uint64, uint64, error) {
	return p.acquireInternal(ctx, p.ctrlSem, false, 0)
}

func (p *metaPool) acquireInternal(ctx context.Context, sem chan struct{}, pinned bool, expectedConfigVer uint64) (driver.Conn, uint64, uint64, error) {
	staleErr := func(msg string) error {
		if pinned {
			return dto.NewAppError(dto.ErrPlanInvalidated, msg, "")
		}
		return dto.NewAppError(dto.ErrSessionLost, msg, "")
	}

	if !p.lifecycleCurrent() {
		return nil, 0, 0, staleErr("连接配置已更新，元数据连接池已失效")
	}
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return nil, 0, 0, ctx.Err()
	}
	if !p.lifecycleCurrent() {
		<-sem
		return nil, 0, 0, staleErr("连接配置已更新，元数据连接池已失效")
	}

	p.mu.Lock()
	if p.closed || !p.lifecycleCurrent() {
		p.mu.Unlock()
		<-sem
		return nil, 0, 0, staleErr("连接配置已更新，元数据连接池已失效")
	}
	for len(p.idle) > 0 {
		pc := p.idle[len(p.idle)-1]
		if expectedConfigVer > 0 && pc.configVer != expectedConfigVer {
			if pc.configVer > expectedConfigVer {
				// Leave newer-config idle connection intact for callers on the newer config.
				p.mu.Unlock()
				<-sem
				return nil, 0, 0, dto.NewAppError(dto.ErrPlanInvalidated, "连接配置已变更，元数据连接池版本不匹配", "")
			}
			// Evict older/untagged idle connection before resolving fresh config.
			p.idle = p.idle[:len(p.idle)-1]
			p.mu.Unlock()
			_ = pc.conn.Close()
			p.mu.Lock()
			if p.closed || !p.lifecycleCurrent() {
				p.mu.Unlock()
				<-sem
				return nil, 0, 0, staleErr("连接配置已更新，元数据连接池已失效")
			}
			continue
		}
		p.idle = p.idle[:len(p.idle)-1]
		expired := p.idleTTL > 0 && !pc.returnedAt.IsZero() && time.Since(pc.returnedAt) >= p.idleTTL
		if expired || p.mgr.isTunnelGenLost(p.connID, pc.tunnelGen) {
			p.mu.Unlock()
			_ = pc.conn.Close()
			p.mu.Lock()
			if p.closed || !p.lifecycleCurrent() {
				p.mu.Unlock()
				<-sem
				return nil, 0, 0, staleErr("连接配置已更新，元数据连接池已失效")
			}
			continue
		}

		p.inUse[pc.conn] = inUseMetaConn{tunnelGen: pc.tunnelGen, configVer: pc.configVer}
		p.mu.Unlock()

		if err := pc.conn.Ping(ctx); err == nil {
			// Re-verify pool & tunnel generation state before handing out to caller.
			p.mu.Lock()
			if p.closed || !p.lifecycleCurrent() || p.mgr.isTunnelGenLost(p.connID, pc.tunnelGen) {
				delete(p.inUse, pc.conn)
				p.mu.Unlock()
				_ = pc.conn.Close()
				<-sem
				return nil, 0, 0, staleErr("连接或隧道已失效")
			}
			p.mu.Unlock()
			return pc.conn, pc.tunnelGen, pc.configVer, nil
		}
		p.mu.Lock()
		delete(p.inUse, pc.conn)
		p.mu.Unlock()
		_ = pc.conn.Close()
		p.mu.Lock()
		if p.closed || !p.lifecycleCurrent() {
			p.mu.Unlock()
			<-sem
			return nil, 0, 0, staleErr("连接配置已更新，元数据连接池已失效")
		}
	}
	p.mu.Unlock()

	cfg, err := p.mgr.resolve(ctx, p.connID, p.db)
	if err != nil {
		<-sem
		return nil, 0, 0, err
	}
	if expectedConfigVer > 0 && cfg.ConfigVersion != expectedConfigVer {
		<-sem
		return nil, 0, 0, dto.NewAppError(dto.ErrPlanInvalidated, "连接配置已变更，元数据请求已失效", "")
	}
	if !p.lifecycleCurrent() {
		<-sem
		return nil, 0, 0, staleErr("连接配置已更新，元数据连接池已失效")
	}
	c, err := p.mgr.OpenTransient(ctx, cfg)
	if err != nil {
		<-sem
		return nil, 0, 0, err
	}

	resolvedDB := cfg.Database
	if resolvedDB == "" && cfg.Engine == dto.EnginePostgres {
		resolvedDB = "postgres"
	}

	// Re-verify pool & tunnel generation state after OpenTransient before handing out.
	p.mu.Lock()
	if p.closed || !p.lifecycleCurrent() || p.mgr.isTunnelGenLost(p.connID, cfg.TunnelGen) {
		p.mu.Unlock()
		_ = c.Close()
		<-sem
		return nil, 0, 0, staleErr("连接建立期间连接配置或隧道已失效")
	}
	p.engine = cfg.Engine
	if resolvedDB != "" {
		p.actualDB = resolvedDB
	}
	p.inUse[c] = inUseMetaConn{tunnelGen: cfg.TunnelGen, configVer: cfg.ConfigVersion}
	p.mu.Unlock()
	return c, cfg.TunnelGen, cfg.ConfigVersion, nil
}

func (p *metaPool) lifecycleCurrent() bool {
	return p.lifecycle == p.mgr.CurrentLifecycleEpoch(p.connID)
}

func (p *metaPool) release(c driver.Conn, gen, configVer uint64, broken bool) {
	p.releaseToSem(p.sem, c, gen, configVer, broken)
}

func (p *metaPool) releaseControl(c driver.Conn, gen, configVer uint64, broken bool) {
	p.releaseToSem(p.ctrlSem, c, gen, configVer, broken)
}

func (p *metaPool) releaseToSem(sem chan struct{}, c driver.Conn, gen, configVer uint64, broken bool) {
	defer func() { <-sem }()
	if c == nil {
		return
	}
	p.mu.Lock()
	delete(p.inUse, c)
	if p.closed || broken || !p.lifecycleCurrent() || p.mgr.isTunnelGenLost(p.connID, gen) || len(p.idle) >= p.maxIdle {
		p.mu.Unlock()
		_ = c.Close()
		return
	}
	p.idle = append(p.idle, pooledMetaConn{conn: c, tunnelGen: gen, configVer: configVer, returnedAt: time.Now()})
	p.scheduleReapLocked()
	p.mu.Unlock()
}

// scheduleReapLocked arms an idle-eviction timer for the oldest idle connection. Caller holds p.mu.
func (p *metaPool) scheduleReapLocked() {
	if p.closed || p.idleTTL <= 0 || len(p.idle) == 0 {
		return
	}
	oldest := p.idle[0].returnedAt
	for _, pc := range p.idle[1:] {
		if pc.returnedAt.Before(oldest) {
			oldest = pc.returnedAt
		}
	}
	wait := p.idleTTL - time.Since(oldest)
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	if p.reapTimer != nil {
		p.reapTimer.Stop()
	}
	p.reapTimer = time.AfterFunc(wait, p.reapIdle)
}

func (p *metaPool) reapIdle() {
	p.mu.Lock()
	if p.closed || p.idleTTL <= 0 || len(p.idle) == 0 {
		p.reapTimer = nil
		p.mu.Unlock()
		return
	}
	now := time.Now()
	var toClose []driver.Conn
	kept := p.idle[:0]
	for _, pc := range p.idle {
		if now.Sub(pc.returnedAt) >= p.idleTTL {
			toClose = append(toClose, pc.conn)
		} else {
			kept = append(kept, pc)
		}
	}
	p.idle = kept
	p.reapTimer = nil
	if len(p.idle) > 0 {
		p.scheduleReapLocked()
	}
	p.mu.Unlock()

	for _, c := range toClose {
		_ = c.Close()
	}
}

func (p *metaPool) evictGeneration(lostGen uint64) {
	p.mu.Lock()
	var toClose []driver.Conn
	kept := p.idle[:0]
	for _, pc := range p.idle {
		if pc.tunnelGen > 0 && pc.tunnelGen <= lostGen {
			toClose = append(toClose, pc.conn)
		} else {
			kept = append(kept, pc)
		}
	}
	p.idle = kept
	for c, meta := range p.inUse {
		if meta.tunnelGen > 0 && meta.tunnelGen <= lostGen {
			toClose = append(toClose, c)
			delete(p.inUse, c)
		}
	}
	p.mu.Unlock()

	for _, c := range toClose {
		_ = c.Close()
	}
}

func (p *metaPool) closeAll() {
	p.mu.Lock()
	p.closed = true
	if p.reapTimer != nil {
		p.reapTimer.Stop()
		p.reapTimer = nil
	}
	toClose := make([]driver.Conn, 0, len(p.idle)+len(p.inUse))
	for _, pc := range p.idle {
		toClose = append(toClose, pc.conn)
	}
	p.idle = nil
	for c := range p.inUse {
		toClose = append(toClose, c)
		delete(p.inUse, c)
	}
	p.mu.Unlock()

	for _, c := range toClose {
		_ = c.Close()
	}
}

// --- Track B: Dedicated Tab Session with Cancel Fence & Authoritative SessionState ---

type txDDLFrame struct {
	isSavepoint bool   // false for the root transaction frame; true for any savepoint (including SQLite empty-name '')
	savepoint   string // savepoint name (meaningful only when isSavepoint == true)
	ddls        []sqlsplit.DDLAction
}

type TabSession struct {
	mgr    *Manager
	tabID  string
	connID string

	// opMu serializes high-level tab operations (SwitchDatabase, SwitchSchema, Reconnect, and multi-statement
	// ExecuteSQL batches) so context changes and SQL execution never interleave on the same tab.
	// Lock order: opMu -> execMu -> stateMu. CancelExecution never acquires opMu or execMu.
	opMu sync.Mutex

	// execMu strictly serializes SQL executions on this tab's single physical connection.
	// Held across the entire statement execution, stream drain/close, AND in-flight cancel fence wait!
	execMu sync.Mutex

	// stateMu guards live state inspected concurrently by CancelExecution / Info / ForceAbort / MarkConnectionLost.
	stateMu              sync.Mutex
	conn                 driver.Conn
	connGen              int64
	tunnelGen            uint64
	state                dto.SessionState
	sessionEpoch         int64
	contextVersion       int64
	inFlightMayCommit    bool
	readOnly             bool
	currentDB            string
	currentDBKnown       bool
	currentSchema        string
	currentSchemaKnown   bool
	currentSearchPath    string
	txBeforeFirstQuery   bool
	sqliteOuterSavepoint bool
	serverConnID         string
	serverService        string
	serverPDB            string
	transportMode        string
	caps                 dto.Capabilities
	dialect              dto.EngineType
	pendingTxFrames      []txDDLFrame
	activeExecID         string
	execDispatched       bool
	inFlightCancels      int
	cancelDoneCh         chan struct{}
	cancelSent           bool
	cancelConfirmed      bool
	cancelFailed         bool
	closed               bool
	connLifecycle        uint64
	dialLifecycle        uint64
	invalidatedLifecycle uint64
	dialSeq              uint64
	dialCancel           context.CancelFunc
}

func (ts *TabSession) infoLocked() dto.TabSessionInfo {
	return dto.TabSessionInfo{
		TabID:              ts.tabID,
		ConnectionID:       ts.connID,
		CurrentDB:          ts.currentDB,
		CurrentDBKnown:     ts.currentDBKnown,
		CurrentSchema:      ts.currentSchema,
		CurrentSchemaKnown: ts.currentSchemaKnown,
		ContextVersion:     ts.contextVersion,
		SessionState:       ts.state,
		SessionEpoch:       ts.sessionEpoch,
		ServerConnID:       ts.serverConnID,
		ServerService:      ts.serverService,
		ServerPDB:          ts.serverPDB,
		TransportMode:      ts.transportMode,
		ReadOnly:           ts.readOnly,
	}
}

func (ts *TabSession) Info() dto.TabSessionInfo {
	ts.stateMu.Lock()
	defer ts.stateMu.Unlock()
	return ts.infoLocked()
}

// CurrentSearchPath returns the last verified effective search_path signature (empty when unknown or non-PG).
func (ts *TabSession) CurrentSearchPath() string {
	ts.stateMu.Lock()
	defer ts.stateMu.Unlock()
	return ts.currentSearchPath
}

// InfoAndSearchPath atomically reads both TabSessionInfo and the effective search_path signature
// under a single stateMu acquisition so callers observe a consistent snapshot.
func (ts *TabSession) InfoAndSearchPath() (dto.TabSessionInfo, string) {
	ts.stateMu.Lock()
	defer ts.stateMu.Unlock()
	return ts.infoLocked(), ts.currentSearchPath
}

// asciiEqualFold compares two strings with ASCII-only case folding (matching SQLite sqlite3StrICmp,
// where 'A'..'Z' == 'a'..'z' while non-ASCII characters such as 'Ä' vs 'ä' remain distinct).
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca == cb {
			continue
		}
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func savepointNameMatches(dialect dto.EngineType, a, b string) bool {
	if dialect == dto.EngineSQLite {
		return asciiEqualFold(a, b)
	}
	return a == b
}

func (ts *TabSession) pushSavepointLocked(name string) {
	if len(ts.pendingTxFrames) == 0 {
		ts.pendingTxFrames = append(ts.pendingTxFrames, txDDLFrame{isSavepoint: false})
	}
	ts.pendingTxFrames = append(ts.pendingTxFrames, txDDLFrame{isSavepoint: true, savepoint: name})
}

func (ts *TabSession) releaseSavepointLocked(name string) {
	idx := -1
	for i := len(ts.pendingTxFrames) - 1; i >= 1; i-- {
		if ts.pendingTxFrames[i].isSavepoint && savepointNameMatches(ts.dialect, ts.pendingTxFrames[i].savepoint, name) {
			idx = i
			break
		}
	}
	if idx < 1 {
		return
	}
	parent := &ts.pendingTxFrames[idx-1]
	for i := idx; i < len(ts.pendingTxFrames); i++ {
		parent.ddls = append(parent.ddls, ts.pendingTxFrames[i].ddls...)
	}
	ts.pendingTxFrames = ts.pendingTxFrames[:idx]
}

func (ts *TabSession) rollbackToSavepointLocked(name string) {
	idx := -1
	for i := len(ts.pendingTxFrames) - 1; i >= 1; i-- {
		if ts.pendingTxFrames[i].isSavepoint && savepointNameMatches(ts.dialect, ts.pendingTxFrames[i].savepoint, name) {
			idx = i
			break
		}
	}
	if idx < 1 {
		return
	}
	ts.pendingTxFrames[idx].ddls = nil
	ts.pendingTxFrames = ts.pendingTxFrames[:idx+1]
}

func (ts *TabSession) drainPendingTxDDLLocked() []sqlsplit.DDLAction {
	var out []sqlsplit.DDLAction
	for _, f := range ts.pendingTxFrames {
		out = append(out, f.ddls...)
	}
	ts.pendingTxFrames = nil
	return out
}

// RecordPendingTxDDL buffers a structural DDL action executed inside an open transaction
// into the current savepoint frame so Explorer refreshes once COMMIT succeeds (never prematurely
// and never for DDL undone by ROLLBACK TO SAVEPOINT).
func (ts *TabSession) RecordPendingTxDDL(act sqlsplit.DDLAction) {
	ts.stateMu.Lock()
	if len(ts.pendingTxFrames) == 0 {
		ts.pendingTxFrames = append(ts.pendingTxFrames, txDDLFrame{})
	}
	top := &ts.pendingTxFrames[len(ts.pendingTxFrames)-1]
	top.ddls = append(top.ddls, act)
	ts.stateMu.Unlock()
}

// PushSavepoint opens a nested savepoint DDL frame inside the current transaction.
func (ts *TabSession) PushSavepoint(name string) {
	ts.stateMu.Lock()
	ts.pushSavepointLocked(name)
	ts.stateMu.Unlock()
}

// ReleaseSavepoint merges the most recent matching savepoint frame and any nested frames above it
// into the parent frame (matching SQL RELEASE SAVEPOINT semantics).
func (ts *TabSession) ReleaseSavepoint(name string) {
	ts.stateMu.Lock()
	ts.releaseSavepointLocked(name)
	ts.stateMu.Unlock()
}

// RollbackToSavepoint discards all pending DDL recorded after the most recent matching savepoint
// while keeping the savepoint itself active and preserving outer-frame DDL.
func (ts *TabSession) RollbackToSavepoint(name string) {
	ts.stateMu.Lock()
	ts.rollbackToSavepointLocked(name)
	ts.stateMu.Unlock()
}

// DrainPendingTxDDL returns and clears buffered transactional DDL actions (called after COMMIT).
func (ts *TabSession) DrainPendingTxDDL() []sqlsplit.DDLAction {
	ts.stateMu.Lock()
	out := ts.drainPendingTxDDLLocked()
	ts.stateMu.Unlock()
	return out
}

// ClearPendingTxDDL discards buffered transactional DDL actions (called after full ROLLBACK).
func (ts *TabSession) ClearPendingTxDDL() {
	ts.stateMu.Lock()
	ts.pendingTxFrames = nil
	ts.stateMu.Unlock()
}

func (ts *TabSession) snapshotState() (dto.SessionState, int64) {
	ts.stateMu.Lock()
	defer ts.stateMu.Unlock()
	return ts.state, ts.sessionEpoch
}

// transitionToLostLocked enforces the CommitOutcomeUnknown protection invariant across ALL
// teardown/abort/error paths: once SessionCommitUnknown is entered (or an in-flight commit/write
// sent wire bytes without a response), NEVER downgrade it to SessionLost.
// Caller MUST hold ts.stateMu.
func (ts *TabSession) transitionToLostLocked(inFlightCommit bool) (driver.Conn, dto.SessionState, int64) {
	old := ts.conn
	nextState := dto.SessionLost
	if ts.state == dto.SessionCommitUnknown ||
		(inFlightCommit && old != nil && old.WriteSentWithoutResponse()) {
		nextState = dto.SessionCommitUnknown
	}
	ts.conn = nil
	ts.connLifecycle = 0
	ts.tunnelGen = 0
	ts.activeExecID = ""
	ts.pendingTxFrames = nil
	ts.txBeforeFirstQuery = false
	ts.sqliteOuterSavepoint = false
	ts.currentSchema = ""
	ts.currentSchemaKnown = false
	ts.currentSearchPath = ""
	ts.contextVersion = ts.mgr.nextContextVersion()
	ts.state = nextState
	ts.sessionEpoch = ts.mgr.nextSessionEpoch()
	return old, ts.state, ts.sessionEpoch
}

func (ts *TabSession) markLostByTunnel(lostGen uint64) {
	ts.stateMu.Lock()
	if ts.closed {
		ts.stateMu.Unlock()
		return
	}
	if lostGen > 0 {
		if ts.tunnelGen == 0 || ts.tunnelGen > lostGen {
			ts.stateMu.Unlock()
			return
		}
	}
	// If already lost with no live conn and not in CommitUnknown, avoid duplicate noisy events.
	if ts.conn == nil && (ts.state == dto.SessionLost || ts.state == dto.SessionCommitUnknown) {
		ts.stateMu.Unlock()
		return
	}
	old, st, ep := ts.transitionToLostLocked(ts.inFlightMayCommit)
	ts.stateMu.Unlock()

	if old != nil {
		_ = old.Close()
	}
	ts.mgr.emitStateChanged(dto.SessionStateEvent{
		TabID:        ts.tabID,
		ConnectionID: ts.connID,
		SessionState: st,
		SessionEpoch: ep,
	})
}

func (ts *TabSession) markLostByConfigChange(minLifecycle uint64) {
	ts.stateMu.Lock()
	if ts.closed {
		ts.stateMu.Unlock()
		return
	}
	var cancelDial context.CancelFunc
	if ts.dialCancel != nil && (minLifecycle == 0 || ts.dialLifecycle < minLifecycle) {
		cancelDial = ts.dialCancel
		ts.dialCancel = nil
	}
	// Preserve a live physical connection opened on the new config (lifecycle >= minLifecycle).
	if minLifecycle > 0 && ts.conn != nil && ts.connLifecycle >= minLifecycle {
		ts.stateMu.Unlock()
		if cancelDial != nil {
			cancelDial()
		}
		return
	}
	// Preserve an in-flight reconnect that already started dialing the new config (lifecycle >= minLifecycle).
	if minLifecycle > 0 && ts.conn == nil && ts.dialCancel != nil && ts.dialLifecycle >= minLifecycle {
		ts.stateMu.Unlock()
		return
	}
	// Avoid emitting a duplicate SessionLost if an earlier fast-path check already tore down ts for >= minLifecycle.
	if minLifecycle > 0 && ts.conn == nil && cancelDial == nil &&
		(ts.state == dto.SessionLost || ts.state == dto.SessionCommitUnknown) &&
		ts.invalidatedLifecycle >= minLifecycle {
		ts.stateMu.Unlock()
		return
	}
	old, st, ep := ts.transitionToLostLocked(ts.inFlightMayCommit)
	if minLifecycle > ts.invalidatedLifecycle {
		ts.invalidatedLifecycle = minLifecycle
	}
	ts.stateMu.Unlock()

	if cancelDial != nil {
		cancelDial()
	}
	if old != nil {
		_ = old.Close()
	}
	ts.mgr.emitStateChanged(dto.SessionStateEvent{
		TabID:        ts.tabID,
		ConnectionID: ts.connID,
		SessionState: st,
		SessionEpoch: ep,
	})
}

// invalidateIfLifecycleStale checks whether ts currently holds a physical connection opened under
// an older connection lifecycle epoch than Manager.CurrentLifecycleEpoch(ts.connID).
// Caller MUST hold ts.stateMu; when stale, this helper releases ts.stateMu, closes the stale conn,
// emits SessionStateEvent, and returns (true, info, appErr). When not stale, ts.stateMu remains HELD.
func (ts *TabSession) invalidateIfLifecycleStaleLocked() (bool, dto.TabSessionInfo, *dto.AppError) {
	if ts.closed || ts.conn == nil {
		return false, dto.TabSessionInfo{}, nil
	}
	curLife := ts.mgr.CurrentLifecycleEpoch(ts.connID)
	if ts.connLifecycle == curLife {
		return false, dto.TabSessionInfo{}, nil
	}
	old, st, ep := ts.transitionToLostLocked(ts.inFlightMayCommit)
	if curLife > ts.invalidatedLifecycle {
		ts.invalidatedLifecycle = curLife
	}
	info := ts.infoLocked()
	ts.stateMu.Unlock()

	if old != nil {
		_ = old.Close()
	}
	ts.mgr.emitStateChanged(dto.SessionStateEvent{
		TabID:        ts.tabID,
		ConnectionID: ts.connID,
		SessionState: st,
		SessionEpoch: ep,
	})
	if st == dto.SessionCommitUnknown {
		return true, info, &dto.AppError{
			Code:         dto.ErrCommitOutcomeUnknown,
			Message:      "上次写入或提交结果未知，请先核对数据库数据并显式重新连接后再执行",
			RetrySafe:    false,
			Session:      dto.SessionCommitUnknown,
			SessionEpoch: ep,
		}
	}
	return true, info, &dto.AppError{
		Code:         dto.ErrSessionLost,
		Message:      "连接配置已更新，原会话已结束，请点击重新连接建立新会话",
		Session:      dto.SessionLost,
		SessionEpoch: ep,
	}
}

func (ts *TabSession) ConnectionID() string {
	return ts.connID
}

func (ts *TabSession) State() dto.SessionState {
	ts.stateMu.Lock()
	defer ts.stateMu.Unlock()
	return ts.state
}

func (ts *TabSession) Dialect() dto.EngineType {
	ts.stateMu.Lock()
	defer ts.stateMu.Unlock()
	return ts.dialect
}

func (ts *TabSession) ReadOnly() bool {
	ts.stateMu.Lock()
	defer ts.stateMu.Unlock()
	return ts.readOnly
}

func (ts *TabSession) Capabilities() dto.Capabilities {
	ts.stateMu.Lock()
	defer ts.stateMu.Unlock()
	return ts.caps
}

// EnsureConnected verifies the session is usable.
// CRITICAL: Never silently reconnects if SessionLost or CommitOutcomeUnknown — caller/user must explicitly reconnect!
func (ts *TabSession) EnsureConnected(ctx context.Context, targetDB, targetSchema string) error {
	ts.stateMu.Lock()
	if stale, _, staleErr := ts.invalidateIfLifecycleStaleLocked(); stale {
		return staleErr
	}
	st := ts.state
	ep := ts.sessionEpoch
	conn := ts.conn
	curDB := ts.currentDB
	curDBKnown := ts.currentDBKnown
	ts.stateMu.Unlock()

	if st == dto.SessionCommitUnknown {
		return &dto.AppError{
			Code:         dto.ErrCommitOutcomeUnknown,
			Message:      "上次写入或提交结果未知，请先核对数据库数据并显式重新连接后再执行",
			RetrySafe:    false,
			Session:      dto.SessionCommitUnknown,
			SessionEpoch: ep,
		}
	}
	if st == dto.SessionLost || conn == nil {
		return &dto.AppError{
			Code:         dto.ErrSessionLost,
			Message:      "原会话已结束 (临时表与未提交事务已失效)，请点击重新连接建立新会话",
			Session:      dto.SessionLost,
			SessionEpoch: ep,
		}
	}
	if targetDB != "" && (!curDBKnown || targetDB != curDB) {
		if err := ts.SwitchDatabase(ctx, targetDB); err != nil {
			return err
		}
	}
	if targetSchema != "" {
		ts.stateMu.Lock()
		curSchema := ts.currentSchema
		ts.stateMu.Unlock()
		if targetSchema != curSchema {
			if err := ts.SwitchSchema(ctx, targetSchema); err != nil {
				return err
			}
		}
	}
	return nil
}

// verifyProtocolDatabase unifies protocol-tracked database verification across open, toolbar switch,
// and reconnect. When conn implements driver.ProtocolDatabaseTracker (MySQL / MariaDB), execution
// is allowed ONLY when protocol tracking reports Trusted==true && Known==true (plus Seq != beforeSeq
// when requireSeqAdvance is set). When hasExpectedPhysDB is true, expectedPhysDB (including empty
// string "", representing no active default database) MUST match pstate.Database verbatim.
// A one-shot ServerFact or CurrentDatabaseLive read alone MUST NOT unlock execution if tracking is unavailable.
func verifyProtocolDatabase(conn driver.Conn, fallbackDB, expectedPhysDB string, hasExpectedPhysDB bool, requireSeqAdvance bool, beforeSeq uint64) (string, bool) {
	pdt, hasProto := conn.(driver.ProtocolDatabaseTracker)
	if !hasProto {
		return fallbackDB, true
	}
	pstate := pdt.ProtocolDatabaseState()
	if !pstate.Trusted || !pstate.Known {
		return "", false
	}
	if requireSeqAdvance && pstate.Seq == beforeSeq {
		return "", false
	}
	if hasExpectedPhysDB && pstate.Database != expectedPhysDB {
		return "", false
	}
	return pstate.Database, true
}

// AcquireBatch acquires the per-tab operation lock and verifies that the session is alive and its
// active DB, Schema, and ContextVersion still match the caller's expected execution context.
// Unlike EnsureConnected, AcquireBatch NEVER implicitly switches databases or schemas on an established
// session; stale requests from an older DB/Schema context are rejected immediately with ErrPlanInvalidated.
func (ts *TabSession) AcquireBatch(expectedDB, expectedSchema string, expectedCtxVer int64) (func(), dto.TabSessionInfo, *dto.AppError) {
	ts.opMu.Lock()
	ts.stateMu.Lock()
	if stale, staleInfo, staleErr := ts.invalidateIfLifecycleStaleLocked(); stale {
		ts.opMu.Unlock()
		return nil, staleInfo, staleErr
	}
	info := ts.infoLocked()
	closed := ts.closed
	conn := ts.conn
	hasDatabases := ts.caps.HasDatabases
	hasSchemas := ts.caps.HasSchemas
	ts.stateMu.Unlock()

	if !closed && conn != nil && info.SessionState != dto.SessionLost && info.SessionState != dto.SessionCommitUnknown {
		if pdt, hasProto := conn.(driver.ProtocolDatabaseTracker); hasProto {
			pstate := pdt.ProtocolDatabaseState()
			if !pstate.Trusted || !pstate.Known {
				ts.stateMu.Lock()
				if ts.conn == conn && (ts.currentDBKnown || ts.currentDB != "") {
					ts.currentDB = ""
					ts.currentDBKnown = false
					ts.contextVersion = ts.mgr.nextContextVersion()
				}
				info = ts.infoLocked()
				ts.stateMu.Unlock()
			}
		}
	}

	if info.SessionState == dto.SessionCommitUnknown {
		ts.opMu.Unlock()
		return nil, info, &dto.AppError{
			Code:         dto.ErrCommitOutcomeUnknown,
			Message:      "上次写入或提交结果未知，请先核对数据库数据并显式重新连接后再执行",
			RetrySafe:    false,
			Session:      dto.SessionCommitUnknown,
			SessionEpoch: info.SessionEpoch,
		}
	}
	if closed || conn == nil || info.SessionState == dto.SessionLost {
		ts.opMu.Unlock()
		return nil, info, &dto.AppError{
			Code:         dto.ErrSessionLost,
			Message:      "原会话已结束 (临时表与未提交事务已失效)，请点击重新连接建立新会话",
			Session:      dto.SessionLost,
			SessionEpoch: info.SessionEpoch,
		}
	}
	if !info.CurrentDBKnown {
		ts.opMu.Unlock()
		return nil, info, &dto.AppError{
			Code:         dto.ErrPlanInvalidated,
			Message:      "当前标签页的物理数据库尚未核实 (可能已切库但核实被取消或失败)，已暂停执行 SQL；请在工具栏重新切换数据库或重新连接后再运行",
			Detail:       fmt.Sprintf("currentDBKnown=false expectedDB=%q expectedContextVersion=%d actualContextVersion=%d", expectedDB, expectedCtxVer, info.ContextVersion),
			RetrySafe:    false,
			Session:      info.SessionState,
			SessionEpoch: info.SessionEpoch,
		}
	}
	if expectedCtxVer > 0 && info.ContextVersion != expectedCtxVer {
		ts.opMu.Unlock()
		return nil, info, &dto.AppError{
			Code:         dto.ErrPlanInvalidated,
			Message:      "当前标签页的数据库或 Schema 上下文已变化，已拒绝执行过期请求，请核对当前目标后再运行",
			Detail:       fmt.Sprintf("expectedContextVersion=%d actualContextVersion=%d actualDB=%q actualSchema=%q known=%v", expectedCtxVer, info.ContextVersion, info.CurrentDB, info.CurrentSchema, info.CurrentSchemaKnown),
			RetrySafe:    false,
			Session:      info.SessionState,
			SessionEpoch: info.SessionEpoch,
		}
	}
	if expectedDB != "" && hasDatabases && info.CurrentDB != expectedDB {
		actualLabel := info.CurrentDB
		if actualLabel == "" {
			actualLabel = "(空)"
		}
		ts.opMu.Unlock()
		return nil, info, &dto.AppError{
			Code:         dto.ErrPlanInvalidated,
			Message:      fmt.Sprintf("当前标签页数据库已变化 (当前为 %s)，已拒绝在旧数据库「%s」上下文中执行 SQL", actualLabel, expectedDB),
			Detail:       fmt.Sprintf("expectedDB=%q actualDB=%q contextVersion=%d", expectedDB, info.CurrentDB, info.ContextVersion),
			RetrySafe:    false,
			Session:      info.SessionState,
			SessionEpoch: info.SessionEpoch,
		}
	}
	if expectedSchema != "" && hasSchemas && (!info.CurrentSchemaKnown || info.CurrentSchema != expectedSchema) {
		actualLabel := info.CurrentSchema
		if !info.CurrentSchemaKnown {
			actualLabel = "(未知)"
		} else if actualLabel == "" {
			actualLabel = "(空)"
		}
		ts.opMu.Unlock()
		return nil, info, &dto.AppError{
			Code:         dto.ErrPlanInvalidated,
			Message:      fmt.Sprintf("当前标签页 Schema 已变化 (当前为 %s)，已拒绝在旧 Schema「%s」上下文中执行 SQL", actualLabel, expectedSchema),
			Detail:       fmt.Sprintf("expectedSchema=%q actualSchema=%q known=%v contextVersion=%d", expectedSchema, info.CurrentSchema, info.CurrentSchemaKnown, info.ContextVersion),
			RetrySafe:    false,
			Session:      info.SessionState,
			SessionEpoch: info.SessionEpoch,
		}
	}
	return func() { ts.opMu.Unlock() }, info, nil
}

// HighRiskContextSnapshot holds the live-verified target context for production high-risk SQL confirmation.
type HighRiskContextSnapshot struct {
	Info                dto.TabSessionInfo
	PreviousDB          string
	SearchPathSig       string
	EffectiveSearchPath []string
	PreviousSearchPath  []string
	Verified            bool
	Changed             bool
}

// ParsePGEffectiveSearchPath extracts the ordered effective schema list from the PostgreSQL
// search_path signature ("schemas=[...]|raw=<len>:<raw>") using json.NewDecoder so schema
// names containing commas, quotes, or "|raw=" preserve exact boundaries.
func ParsePGEffectiveSearchPath(pathSig string) []string {
	rest, ok := strings.CutPrefix(pathSig, "schemas=")
	if !ok {
		return nil
	}
	var schemas []string
	if err := json.NewDecoder(strings.NewReader(rest)).Decode(&schemas); err != nil {
		return nil
	}
	return schemas
}

// pgUnqualifiedDDLSchemaUnambiguous reports whether an unqualified PostgreSQL object DDL
// can be uniquely attributed to currentSchema. When search_path resolves to more than one
// non-pg_catalog schema (e.g. "public, archive" or SwitchSchema's "analytics, public"),
// PostgreSQL resolves existing targets across the full search_path, so callers must leave
// TargetSchema unset and mark SchemaUnknown=true to refresh all loaded schemas of the database.
func pgUnqualifiedDDLSchemaUnambiguous(currentSchema string, currentSchemaKnown bool, currentSearchPath string, hasPathInspector bool) bool {
	if !currentSchemaKnown || currentSchema == "" {
		return false
	}
	if currentSearchPath == "" {
		// Real PostgreSQL connections implement LiveSearchPathInspector and always report
		// CurrentSearchPath; fail closed if it is missing. Allow simple non-path-inspecting
		// unit test mocks that only populate CurrentSchema.
		return !hasPathInspector
	}
	resolved := ParsePGEffectiveSearchPath(currentSearchPath)
	if len(resolved) == 0 {
		return false
	}
	single := ""
	for _, s := range resolved {
		if s == "" || s == "pg_catalog" {
			continue
		}
		if single == "" {
			single = s
		} else if single != s {
			return false
		}
	}
	return single != "" && single == currentSchema
}

// InspectLiveContextForHighRisk verifies the physical session's live current_schema() and full effective
// search_path (including pg_temp and any external schema visibility changes from other connections) while
// the caller already holds the tab operation lock via AcquireBatch.
// On PostgreSQL before the transaction's first snapshot (txBeforeFirstQuery == true), it intentionally does
// NOT run a probe query (avoiding stealing the first snapshot) and returns Verified=false so callers refuse
// to consume stale/unverified confirmations.
func (ts *TabSession) InspectLiveContextForHighRisk(ctx context.Context) (HighRiskContextSnapshot, *dto.AppError) {
	ts.execMu.Lock()
	defer ts.execMu.Unlock()

	ts.stateMu.Lock()
	conn := ts.conn
	dialect := ts.dialect
	st := ts.state
	beforeFirst := ts.txBeforeFirstQuery
	info := ts.infoLocked()
	pathSig := ts.currentSearchPath
	ts.stateMu.Unlock()

	if conn == nil || st == dto.SessionLost {
		return HighRiskContextSnapshot{Info: info}, &dto.AppError{
			Code:         dto.ErrSessionLost,
			Message:      "原会话已结束，请重新连接后再执行",
			Session:      dto.SessionLost,
			SessionEpoch: info.SessionEpoch,
		}
	}
	if st == dto.SessionCommitUnknown {
		return HighRiskContextSnapshot{Info: info}, &dto.AppError{
			Code:         dto.ErrCommitOutcomeUnknown,
			Message:      "上次写入或提交结果未知，请先核对数据库数据并显式重新连接后再执行",
			RetrySafe:    false,
			Session:      dto.SessionCommitUnknown,
			SessionEpoch: info.SessionEpoch,
		}
	}
	if dialect != dto.EnginePostgres {
		if !info.CurrentDBKnown {
			return HighRiskContextSnapshot{Info: info}, nil
		}
		if pdt, hasProto := conn.(driver.ProtocolDatabaseTracker); hasProto {
			// Prefer protocol-level SESSION_TRACK_SCHEMA state (zero SQL queries on the user's
			// physical connection so ROW_COUNT(), LAST_INSERT_ID(), and warnings stay untouched).
			pstate := pdt.ProtocolDatabaseState()
			if !pstate.Trusted || !pstate.Known {
				ts.stateMu.Lock()
				if ts.conn == conn {
					ts.currentDB = ""
					ts.currentDBKnown = false
					ts.contextVersion = ts.mgr.nextContextVersion()
					info = ts.infoLocked()
				}
				ts.stateMu.Unlock()
				return HighRiskContextSnapshot{Info: info}, nil
			}
			var (
				changed bool
				prevDB  string
			)
			ts.stateMu.Lock()
			if ts.conn == conn {
				if ts.currentDB != pstate.Database {
					changed = true
					prevDB = ts.currentDB
					ts.currentDB = pstate.Database
					ts.contextVersion = ts.mgr.nextContextVersion()
				}
				ts.currentDBKnown = true
				info = ts.infoLocked()
			}
			ts.stateMu.Unlock()
			return HighRiskContextSnapshot{
				Info:          info,
				PreviousDB:    prevDB,
				SearchPathSig: pathSig,
				Verified:      true,
				Changed:       changed,
			}, nil
		}
		ldi, hasLiveDB := conn.(driver.LiveDatabaseInspector)
		if !hasLiveDB {
			return HighRiskContextSnapshot{
				Info:          info,
				SearchPathSig: pathSig,
				Verified:      true,
			}, nil
		}
		liveDB, err := ldi.CurrentDatabaseLive(ctx)
		if err != nil {
			appErr := conn.ClassifyError(err, st == dto.SessionAliveInTx)
			if appErr.Code == dto.ErrSessionLost {
				ts.stateMu.Lock()
				if ts.conn == conn {
					old, lostState, lostEp := ts.transitionToLostLocked(false)
					info = ts.infoLocked()
					ts.stateMu.Unlock()
					if old != nil {
						_ = old.Close()
					}
					ts.mgr.emitStateChanged(dto.SessionStateEvent{
						TabID:        ts.tabID,
						ConnectionID: ts.connID,
						SessionState: lostState,
						SessionEpoch: lostEp,
					})
					appErr.Session = lostState
					appErr.SessionEpoch = lostEp
					return HighRiskContextSnapshot{Info: info}, appErr
				}
				info = ts.infoLocked()
				ts.stateMu.Unlock()
				return HighRiskContextSnapshot{Info: info}, appErr
			}
			ts.stateMu.Lock()
			if ts.conn == conn {
				ts.currentDB = ""
				ts.currentDBKnown = false
				ts.contextVersion = ts.mgr.nextContextVersion()
				info = ts.infoLocked()
			}
			ts.stateMu.Unlock()
			return HighRiskContextSnapshot{Info: info}, &dto.AppError{
				Code:         dto.ErrPlanInvalidated,
				Message:      "无法核实当前会话的实时数据库，已中止执行高危 SQL",
				Detail:       err.Error(),
				RetrySafe:    false,
				Session:      info.SessionState,
				SessionEpoch: info.SessionEpoch,
			}
		}
		var (
			changed bool
			prevDB  string
		)
		ts.stateMu.Lock()
		if ts.conn == conn {
			if ts.currentDB != liveDB {
				changed = true
				prevDB = ts.currentDB
				ts.currentDB = liveDB
				ts.contextVersion = ts.mgr.nextContextVersion()
			}
			ts.currentDBKnown = true
			info = ts.infoLocked()
		}
		ts.stateMu.Unlock()
		return HighRiskContextSnapshot{
			Info:          info,
			PreviousDB:    prevDB,
			SearchPathSig: pathSig,
			Verified:      true,
			Changed:       changed,
		}, nil
	}
	if st == dto.SessionAliveFailedTx {
		return HighRiskContextSnapshot{Info: info}, nil
	}
	if st == dto.SessionAliveInTx && beforeFirst {
		// Defer live probing before PG's first transaction snapshot so SET TRANSACTION / REPEATABLE READ
		// snapshot semantics remain intact; callers must not consume old/unverified confirmations here.
		return HighRiskContextSnapshot{Info: info}, nil
	}

	lspi, hasPath := conn.(driver.LiveSearchPathInspector)
	lsi, hasSchema := conn.(driver.LiveSchemaInspector)
	if !hasPath && !hasSchema {
		return HighRiskContextSnapshot{
			Info:                info,
			SearchPathSig:       pathSig,
			EffectiveSearchPath: ParsePGEffectiveSearchPath(pathSig),
			Verified:            true,
		}, nil
	}

	var (
		liveSchema string
		livePath   string
		err        error
	)
	if hasPath {
		liveSchema, livePath, err = lspi.CurrentSearchPathLive(ctx)
	} else {
		liveSchema, err = lsi.CurrentSchemaLive(ctx)
	}
	if err != nil {
		appErr := conn.ClassifyError(err, st == dto.SessionAliveInTx)
		if appErr.Code == dto.ErrSessionLost {
			ts.stateMu.Lock()
			if ts.conn == conn {
				old, lostState, lostEp := ts.transitionToLostLocked(false)
				info = ts.infoLocked()
				ts.stateMu.Unlock()
				if old != nil {
					_ = old.Close()
				}
				ts.mgr.emitStateChanged(dto.SessionStateEvent{
					TabID:        ts.tabID,
					ConnectionID: ts.connID,
					SessionState: lostState,
					SessionEpoch: lostEp,
				})
				appErr.Session = lostState
				appErr.SessionEpoch = lostEp
				return HighRiskContextSnapshot{Info: info}, appErr
			}
			info = ts.infoLocked()
			ts.stateMu.Unlock()
			return HighRiskContextSnapshot{Info: info}, appErr
		}
		ts.stateMu.Lock()
		if ts.conn == conn {
			ts.currentSchemaKnown = false
			ts.currentSchema = ""
			ts.currentSearchPath = ""
			ts.contextVersion = ts.mgr.nextContextVersion()
			info = ts.infoLocked()
		}
		ts.stateMu.Unlock()
		return HighRiskContextSnapshot{Info: info}, &dto.AppError{
			Code:         dto.ErrPlanInvalidated,
			Message:      "无法核实当前会话的实时 Schema 与有效 search_path，已中止执行高危 SQL",
			Detail:       err.Error(),
			RetrySafe:    false,
			Session:      info.SessionState,
			SessionEpoch: info.SessionEpoch,
		}
	}

	var (
		changed     bool
		prevSchemas []string
		liveSchemas []string
	)
	ts.stateMu.Lock()
	if ts.conn == conn {
		prevPathSig := ts.currentSearchPath
		changed = !ts.currentSchemaKnown || ts.currentSchema != liveSchema
		if hasPath && ts.currentSearchPath != livePath {
			changed = true
		}
		if changed {
			ts.currentSchema = liveSchema
			ts.currentSchemaKnown = true
			if hasPath {
				ts.currentSearchPath = livePath
			}
			ts.contextVersion = ts.mgr.nextContextVersion()
		}
		info = ts.infoLocked()
		pathSig = ts.currentSearchPath
		liveSchemas = ParsePGEffectiveSearchPath(pathSig)
		if changed {
			candPrev := ParsePGEffectiveSearchPath(prevPathSig)
			if len(candPrev) > 0 && !slices.Equal(candPrev, liveSchemas) {
				prevSchemas = candPrev
			}
		}
	}
	ts.stateMu.Unlock()
	return HighRiskContextSnapshot{
		Info:                info,
		SearchPathSig:       pathSig,
		EffectiveSearchPath: liveSchemas,
		PreviousSearchPath:  prevSchemas,
		Verified:            true,
		Changed:             changed,
	}, nil
}

// Reconnect explicitly replaces a lost/unknown session with a brand-new physical connection.
func (ts *TabSession) Reconnect(ctx context.Context, db, schema string) error {
	ts.opMu.Lock()
	defer ts.opMu.Unlock()
	ts.execMu.Lock()
	defer ts.execMu.Unlock()
	if db == "" {
		ts.stateMu.Lock()
		db = ts.currentDB
		if schema == "" {
			schema = ts.currentSchema
		}
		ts.stateMu.Unlock()
	}
	return ts.connectFresh(ctx, db, schema)
}

// abortConnectLocked finishes an aborted connectFresh attempt.
// Caller MUST hold ts.stateMu; this method releases ts.stateMu before closing connections or emitting events.
func (ts *TabSession) abortConnectLocked(c driver.Conn, msg string) error {
	var (
		old      driver.Conn
		emitEvt  bool
		st       dto.SessionState
		ep       int64
		isClosed = ts.closed
	)
	if isClosed {
		st = dto.SessionLost
		ep = ts.sessionEpoch
	} else if ts.conn != nil || (ts.state != dto.SessionLost && ts.state != dto.SessionCommitUnknown) {
		old, st, ep = ts.transitionToLostLocked(false)
		if curLife := ts.mgr.CurrentLifecycleEpoch(ts.connID); curLife > ts.invalidatedLifecycle {
			ts.invalidatedLifecycle = curLife
		}
		emitEvt = true
	} else {
		st = ts.state
		ep = ts.sessionEpoch
	}
	ts.stateMu.Unlock()
	if c != nil {
		_ = c.Close()
	}
	if old != nil {
		_ = old.Close()
	}
	if emitEvt {
		ts.mgr.emitStateChanged(dto.SessionStateEvent{
			TabID:        ts.tabID,
			ConnectionID: ts.connID,
			SessionState: st,
			SessionEpoch: ep,
		})
	}
	if isClosed {
		return &dto.AppError{
			Code:         dto.ErrSessionLost,
			Message:      "标签页会话已关闭",
			Session:      dto.SessionLost,
			SessionEpoch: ep,
		}
	}
	return &dto.AppError{
		Code:         dto.ErrSessionLost,
		Message:      msg,
		Session:      st,
		SessionEpoch: ep,
	}
}

func (ts *TabSession) connectFresh(ctx context.Context, db, schema string) error {
	dialCtx, dialCancel := context.WithCancel(ctx)
	defer dialCancel()

	ts.stateMu.Lock()
	if ts.closed {
		return ts.abortConnectLocked(nil, "标签页会话已关闭")
	}
	startLifecycle := ts.mgr.CurrentLifecycleEpoch(ts.connID)
	ts.dialSeq++
	myDialSeq := ts.dialSeq
	ts.dialLifecycle = startLifecycle
	ts.dialCancel = dialCancel
	ts.stateMu.Unlock()

	defer func() {
		ts.stateMu.Lock()
		if ts.dialSeq == myDialSeq {
			ts.dialCancel = nil
		}
		ts.stateMu.Unlock()
	}()

	checkLifecycleAbort := func(c driver.Conn) error {
		ts.stateMu.Lock()
		if ts.closed || ts.mgr.CurrentLifecycleEpoch(ts.connID) != startLifecycle {
			return ts.abortConnectLocked(c, "连接配置已更新或连接已关闭，本次连接已取消，请重新连接")
		}
		ts.stateMu.Unlock()
		return nil
	}

	cfg, err := ts.mgr.resolve(dialCtx, ts.connID, db)
	if err != nil {
		if abortErr := checkLifecycleAbort(nil); abortErr != nil {
			return abortErr
		}
		return err
	}
	if cfg.Engine == dto.EngineOracle {
		cfg.ReadOnly = true
	}
	c, err := ts.mgr.OpenTransient(dialCtx, cfg)
	if err != nil {
		if abortErr := checkLifecycleAbort(nil); abortErr != nil {
			return abortErr
		}
		return err
	}
	_, isSchemaSwitcher := c.(driver.SchemaSwitcher)
	if schema != "" && isSchemaSwitcher {
		if err := c.(driver.SchemaSwitcher).SwitchSchema(dialCtx, schema); err != nil {
			if abortErr := checkLifecycleAbort(c); abortErr != nil {
				return abortErr
			}
			_ = c.Close()
			return err
		}
	}
	fact, err := c.ServerFact(dialCtx)
	if err != nil {
		if abortErr := checkLifecycleAbort(c); abortErr != nil {
			return abortErr
		}
		_ = c.Close()
		return err
	}
	if schema != "" && isSchemaSwitcher && fact.CurrentSchema != schema {
		if abortErr := checkLifecycleAbort(c); abortErr != nil {
			return abortErr
		}
		_ = c.Close()
		return dto.NewAppError(
			dto.ErrSchemaChanged,
			fmt.Sprintf("新建会话未能切换至 Schema「%s」(物理会话实际 Schema 为 %q)", schema, fact.CurrentSchema),
			fmt.Sprintf("requested=%s actual=%s", schema, fact.CurrentSchema),
		)
	}
	caps := c.Capabilities(fact.ServerVersion)
	fallbackDB := fact.CurrentDB
	if fallbackDB == "" {
		fallbackDB = db
	}
	// ServerFact always reads the live physical database (empty string "" means no active default DB),
	// so pass hasExpectedPhysDB=true so "" vs non-empty protocol DB is rejected as contradictory.
	verifiedDB, verifiedDBKnown := verifyProtocolDatabase(c, fallbackDB, fact.CurrentDB, true, false, 0)

	ts.stateMu.Lock()
	if ts.closed || ts.mgr.CurrentLifecycleEpoch(ts.connID) != startLifecycle {
		return ts.abortConnectLocked(c, "连接配置已更新或连接已关闭，本次连接已取消，请重新连接")
	}
	if cfg.TunnelGen > 0 && ts.mgr.isTunnelGenLost(ts.connID, cfg.TunnelGen) {
		old, st, ep := ts.transitionToLostLocked(false)
		ts.stateMu.Unlock()
		_ = c.Close()
		if old != nil {
			_ = old.Close()
		}
		ts.mgr.emitStateChanged(dto.SessionStateEvent{
			TabID:        ts.tabID,
			ConnectionID: ts.connID,
			SessionState: st,
			SessionEpoch: ep,
		})
		return &dto.AppError{
			Code:         dto.ErrSessionLost,
			Message:      "建连期间 SSH 隧道已断开，请重新连接",
			Session:      st,
			SessionEpoch: ep,
		}
	}

	old := ts.conn
	ts.conn = c
	ts.connGen++
	ts.connLifecycle = startLifecycle
	ts.tunnelGen = cfg.TunnelGen
	ts.state = dto.SessionAliveIdle
	ts.sessionEpoch = ts.mgr.nextSessionEpoch()
	ts.contextVersion = ts.mgr.nextContextVersion()
	ts.inFlightMayCommit = false
	ts.readOnly = cfg.ReadOnly
	ts.currentDB = verifiedDB
	ts.currentDBKnown = verifiedDBKnown
	if isSchemaSwitcher {
		// Always trust the physical session's verified current_schema() (e.g. PostgreSQL), including empty string.
		ts.currentSchema = fact.CurrentSchema
		ts.currentSchemaKnown = true
		ts.currentSearchPath = fact.CurrentSearchPath
	} else {
		ts.currentSchema = schema
		if ts.currentSchema == "" {
			ts.currentSchema = fact.CurrentSchema
		}
		ts.currentSchemaKnown = caps.HasSchemas && ts.currentSchema != ""
		ts.currentSearchPath = ""
	}
	ts.txBeforeFirstQuery = false
	ts.sqliteOuterSavepoint = false
	ts.serverConnID = fact.ServerConnID
	ts.serverService = fact.ServerService
	ts.serverPDB = fact.ServerPDB
	ts.transportMode = fact.TransportMode
	ts.caps = caps
	ts.dialect = fact.DetectedType
	ts.pendingTxFrames = nil
	ts.activeExecID = ""
	ts.cancelSent = false
	ts.cancelConfirmed = false
	ts.cancelFailed = false
	ts.stateMu.Unlock()

	if old != nil {
		_ = old.Close()
	}
	return nil
}

// SwitchDatabase switches the tab's active database.
// For MySQL/MariaDB (implements DatabaseSwitcher), runs USE in-place.
// For PostgreSQL (SwitchDBReconnects == true), opens a new connection targeting targetDB (blocked if in tx).
func (ts *TabSession) SwitchDatabase(ctx context.Context, targetDB string) error {
	if targetDB == "" {
		return nil
	}
	ts.opMu.Lock()
	defer ts.opMu.Unlock()
	ts.execMu.Lock()
	defer ts.execMu.Unlock()

	ts.stateMu.Lock()
	if stale, _, staleErr := ts.invalidateIfLifecycleStaleLocked(); stale {
		return staleErr
	}
	conn := ts.conn
	st := ts.state
	ep := ts.sessionEpoch
	dialect := ts.dialect
	curDB := ts.currentDB
	curDBKnown := ts.currentDBKnown
	schema := ts.currentSchema
	ts.stateMu.Unlock()

	if dialect == dto.EngineOracle && curDB != "" && targetDB != curDB {
		return dto.NewAppError(dto.ErrInvalidArgument, "此连接仅可访问已配置的 Oracle service", "")
	}

	protoOK := true
	if conn != nil {
		if pdt, hasProto := conn.(driver.ProtocolDatabaseTracker); hasProto {
			pstate := pdt.ProtocolDatabaseState()
			protoOK = pstate.Trusted && pstate.Known && pstate.Database == curDB
		}
	}
	if curDBKnown && protoOK && targetDB == curDB && conn != nil && st != dto.SessionLost && st != dto.SessionCommitUnknown {
		return nil
	}
	if conn == nil || st == dto.SessionLost {
		return ts.connectFresh(ctx, targetDB, schema)
	}
	if st == dto.SessionCommitUnknown {
		return &dto.AppError{
			Code:         dto.ErrCommitOutcomeUnknown,
			Message:      "上次写入或提交结果未知，请先核对数据并显式重新连接后再切换数据库",
			RetrySafe:    false,
			Session:      dto.SessionCommitUnknown,
			SessionEpoch: ep,
		}
	}
	if switcher, ok := conn.(driver.DatabaseSwitcher); ok {
		var (
			pdt       driver.ProtocolDatabaseTracker
			hasProto  bool
			beforeSeq uint64
		)
		if pdt, hasProto = conn.(driver.ProtocolDatabaseTracker); hasProto {
			beforeSeq = pdt.ProtocolDatabaseState().Seq
		}
		markUnverified := func() {
			ts.stateMu.Lock()
			if ts.conn == conn {
				ts.currentDB = ""
				ts.currentDBKnown = false
				ts.contextVersion = ts.mgr.nextContextVersion()
			}
			ts.stateMu.Unlock()
		}
		handleVerifyErr := func(verr error) error {
			appErr := conn.ClassifyError(verr, st == dto.SessionAliveInTx)
			if appErr.Code == dto.ErrSessionLost {
				ts.stateMu.Lock()
				if ts.conn == conn {
					old, lostState, lostEp := ts.transitionToLostLocked(false)
					ts.stateMu.Unlock()
					if old != nil {
						_ = old.Close()
					}
					ts.mgr.emitStateChanged(dto.SessionStateEvent{
						TabID:        ts.tabID,
						ConnectionID: ts.connID,
						SessionState: lostState,
						SessionEpoch: lostEp,
					})
					appErr.Session = lostState
					appErr.SessionEpoch = lostEp
					return appErr
				}
				ts.stateMu.Unlock()
				return appErr
			}
			// USE already succeeded (or may have taken effect on the server), so immediately invalidate
			// the previous contextVersion and mark currentDB unverified to block subsequent SQL.
			markUnverified()
			info := ts.Info()
			return &dto.AppError{
				Code:         dto.ErrPlanInvalidated,
				Message:      fmt.Sprintf("切换至数据库「%s」后未能核实当前物理数据库，已作废旧上下文并暂停后续 SQL，请重新切换数据库或重新连接", targetDB),
				Detail:       verr.Error(),
				RetrySafe:    false,
				Session:      info.SessionState,
				SessionEpoch: info.SessionEpoch,
			}
		}

		if err := switcher.SwitchDatabase(ctx, targetDB); err != nil {
			if errors.Is(err, driver.ErrDatabaseSwitchUnverified) {
				return handleVerifyErr(err)
			}
			// If USE was written on the wire and canceled/timed out before receiving a server ERR,
			// the switch may have taken effect on the server -> fail closed as unverified!
			if conn.WriteSent() && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				return handleVerifyErr(err)
			}
			return err
		}

		liveDB := targetDB
		if hasProto {
			if protoDB, ok := verifyProtocolDatabase(conn, targetDB, "", false, true, beforeSeq); ok {
				liveDB = protoDB
			} else if _, okNoSeq := verifyProtocolDatabase(conn, targetDB, "", false, false, 0); !okNoSeq {
				// Protocol tracking is unavailable or untrusted: never unlock execution from
				// a one-shot CurrentDatabaseLive read alone.
				return handleVerifyErr(driver.ErrDatabaseSwitchUnverified)
			} else if ldi, hasLiveDB := conn.(driver.LiveDatabaseInspector); hasLiveDB {
				verifiedDB, verr := ldi.CurrentDatabaseLive(ctx)
				if verr != nil {
					return handleVerifyErr(verr)
				}
				protoDB, okAfter := verifyProtocolDatabase(conn, verifiedDB, verifiedDB, true, false, 0)
				if !okAfter {
					return handleVerifyErr(driver.ErrDatabaseSwitchUnverified)
				}
				liveDB = protoDB
			} else {
				return handleVerifyErr(driver.ErrDatabaseSwitchUnverified)
			}
		} else if ldi, hasLiveDB := conn.(driver.LiveDatabaseInspector); hasLiveDB {
			verifiedDB, verr := ldi.CurrentDatabaseLive(ctx)
			if verr != nil {
				return handleVerifyErr(verr)
			}
			liveDB = verifiedDB
		}
		ts.stateMu.Lock()
		if ts.conn == conn {
			if !ts.currentDBKnown || ts.currentDB != liveDB {
				ts.currentDB = liveDB
				ts.currentDBKnown = true
				ts.contextVersion = ts.mgr.nextContextVersion()
			}
		}
		ts.stateMu.Unlock()
		return nil
	}

	// Engine requires reconnecting to target database (e.g., PostgreSQL).
	if st == dto.SessionAliveInTx || st == dto.SessionAliveFailedTx {
		return dto.NewAppError(
			dto.ErrInvalidArgument,
			"当前标签页处于未结束事务中，切换该数据库需要重建连接，请先 COMMIT 或 ROLLBACK",
			"",
		)
	}
	return ts.connectFresh(ctx, targetDB, "")
}

// SwitchSchema changes the active schema / search_path on engines implementing driver.SchemaSwitcher (e.g., PostgreSQL).
func (ts *TabSession) SwitchSchema(ctx context.Context, targetSchema string) error {
	if targetSchema == "" {
		return nil
	}
	ts.opMu.Lock()
	defer ts.opMu.Unlock()
	ts.execMu.Lock()
	defer ts.execMu.Unlock()

	ts.stateMu.Lock()
	if stale, _, staleErr := ts.invalidateIfLifecycleStaleLocked(); stale {
		return staleErr
	}
	conn := ts.conn
	st := ts.state
	ep := ts.sessionEpoch
	dialect := ts.dialect
	txBeforeFirstQuery := ts.txBeforeFirstQuery
	ts.stateMu.Unlock()

	if conn == nil || st == dto.SessionLost {
		return &dto.AppError{
			Code:         dto.ErrSessionLost,
			Message:      "当前会话已断开，请重新连接后再切换 Schema",
			Session:      dto.SessionLost,
			SessionEpoch: ep,
		}
	}
	if st == dto.SessionCommitUnknown {
		return &dto.AppError{
			Code:         dto.ErrCommitOutcomeUnknown,
			Message:      "上次写入或提交结果未知，请先核对数据并显式重新连接",
			RetrySafe:    false,
			Session:      dto.SessionCommitUnknown,
			SessionEpoch: ep,
		}
	}
	if dialect == dto.EnginePostgres && st == dto.SessionAliveInTx && txBeforeFirstQuery {
		// Switching schema via the UI runs SELECT current_schema() to verify the resolved schema, which
		// would prematurely acquire the transaction's first snapshot before SET TRANSACTION / first query.
		return &dto.AppError{
			Code:         dto.ErrPlanInvalidated,
			Message:      "当前 PostgreSQL 事务尚未执行首次查询，暂缓从界面切换 Schema 以避免提前占用事务快照；请先完成隔离级别设置并执行首次查询，或通过 SQL 执行 SET LOCAL search_path",
			RetrySafe:    true,
			Session:      st,
			SessionEpoch: ep,
		}
	}
	ss, ok := conn.(driver.SchemaSwitcher)
	if !ok {
		return nil
	}
	setSchemaResult := func(known bool, val, pathSig string, hasPath bool) {
		ts.stateMu.Lock()
		if ts.conn == conn {
			changed := ts.currentSchemaKnown != known || ts.currentSchema != val
			if hasPath && ts.currentSearchPath != pathSig {
				changed = true
			}
			ts.currentSchemaKnown = known
			ts.currentSchema = val
			if !known {
				ts.currentSearchPath = ""
			} else if hasPath {
				ts.currentSearchPath = pathSig
			}
			if changed {
				ts.contextVersion = ts.mgr.nextContextVersion()
			}
		}
		ts.stateMu.Unlock()
	}
	verifyLive := func() (string, string, bool, error) {
		if lspi, hasPath := conn.(driver.LiveSearchPathInspector); hasPath {
			live, pathSig, err := lspi.CurrentSearchPathLive(ctx)
			return live, pathSig, true, err
		}
		if lsi, hasLive := conn.(driver.LiveSchemaInspector); hasLive {
			live, err := lsi.CurrentSchemaLive(ctx)
			return live, "", false, err
		}
		fact, ferr := conn.ServerFact(ctx)
		if ferr != nil {
			return "", "", false, ferr
		}
		return fact.CurrentSchema, fact.CurrentSearchPath, fact.CurrentSearchPath != "", nil
	}
	if err := ss.SwitchSchema(ctx, targetSchema); err != nil {
		var ae *dto.AppError
		if errors.As(err, &ae) && ae.Code == dto.ErrSessionLost {
			ts.stateMu.Lock()
			if ts.conn == conn {
				old, lostState, lostEp := ts.transitionToLostLocked(false)
				ts.stateMu.Unlock()
				if old != nil {
					_ = old.Close()
				}
				ts.mgr.emitStateChanged(dto.SessionStateEvent{
					TabID:        ts.tabID,
					ConnectionID: ts.connID,
					SessionState: lostState,
					SessionEpoch: lostEp,
				})
				ae.Session = lostState
				ae.SessionEpoch = lostEp
				return ae
			}
			ts.stateMu.Unlock()
			return ae
		}
		// Only publish a verified live schema; if verification fails (e.g. FailedTx or transient read error),
		// mark schema unknown rather than keeping or fabricating an unverified schema name.
		if live, pathSig, hasPath, lerr := verifyLive(); lerr == nil {
			setSchemaResult(true, live, pathSig, hasPath)
		} else {
			setSchemaResult(false, "", "", false)
		}
		return err
	}
	// Success path: ONLY publish the schema actually verified from the physical session.
	verifiedSchema, verifiedPath, hasPath, verr := verifyLive()
	if verr != nil {
		appErr := conn.ClassifyError(verr, st == dto.SessionAliveInTx)
		if appErr.Code == dto.ErrSessionLost {
			ts.stateMu.Lock()
			if ts.conn == conn {
				old, lostState, lostEp := ts.transitionToLostLocked(false)
				ts.stateMu.Unlock()
				if old != nil {
					_ = old.Close()
				}
				ts.mgr.emitStateChanged(dto.SessionStateEvent{
					TabID:        ts.tabID,
					ConnectionID: ts.connID,
					SessionState: lostState,
					SessionEpoch: lostEp,
				})
				appErr.Session = lostState
				appErr.SessionEpoch = lostEp
				return appErr
			}
			ts.stateMu.Unlock()
			return appErr
		}
		setSchemaResult(false, "", "", false)
		return dto.NewAppError(
			dto.ErrSchemaChanged,
			fmt.Sprintf("切换至 Schema「%s」后未能核实当前物理 Schema，请重新检查会话状态", targetSchema),
			verr.Error(),
		)
	}
	setSchemaResult(true, verifiedSchema, verifiedPath, hasPath)
	return nil
}

// syncLiveDatabaseLocked refreshes ts.currentDB from SELECT DATABASE() on the physical connection
// while execMu is held (fallback ONLY for drivers without trusted ProtocolDatabaseTracker).
// If verification fails or is canceled after a DB-changing statement already succeeded, it MUST
// fail closed by invalidating contextVersion and marking currentDBKnown=false so stale-DB requests
// cannot execute on the new database.
func (ts *TabSession) syncLiveDatabaseLocked(ctx context.Context, conn driver.Conn) *dto.AppError {
	ldi, ok := conn.(driver.LiveDatabaseInspector)
	if !ok {
		return nil
	}
	ts.stateMu.Lock()
	alive := ts.conn == conn && (ts.state == dto.SessionAliveIdle || ts.state == dto.SessionAliveInTx)
	ts.stateMu.Unlock()
	if !alive {
		return nil
	}
	liveDB, err := ldi.CurrentDatabaseLive(ctx)
	if err != nil {
		appErr := conn.ClassifyError(err, false)
		if appErr.Code == dto.ErrSessionLost {
			ts.stateMu.Lock()
			if ts.conn == conn {
				old, st, ep := ts.transitionToLostLocked(false)
				ts.stateMu.Unlock()
				if old != nil {
					_ = old.Close()
				}
				ts.mgr.emitStateChanged(dto.SessionStateEvent{
					TabID:        ts.tabID,
					ConnectionID: ts.connID,
					SessionState: st,
					SessionEpoch: ep,
				})
				appErr.Session = st
				appErr.SessionEpoch = ep
				return appErr
			}
			ts.stateMu.Unlock()
			return appErr
		}
		ts.stateMu.Lock()
		if ts.conn == conn {
			ts.currentDB = ""
			ts.currentDBKnown = false
			ts.contextVersion = ts.mgr.nextContextVersion()
		}
		info := ts.infoLocked()
		ts.stateMu.Unlock()
		return &dto.AppError{
			Code:         dto.ErrPlanInvalidated,
			Message:      "切库语句已执行，但核实当前物理数据库时被取消或失败，已作废旧上下文并暂停后续 SQL；请在工具栏重新切换数据库或重新连接",
			Detail:       err.Error(),
			RetrySafe:    false,
			Session:      info.SessionState,
			SessionEpoch: info.SessionEpoch,
		}
	}
	ts.stateMu.Lock()
	if ts.conn == conn && (!ts.currentDBKnown || ts.currentDB != liveDB) {
		ts.currentDB = liveDB
		ts.currentDBKnown = true
		ts.contextVersion = ts.mgr.nextContextVersion()
	}
	ts.stateMu.Unlock()
	return nil
}

// syncLiveSchemaLocked refreshes ts.currentSchema (and full effective search_path when supported)
// from the physical connection while execMu is held.
// Covers ROLLBACK, ROLLBACK TO SAVEPOINT, COMMIT ending SET LOCAL, and user SQL mutating search_path.
// Skips querying when the session is in FailedTx (PG rejects queries until ROLLBACK), Lost, or Unknown.
func (ts *TabSession) syncLiveSchemaLocked(ctx context.Context, conn driver.Conn) {
	lspi, hasPathInspector := conn.(driver.LiveSearchPathInspector)
	lsi, hasSchemaInspector := conn.(driver.LiveSchemaInspector)
	if !hasPathInspector && !hasSchemaInspector {
		return
	}
	ts.stateMu.Lock()
	alive := ts.conn == conn && (ts.state == dto.SessionAliveIdle || ts.state == dto.SessionAliveInTx)
	ts.stateMu.Unlock()
	if !alive {
		return
	}
	var (
		live    string
		pathSig string
		err     error
	)
	if hasPathInspector {
		live, pathSig, err = lspi.CurrentSearchPathLive(ctx)
	} else {
		live, err = lsi.CurrentSchemaLive(ctx)
	}
	if err != nil {
		appErr := conn.ClassifyError(err, false)
		if appErr.Code == dto.ErrSessionLost {
			ts.stateMu.Lock()
			if ts.conn == conn {
				old, st, ep := ts.transitionToLostLocked(false)
				ts.stateMu.Unlock()
				if old != nil {
					_ = old.Close()
				}
				ts.mgr.emitStateChanged(dto.SessionStateEvent{
					TabID:        ts.tabID,
					ConnectionID: ts.connID,
					SessionState: st,
					SessionEpoch: ep,
				})
				return
			}
			ts.stateMu.Unlock()
			return
		}
		ts.stateMu.Lock()
		if ts.conn == conn {
			if ts.currentSchemaKnown || ts.currentSchema != "" || ts.currentSearchPath != "" {
				ts.currentSchemaKnown = false
				ts.currentSchema = ""
				ts.currentSearchPath = ""
				ts.contextVersion = ts.mgr.nextContextVersion()
			}
		}
		ts.stateMu.Unlock()
		return
	}
	ts.stateMu.Lock()
	if ts.conn == conn {
		changed := !ts.currentSchemaKnown || ts.currentSchema != live
		if hasPathInspector && ts.currentSearchPath != pathSig {
			changed = true
		}
		if changed {
			ts.currentSchema = live
			ts.currentSchemaKnown = true
			if hasPathInspector {
				ts.currentSearchPath = pathSig
			}
			ts.contextVersion = ts.mgr.nextContextVersion()
		}
	}
	ts.stateMu.Unlock()
}

// StatementOutcome holds the result of executing one statement inside TabSession.
type StatementOutcome struct {
	IsResultSet        bool
	AffectedRows       int64
	DurationMs         int64
	SessionState       dto.SessionState
	SessionEpoch       int64
	ContextVersion     int64
	CurrentDB          string
	CurrentDBKnown     bool
	CurrentSchema      string
	CurrentSchemaKnown bool
	CommittedDDLs      []sqlsplit.DDLAction
	Error              *dto.AppError
}

// ConnGen returns the monotonic physical connection generation of this tab session.
// Unlike sessionEpoch (which also advances on in-connection state transitions such as FailedTx),
// connGen advances strictly whenever connectFresh installs a new physical driver.Conn.
func (ts *TabSession) ConnGen() int64 {
	ts.stateMu.Lock()
	defer ts.stateMu.Unlock()
	return ts.connGen
}

// ExecuteStatement runs one classified SQL statement on this tab's dedicated physical connection.
// For row-returning statements, onStream is called while execMu is held and MUST drain/close the stream
// before returning — guaranteeing stream closure and cancel-fence completion BEFORE any queued query B runs.
func (ts *TabSession) ExecuteStatement(
	ctx context.Context,
	execID string,
	stmt sqlsplit.Statement,
	onStream func(stream driver.RowStream) error,
) StatementOutcome {
	return ts.ExecuteStatementForConnGen(ctx, execID, 0, stmt, onStream)
}

// ExecuteStatementForConnGen runs one classified SQL statement while enforcing that the session's
// physical connection generation has not changed away from expectedConnGen (when > 0) before acquiring execMu.
func (ts *TabSession) ExecuteStatementForConnGen(
	ctx context.Context,
	execID string,
	expectedConnGen int64,
	stmt sqlsplit.Statement,
	onStream func(stream driver.RowStream) error,
) (outcome StatementOutcome) {
	ts.execMu.Lock()
	defer ts.execMu.Unlock()

	// Observe protocol DB tracker state outside stateMu to preserve strict lock ordering.
	ts.stateMu.Lock()
	connCheck := ts.conn
	ts.stateMu.Unlock()
	protoInvalid := false
	if connCheck != nil {
		if pdt, hasProto := connCheck.(driver.ProtocolDatabaseTracker); hasProto {
			pstate := pdt.ProtocolDatabaseState()
			protoInvalid = !pstate.Trusted || !pstate.Known
		}
	}

	// Check current session state BEFORE touching the connection (may have become SessionLost
	// if a previous query's cancel could not be confirmed or connection config changed!).
	ts.stateMu.Lock()
	if stale, staleInfo, staleErr := ts.invalidateIfLifecycleStaleLocked(); stale {
		return StatementOutcome{
			SessionState: staleInfo.SessionState,
			SessionEpoch: staleInfo.SessionEpoch,
			Error:        staleErr,
		}
	}
	if expectedConnGen > 0 && ts.connGen != expectedConnGen {
		info := ts.infoLocked()
		ts.stateMu.Unlock()
		return StatementOutcome{
			SessionState:       info.SessionState,
			SessionEpoch:       info.SessionEpoch,
			ContextVersion:     info.ContextVersion,
			CurrentDB:          info.CurrentDB,
			CurrentDBKnown:     info.CurrentDBKnown,
			CurrentSchema:      info.CurrentSchema,
			CurrentSchemaKnown: info.CurrentSchemaKnown,
			Error: &dto.AppError{
				Code:      dto.ErrSessionLost,
				Message:   "原物理会话已结束或已重新连接，已停止执行旧批次的剩余语句",
				RetrySafe: false,
			},
		}
	}
	if ts.closed || ts.conn == nil || ts.state == dto.SessionLost {
		ep := ts.sessionEpoch
		ts.stateMu.Unlock()
		return StatementOutcome{
			SessionState: dto.SessionLost,
			SessionEpoch: ep,
			Error: &dto.AppError{
				Code:         dto.ErrSessionLost,
				Message:      "原会话已结束 (临时表与未提交事务已失效)，请重新连接后再执行",
				Session:      dto.SessionLost,
				SessionEpoch: ep,
			},
		}
	}
	if ts.state == dto.SessionCommitUnknown {
		ep := ts.sessionEpoch
		ts.stateMu.Unlock()
		return StatementOutcome{
			SessionState: dto.SessionCommitUnknown,
			SessionEpoch: ep,
			Error: &dto.AppError{
				Code:         dto.ErrCommitOutcomeUnknown,
				Message:      "上次写入或提交结果未知，请先核对数据库数据并显式重新连接后再执行",
				RetrySafe:    false,
				Session:      dto.SessionCommitUnknown,
				SessionEpoch: ep,
			},
		}
	}
	if protoInvalid && ts.conn == connCheck && (ts.currentDBKnown || ts.currentDB != "") {
		ts.currentDB = ""
		ts.currentDBKnown = false
		ts.contextVersion = ts.mgr.nextContextVersion()
	}
	if !ts.currentDBKnown {
		info := ts.infoLocked()
		ts.stateMu.Unlock()
		return StatementOutcome{
			SessionState:       info.SessionState,
			SessionEpoch:       info.SessionEpoch,
			ContextVersion:     info.ContextVersion,
			CurrentDB:          info.CurrentDB,
			CurrentDBKnown:     false,
			CurrentSchema:      info.CurrentSchema,
			CurrentSchemaKnown: info.CurrentSchemaKnown,
			Error: &dto.AppError{
				Code:         dto.ErrPlanInvalidated,
				Message:      "当前标签页的物理数据库尚未核实 (可能已切库但核实被取消或失败)，已暂停执行 SQL；请在工具栏重新切换数据库或重新连接后再运行",
				RetrySafe:    false,
				Session:      info.SessionState,
				SessionEpoch: info.SessionEpoch,
			},
		}
	}

	conn := ts.conn
	wasInTx := ts.state == dto.SessionAliveInTx
	readOnly := ts.readOnly
	dialect := ts.dialect
	curDB := ts.currentDB
	curSchema := ts.currentSchema
	ts.activeExecID = execID
	ts.execDispatched = false
	ts.cancelSent = false
	ts.cancelConfirmed = false
	ts.cancelFailed = false
	ts.inFlightMayCommit = false
	ts.stateMu.Unlock()

	interruptedByCancel := false
	// Guarantee activeExecID is cleared AND any in-flight cancel fence has fully drained BEFORE execMu unlocks!
	defer func() {
		ts.finishExecutionAndDrainCancelFence(execID, interruptedByCancel)
		outcome.SessionState, outcome.SessionEpoch = ts.snapshotState()
	}()

	if stmt.SplitError != "" {
		st, ep := ts.snapshotState()
		return StatementOutcome{
			SessionState:  st,
			SessionEpoch:  ep,
			CurrentDB:     curDB,
			CurrentSchema: curSchema,
			Error: &dto.AppError{
				Code:         dto.ErrInvalidArgument,
				Message:      stmt.SplitError,
				Detail:       stmt.Text,
				Session:      st,
				SessionEpoch: ep,
			},
		}
	}

	// Oracle Read-Only Query Edition boundary: enforce full-token restricted SELECT before dispatch,
	// regardless of whether a caller attempted to clear ReadOnly.
	if dialect == dto.EngineOracle {
		if _, parseErr := sqlsplit.ParseOracleRestrictedSelect(stmt.Text); parseErr != nil {
			st, ep := ts.snapshotState()
			return StatementOutcome{
				SessionState:  st,
				SessionEpoch:  ep,
				CurrentDB:     curDB,
				CurrentSchema: curSchema,
				Error: &dto.AppError{
					Code:         dto.ErrUnsupported,
					Message:      parseErr.Error(),
					Detail:       stmt.Text,
					Session:      st,
					SessionEpoch: ep,
				},
			}
		}
		if stmt.MutatesData || stmt.Kind != sqlsplit.KindQuery || !stmt.ReturnsRows {
			st, ep := ts.snapshotState()
			return StatementOutcome{
				SessionState:  st,
				SessionEpoch:  ep,
				CurrentDB:     curDB,
				CurrentSchema: curSchema,
				Error: &dto.AppError{
					Code:         dto.ErrReadOnlyDenied,
					Message:      "Oracle 当前版本仅支持受限只读 SELECT 查询，已拦截写入或修改操作",
					Detail:       "oracle read-only guardrail blocked statement: " + stmt.FirstWord,
					Session:      st,
					SessionEpoch: ep,
				},
			}
		}
	}

	// Client read-only guardrail (in addition to real DB privileges & session read-only mode)
	if readOnly {
		splitDialect := toSplitDialect(dialect)
		if stmt.MutatesData || stmt.Kind == sqlsplit.KindWrite || stmt.Kind == sqlsplit.KindDDL || sqlsplit.IsReadOnlyEscapeSet(stmt.Text, splitDialect) {
			st, ep := ts.snapshotState()
			return StatementOutcome{
				SessionState:  st,
				SessionEpoch:  ep,
				CurrentDB:     curDB,
				CurrentSchema: curSchema,
				Error: &dto.AppError{
					Code:         dto.ErrReadOnlyDenied,
					Message:      "当前连接处于只读保护模式，已拦截写入或修改操作",
					Detail:       "client read-only guardrail blocked statement: " + stmt.FirstWord,
					Session:      st,
					SessionEpoch: ep,
				},
			}
		}
	}

	executor, ok := conn.(driver.QueryExecutor)
	if !ok {
		st, ep := ts.snapshotState()
		return StatementOutcome{
			SessionState: st,
			SessionEpoch: ep,
			Error:        dto.NewAppError(dto.ErrInternal, "驱动未实现查询执行接口", ""),
		}
	}

	mayCommitOnServer := (stmt.Kind == sqlsplit.KindCommit) ||
		(!wasInTx && (stmt.MutatesData || stmt.Kind == sqlsplit.KindWrite || stmt.Kind == sqlsplit.KindDDL))

	conn.ResetWireTracker()

	bound := driver.BoundStatement{SQL: stmt.Text}
	var beforeRollbackCount uint64
	rbCounter, hasRollbackCounter := conn.(driver.RollbackCounter)
	if hasRollbackCounter {
		beforeRollbackCount = rbCounter.RollbackCount()
	}
	rolledBackNow := func() bool {
		return hasRollbackCounter && rbCounter.RollbackCount() > beforeRollbackCount
	}

	var beforeProtoSeq uint64
	if pdt, hasProto := conn.(driver.ProtocolDatabaseTracker); hasProto {
		beforeProtoSeq = pdt.ProtocolDatabaseState().Seq
	}
	isCallOrExec := strings.EqualFold(stmt.FirstWord, "CALL") || strings.EqualFold(stmt.FirstWord, "EXECUTE")
	reconcilePostErrorDBState := func(rawErr error, appErr *dto.AppError) {
		ts.stateMu.Lock()
		defer ts.stateMu.Unlock()
		if ts.conn != conn || ts.state == dto.SessionLost || ts.state == dto.SessionCommitUnknown {
			return
		}
		canChangeDBInPlace := ts.caps.HasDatabases && !ts.caps.SwitchDBReconnects && ts.dialect != dto.EngineOracle
		if pdt, hasProto := conn.(driver.ProtocolDatabaseTracker); hasProto {
			pstate := pdt.ProtocolDatabaseState()
			if !pstate.Trusted || !pstate.Known {
				// Protocol tracking became untrusted, desynced, or marked DB unknown (e.g. failed
				// multi-result/cross-DB CALL where ERR cannot report the post-exit restored DB).
				ts.currentDB = ""
				ts.currentDBKnown = false
				ts.contextVersion = ts.mgr.nextContextVersion()
				return
			}
			if isCallOrExec && conn.WriteSent() && canChangeDBInPlace {
				// A failed CALL/EXECUTE ended with a MySQL/MariaDB ERR packet (which cannot report
				// whether a same-DB routine left DATABASE() NULL, a cross-DB routine restored the
				// caller's DB, or session_track_schema was altered before failing). Preserve the
				// original SQL error, invalidate contextVersion, mark DB unknown, and pause SQL.
				ts.currentDB = ""
				ts.currentDBKnown = false
				ts.contextVersion = ts.mgr.nextContextVersion()
				return
			}
			if pstate.Seq != beforeProtoSeq && !isCallOrExec {
				if !ts.currentDBKnown || ts.currentDB != pstate.Database {
					ts.currentDB = pstate.Database
					ts.currentDBKnown = true
					ts.contextVersion = ts.mgr.nextContextVersion()
				}
				return
			}
		} else if isCallOrExec && conn.WriteSent() && canChangeDBInPlace {
			ts.currentDB = ""
			ts.currentDBKnown = false
			ts.contextVersion = ts.mgr.nextContextVersion()
			return
		}

		// Only engines where USE / DROP DATABASE can alter the current physical connection's default
		// database in-place (MySQL / MariaDB) need cancel-invalidation here. On PostgreSQL
		// (SwitchDBReconnects == true), DROP DATABASE cannot drop the currently connected database
		// and canceling DROP DATABASE <other_db> leaves the session bound to its original database.
		if canChangeDBInPlace {
			ddl := sqlsplit.InspectDDL(stmt.Text, toSplitDialect(ts.dialect))
			if (stmt.Kind == sqlsplit.KindUse || ddl.IsDropDB) && conn.WriteSent() && appErr != nil &&
				(appErr.Code == dto.ErrStatementCanceled || errors.Is(rawErr, context.Canceled) || errors.Is(rawErr, context.DeadlineExceeded)) {
				ts.currentDB = ""
				ts.currentDBKnown = false
				ts.contextVersion = ts.mgr.nextContextVersion()
			}
		}
	}

	// Dispatch-boundary lifecycle, liveness & cancel fence: re-verify connection lifecycle, session
	// identity, and pre-dispatch cancellation immediately before driver dispatch, atomically
	// publishing inFlightMayCommit under stateMu. Any AdvanceConnectionLifecycle, teardown, or
	// CancelExecution ordered before this lock rejects dispatch without calling executor.Query/Exec
	// (and without falsely marking SessionCommitUnknown); any teardown ordered after sees
	// inFlightMayCommit == mayCommitOnServer cleanly.
	ts.stateMu.Lock()
	if stale, staleInfo, staleErr := ts.invalidateIfLifecycleStaleLocked(); stale {
		return StatementOutcome{
			SessionState: staleInfo.SessionState,
			SessionEpoch: staleInfo.SessionEpoch,
			Error:        staleErr,
		}
	}
	if ts.closed || ts.conn != conn || ts.state == dto.SessionLost {
		ep := ts.sessionEpoch
		ts.stateMu.Unlock()
		return StatementOutcome{
			SessionState: dto.SessionLost,
			SessionEpoch: ep,
			Error: &dto.AppError{
				Code:         dto.ErrSessionLost,
				Message:      "原会话已结束 (临时表与未提交事务已失效)，请重新连接后再执行",
				Session:      dto.SessionLost,
				SessionEpoch: ep,
			},
		}
	}
	if ts.state == dto.SessionCommitUnknown {
		ep := ts.sessionEpoch
		ts.stateMu.Unlock()
		return StatementOutcome{
			SessionState: dto.SessionCommitUnknown,
			SessionEpoch: ep,
			Error: &dto.AppError{
				Code:         dto.ErrCommitOutcomeUnknown,
				Message:      "上次写入或提交结果未知，请先核对数据库数据并显式重新连接后再执行",
				RetrySafe:    false,
				Session:      dto.SessionCommitUnknown,
				SessionEpoch: ep,
			},
		}
	}
	if ts.cancelSent {
		info := ts.infoLocked()
		ts.stateMu.Unlock()
		return StatementOutcome{
			SessionState:       info.SessionState,
			SessionEpoch:       info.SessionEpoch,
			ContextVersion:     info.ContextVersion,
			CurrentDB:          info.CurrentDB,
			CurrentDBKnown:     info.CurrentDBKnown,
			CurrentSchema:      info.CurrentSchema,
			CurrentSchemaKnown: info.CurrentSchemaKnown,
			Error: &dto.AppError{
				Code:         dto.ErrStatementCanceled,
				Message:      "语句在派发前已被取消",
				Session:      info.SessionState,
				SessionEpoch: info.SessionEpoch,
			},
		}
	}
	ts.execDispatched = true
	ts.inFlightMayCommit = mayCommitOnServer
	ts.stateMu.Unlock()

	start := time.Now()

	if stmt.ReturnsRows {
		stream, err := executor.Query(ctx, bound)
		if err != nil {
			appErr := ts.handleExecError(conn, err, wasInTx, mayCommitOnServer, rolledBackNow())
			reconcilePostErrorDBState(err, appErr)
			interruptedByCancel = appErr.Code == dto.ErrStatementCanceled
			info := ts.Info()
			return StatementOutcome{
				DurationMs:         time.Since(start).Milliseconds(),
				SessionState:       info.SessionState,
				SessionEpoch:       info.SessionEpoch,
				ContextVersion:     info.ContextVersion,
				CurrentDB:          info.CurrentDB,
				CurrentDBKnown:     info.CurrentDBKnown,
				CurrentSchema:      info.CurrentSchema,
				CurrentSchemaKnown: info.CurrentSchemaKnown,
				Error:              appErr,
			}
		}
		var streamErr error
		if onStream != nil {
			streamErr = onStream(stream)
		}
		closeErr := stream.Close()
		if streamErr == nil {
			streamErr = closeErr
		}
		if streamErr != nil {
			appErr := ts.handleExecError(conn, streamErr, wasInTx, mayCommitOnServer, rolledBackNow())
			reconcilePostErrorDBState(streamErr, appErr)
			interruptedByCancel = appErr.Code == dto.ErrStatementCanceled
			info := ts.Info()
			return StatementOutcome{
				IsResultSet:        true,
				DurationMs:         time.Since(start).Milliseconds(),
				SessionState:       info.SessionState,
				SessionEpoch:       info.SessionEpoch,
				ContextVersion:     info.ContextVersion,
				CurrentDB:          info.CurrentDB,
				CurrentDBKnown:     info.CurrentDBKnown,
				CurrentSchema:      info.CurrentSchema,
				CurrentSchemaKnown: info.CurrentSchemaKnown,
				Error:              appErr,
			}
		}
		committedDDLs, postErr := ts.applyPostStatementLocked(ctx, conn, stmt, "", rolledBackNow(), beforeProtoSeq)
		info := ts.Info()
		return StatementOutcome{
			IsResultSet:        true,
			DurationMs:         time.Since(start).Milliseconds(),
			SessionState:       info.SessionState,
			SessionEpoch:       info.SessionEpoch,
			ContextVersion:     info.ContextVersion,
			CurrentDB:          info.CurrentDB,
			CurrentDBKnown:     info.CurrentDBKnown,
			CurrentSchema:      info.CurrentSchema,
			CurrentSchemaKnown: info.CurrentSchemaKnown,
			CommittedDDLs:      committedDDLs,
			Error:              postErr,
		}
	}

	fact, err := executor.Exec(ctx, bound)
	if err != nil {
		appErr := ts.handleExecError(conn, err, wasInTx, mayCommitOnServer, rolledBackNow())
		reconcilePostErrorDBState(err, appErr)
		interruptedByCancel = appErr.Code == dto.ErrStatementCanceled
		info := ts.Info()
		return StatementOutcome{
			DurationMs:         time.Since(start).Milliseconds(),
			SessionState:       info.SessionState,
			SessionEpoch:       info.SessionEpoch,
			ContextVersion:     info.ContextVersion,
			CurrentDB:          info.CurrentDB,
			CurrentDBKnown:     info.CurrentDBKnown,
			CurrentSchema:      info.CurrentSchema,
			CurrentSchemaKnown: info.CurrentSchemaKnown,
			Error:              appErr,
		}
	}

	committedDDLs, postErr := ts.applyPostStatementLocked(ctx, conn, stmt, fact.CommandTag, rolledBackNow(), beforeProtoSeq)
	info := ts.Info()
	return StatementOutcome{
		IsResultSet:        false,
		AffectedRows:       fact.AffectedRows,
		DurationMs:         time.Since(start).Milliseconds(),
		SessionState:       info.SessionState,
		SessionEpoch:       info.SessionEpoch,
		ContextVersion:     info.ContextVersion,
		CurrentDB:          info.CurrentDB,
		CurrentDBKnown:     info.CurrentDBKnown,
		CurrentSchema:      info.CurrentSchema,
		CurrentSchemaKnown: info.CurrentSchemaKnown,
		CommittedDDLs:      committedDDLs,
		Error:              postErr,
	}
}

// finishExecutionAndDrainCancelFence runs while execMu is STILL held!
//  1. Clears activeExecID & inFlightMayCommit so no future late cancel for execID can pass validation.
//  2. If a cancel for execID ALREADY passed validation and is still in flight on the server,
//     blocks here until that cancel call completes.
//  3. Stops reusing ts.conn (closes it & sets SessionLost without ever downgrading SessionCommitUnknown)
//     whenever cancel failed OR an unconfirmed async cancel was sent while the query exited naturally.
func (ts *TabSession) finishExecutionAndDrainCancelFence(execID string, interruptedByCancel bool) {
	ts.stateMu.Lock()
	if ts.activeExecID == execID {
		ts.activeExecID = ""
		ts.execDispatched = false
	}
	ts.inFlightMayCommit = false
	waitCh := ts.cancelDoneCh
	inFlight := ts.inFlightCancels
	ts.stateMu.Unlock()

	if inFlight > 0 && waitCh != nil {
		<-waitCh
	}

	ts.stateMu.Lock()
	unsafeReuse := ts.cancelFailed || (ts.cancelSent && !ts.cancelConfirmed && !interruptedByCancel)
	ts.cancelSent = false
	ts.cancelConfirmed = false
	ts.cancelFailed = false
	var dropConn driver.Conn
	var emitEvt *dto.SessionStateEvent
	if unsafeReuse && ts.conn != nil {
		old, st, ep := ts.transitionToLostLocked(false)
		dropConn = old
		emitEvt = &dto.SessionStateEvent{
			TabID:        ts.tabID,
			ConnectionID: ts.connID,
			SessionState: st,
			SessionEpoch: ep,
		}
	}
	ts.stateMu.Unlock()

	if dropConn != nil {
		_ = dropConn.Close()
	}
	if emitEvt != nil {
		ts.mgr.emitStateChanged(*emitEvt)
	}
}

func (ts *TabSession) handleExecError(conn driver.Conn, err error, wasInTx bool, mayCommitOnServer bool, rolledBackOnServer bool) *dto.AppError {
	appErr := conn.ClassifyError(err, wasInTx)

	// CRITICAL: If an autocommit write/DDL or explicit COMMIT sent bytes on the wire
	// and lost the connection BEFORE receiving any response byte from the server,
	// we MUST report CommitOutcomeUnknown — NEVER assert rolled back, NEVER auto-retry!
	if mayCommitOnServer && conn.WriteSentWithoutResponse() && (appErr.Code == dto.ErrSessionLost || appErr.Code == dto.ErrConnectionFailed) {
		ts.stateMu.Lock()
		var old driver.Conn
		if ts.conn == conn {
			old = ts.conn
			ts.conn = nil
			ts.tunnelGen = 0
		}
		ts.state = dto.SessionCommitUnknown
		ts.sessionEpoch = ts.mgr.nextSessionEpoch()
		ep := ts.sessionEpoch
		ts.stateMu.Unlock()
		if old != nil {
			_ = old.Close()
		}
		ts.mgr.emitStateChanged(dto.SessionStateEvent{
			TabID:        ts.tabID,
			ConnectionID: ts.connID,
			SessionState: dto.SessionCommitUnknown,
			SessionEpoch: ep,
		})
		return &dto.AppError{
			Code:         dto.ErrCommitOutcomeUnknown,
			Message:      "写入或提交已发出，但在收到数据库确认前连接中断，结果未知。请先核对数据库实际数据，切勿直接重试。",
			Detail:       err.Error(),
			RetrySafe:    false,
			Session:      dto.SessionCommitUnknown,
			SessionEpoch: ep,
		}
	}

	if appErr.Code == dto.ErrSessionLost {
		ts.stateMu.Lock()
		old, st, ep := ts.transitionToLostLocked(false)
		ts.stateMu.Unlock()
		if old != nil {
			_ = old.Close()
		}
		ts.mgr.emitStateChanged(dto.SessionStateEvent{
			TabID:        ts.tabID,
			ConnectionID: ts.connID,
			SessionState: st,
			SessionEpoch: ep,
		})
		if st == dto.SessionCommitUnknown {
			return &dto.AppError{
				Code:         dto.ErrCommitOutcomeUnknown,
				Message:      "写入或提交已发出，但在收到数据库确认前连接中断，结果未知。请先核对数据库实际数据，切勿直接重试。",
				Detail:       err.Error(),
				RetrySafe:    false,
				Session:      dto.SessionCommitUnknown,
				SessionEpoch: ep,
			}
		}
		appErr.Session = st
		appErr.SessionEpoch = ep
		return appErr
	}

	if appErr.Code == dto.ErrTxAborted || (wasInTx && ts.Dialect() == dto.EnginePostgres) {
		// In PostgreSQL, any error (including canceled statement) inside a transaction aborts the tx block.
		// Keep pendingTxDDL intact here because ROLLBACK TO SAVEPOINT can recover the transaction and
		// later COMMIT pre-savepoint DDL; full ROLLBACK / SessionLost clears pendingTxDDL.
		ts.stateMu.Lock()
		if ts.conn == conn && ts.state == dto.SessionAliveInTx {
			ts.state = dto.SessionAliveFailedTx
			// Keep ts.txBeforeFirstQuery intact across FailedTx so recovering via ROLLBACK TO SAVEPOINT
			// after an errored pre-snapshot utility statement (e.g. invalid SET) still defers probing!
			ts.currentSchema = ""
			ts.currentSchemaKnown = false
			ts.currentSearchPath = ""
			ts.contextVersion = ts.mgr.nextContextVersion()
			ts.sessionEpoch = ts.mgr.nextSessionEpoch()
		}
		appErr.Session = ts.state
		appErr.SessionEpoch = ts.sessionEpoch
		ts.stateMu.Unlock()
		return appErr
	}

	if wasInTx && rolledBackOnServer {
		// Engine-authoritative rollback hook (e.g. SQLite INSERT OR ROLLBACK / ON CONFLICT ROLLBACK /
		// RAISE(ROLLBACK, ...)) confirmed the entire transaction rolled back and returned to autocommit.
		// Clear pendingTxFrames so rolled-back DDL is never reported and subsequent statements do not
		// get buffered into a dead transaction state.
		ts.stateMu.Lock()
		if ts.conn == conn && ts.state == dto.SessionAliveInTx {
			ts.state = dto.SessionAliveIdle
			ts.sqliteOuterSavepoint = false
			ts.pendingTxFrames = nil
			ts.sessionEpoch = ts.mgr.nextSessionEpoch()
		}
		appErr.Session = ts.state
		appErr.SessionEpoch = ts.sessionEpoch
		ts.stateMu.Unlock()
		return appErr
	}

	st, ep := ts.snapshotState()
	appErr.Session = st
	appErr.SessionEpoch = ep
	return appErr
}

// sqlKeywordsPrefix returns up to n leading ASCII SQL keywords, skipping whitespace, leading '(',
// and -- / /* */ comments.
func sqlKeywordsPrefix(sqlText string, n int) []string {
	out := make([]string, 0, n)
	i := 0
	for i < len(sqlText) && len(out) < n {
		// Skip whitespace and leading parentheses (e.g. (SELECT 1)) before first keyword
		for i < len(sqlText) && (sqlText[i] == ' ' || sqlText[i] == '\t' || sqlText[i] == '\n' || sqlText[i] == '\r' || sqlText[i] == '\f' || sqlText[i] == '\v' || (len(out) == 0 && sqlText[i] == '(')) {
			i++
		}
		if i >= len(sqlText) {
			break
		}
		// Skip -- line comment (PostgreSQL ends line comments at either CR or LF per scan.l)
		if i+1 < len(sqlText) && sqlText[i] == '-' && sqlText[i+1] == '-' {
			i += 2
			for i < len(sqlText) && sqlText[i] != '\n' && sqlText[i] != '\r' {
				i++
			}
			continue
		}
		// Skip /* block comment */
		if i+1 < len(sqlText) && sqlText[i] == '/' && sqlText[i+1] == '*' {
			i += 2
			depth := 1
			for i < len(sqlText) && depth > 0 {
				if i+1 < len(sqlText) && sqlText[i] == '/' && sqlText[i+1] == '*' {
					depth++
					i += 2
				} else if i+1 < len(sqlText) && sqlText[i] == '*' && sqlText[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			continue
		}
		start := i
		for i < len(sqlText) && ((sqlText[i] >= 'a' && sqlText[i] <= 'z') || (sqlText[i] >= 'A' && sqlText[i] <= 'Z') || (sqlText[i] >= '0' && sqlText[i] <= '9') || sqlText[i] == '_') {
			i++
		}
		if i == start {
			break
		}
		out = append(out, strings.ToUpper(sqlText[start:i]))
	}
	return out
}

func isPGNonSearchPathSetUtility(sqlText string) bool {
	kw := sqlKeywordsPrefix(sqlText, 3)
	if len(kw) < 2 || kw[0] != "SET" {
		return false
	}
	if kw[1] == "TRANSACTION" || kw[1] == "CONSTRAINTS" {
		return true
	}
	if kw[1] == "SESSION" && len(kw) >= 3 && kw[2] == "CHARACTERISTICS" {
		return true
	}
	return false
}

// pgStatementDefinitelyTakesSnapshot reports whether a PostgreSQL statement is guaranteed by PG's
// executor (PortalRun / PortalRunUtility) to have already acquired a transaction snapshot.
// Returning false keeps txBeforeFirstQuery == true so Hesper NEVER steals the transaction's first
// snapshot by running SELECT current_schema() after BEGIN / LOCK TABLE / SET / SAVEPOINT / etc.
func pgStatementDefinitelyTakesSnapshot(stmt sqlsplit.Statement) bool {
	kw := sqlKeywordsPrefix(stmt.Text, 3)
	if len(kw) == 0 {
		return false
	}
	switch kw[0] {
	case "SELECT", "TABLE", "VALUES", "WITH",
		"INSERT", "UPDATE", "DELETE", "MERGE",
		"CALL", "DO", "EXECUTE", "COPY", "REFRESH":
		return true
	case "EXPLAIN":
		return len(kw) >= 2 && kw[1] == "ANALYZE"
	default:
		return false
	}
}

// pgPreSnapshotPreservesSearchPath reports whether a deferred (not proven snapshot-taking) PostgreSQL
// statement is guaranteed not to alter current_schema() or search_path. Statements outside this allowlist
// clear currentSchemaKnown to false (and advance contextVersion) while STILL deferring the schema probe.
func pgPreSnapshotPreservesSearchPath(stmt sqlsplit.Statement, spAction sqlsplit.SavepointAction, ddl sqlsplit.DDLAction) bool {
	if stmt.Kind == sqlsplit.KindBegin {
		return true
	}
	if spAction == sqlsplit.SavepointCreate || spAction == sqlsplit.SavepointRelease {
		return true
	}
	kw := sqlKeywordsPrefix(stmt.Text, 3)
	if len(kw) == 0 {
		return false
	}
	switch kw[0] {
	case "SHOW", "LOCK", "LISTEN", "UNLISTEN", "NOTIFY", "DEALLOCATE", "PREPARE":
		return true
	case "SET":
		return isPGNonSearchPathSetUtility(stmt.Text)
	case "CREATE", "ALTER", "DROP", "TRUNCATE", "COMMENT", "GRANT", "REVOKE":
		if ddl.Scope == sqlsplit.DDLScopeSchema {
			return false
		}
		for _, w := range kw[1:] {
			if w == "SCHEMA" || w == "TEMP" || w == "TEMPORARY" || w == "ROLE" || w == "USER" || w == "DATABASE" {
				return false
			}
		}
		// CREATE ... AS <query> (e.g. CTAS / materialized view) can execute arbitrary expressions
		// such as set_config('search_path', ...) and alter live search_path while unprobed.
		// Reuse sqlsplit's PostgreSQL lexical scanner so '$' inside identifiers (report$tag$)
		// is consumed as part of the identifier rather than misread as a dollar-quoted string.
		if kw[0] == "CREATE" && sqlsplit.HasTopLevelKeyword(stmt.Text, sqlsplit.DialectPostgres, "AS") {
			return false
		}
		return true
	default:
		return false
	}
}

// applyPostStatementLocked atomically updates transaction state, savepoint/DDL frames, and live PG schema
// while execMu is STILL held, ensuring:
//  1. Server-actual ROLLBACK on PostgreSQL FailedTx COMMIT discards buffered DDL instead of publishing it.
//  2. SQLite outermost SAVEPOINT opens an implicit transaction and buffers DDL until outermost RELEASE commits.
//  3. PostgreSQL BEGIN / START TRANSACTION / COMMIT|ROLLBACK AND CHAIN and pre-snapshot utility statements
//     (including LOCK TABLE, SET, SAVEPOINT, etc.) defer SELECT current_schema() until a confirmed
//     snapshot-taking user statement runs so the transaction's first snapshot is NEVER prematurely taken.
func (ts *TabSession) applyPostStatementLocked(
	ctx context.Context,
	execConn driver.Conn,
	stmt sqlsplit.Statement,
	commandTag string,
	rolledBackOnServer bool,
	beforeProtoSeq uint64,
) ([]sqlsplit.DDLAction, *dto.AppError) {
	// If a CALL / EXECUTE emitted a session state change without an explicit disabling SYSVAR,
	// attempt independent bypass verification via performance_schema.variables_by_thread on a
	// separate control connection (ZERO SQL issued on the user's connection, preserving ROW_COUNT(),
	// LAST_INSERT_ID(), and warnings). If engine/privileges cannot confirm, stay fail-closed.
	if pdt, hasProto := execConn.(driver.ProtocolDatabaseTracker); hasProto {
		if ptv, hasVerify := execConn.(driver.ProtocolTrackingVerifier); hasVerify && ptv.NeedsControlTrackingVerify() {
			if pstatePre := pdt.ProtocolDatabaseState(); !pstatePre.Trusted {
				vctx, vcancel := context.WithTimeout(ctx, 3*time.Second)
				called := false
				_ = ts.mgr.WithMetaConn(vctx, ts.connID, "", func(ctrl driver.Conn) error {
					called = true
					_, _ = ptv.VerifyTrackingViaControl(vctx, ctrl)
					return nil
				})
				if !called {
					_, _ = ptv.VerifyTrackingViaControl(vctx, nil)
				}
				vcancel()
			}
		}
	}

	ts.stateMu.Lock()
	if ts.conn != execConn || ts.state == dto.SessionLost || ts.state == dto.SessionCommitUnknown {
		ts.stateMu.Unlock()
		return nil, nil
	}
	dialect := ts.dialect
	caps := ts.caps
	prevState := ts.state
	preSchema := ts.currentSchema
	preSchemaKnown := ts.currentSchemaKnown
	preSearchPath := ts.currentSearchPath
	splitDialect := toSplitDialect(dialect)
	ddl := sqlsplit.InspectDDL(stmt.Text, splitDialect)
	spAction, spName := sqlsplit.ExtractSavepointAction(stmt.Text, splitDialect)

	var committedDDLs []sqlsplit.DDLAction
	pgServerRolledBack := dialect == dto.EnginePostgres && stmt.Kind == sqlsplit.KindCommit &&
		(prevState == dto.SessionAliveFailedTx || strings.HasPrefix(strings.ToUpper(strings.TrimSpace(commandTag)), "ROLLBACK"))

	if dialect == dto.EngineSQLite && spAction != sqlsplit.SavepointNone {
		switch spAction {
		case sqlsplit.SavepointCreate:
			if prevState == dto.SessionAliveIdle {
				ts.state = dto.SessionAliveInTx
				ts.sqliteOuterSavepoint = true
			}
			ts.pushSavepointLocked(spName)
		case sqlsplit.SavepointRelease:
			ts.releaseSavepointLocked(spName)
			if ts.sqliteOuterSavepoint && len(ts.pendingTxFrames) <= 1 {
				committedDDLs = append(committedDDLs, ts.drainPendingTxDDLLocked()...)
				ts.state = dto.SessionAliveIdle
				ts.sqliteOuterSavepoint = false
			}
		case sqlsplit.SavepointRollbackTo:
			ts.rollbackToSavepointLocked(spName)
		}
	} else {
		switch stmt.Kind {
		case sqlsplit.KindBegin:
			ts.state = dto.SessionAliveInTx
			ts.sqliteOuterSavepoint = false
			if dialect == dto.EnginePostgres && prevState == dto.SessionAliveIdle {
				ts.txBeforeFirstQuery = true
			}
		case sqlsplit.KindCommit:
			if pgServerRolledBack {
				ts.pendingTxFrames = nil
			} else {
				committedDDLs = append(committedDDLs, ts.drainPendingTxDDLLocked()...)
			}
			ts.sqliteOuterSavepoint = false
			if stmt.StartsNextTx && (dialect != dto.EnginePostgres || prevState == dto.SessionAliveInTx || prevState == dto.SessionAliveFailedTx) {
				ts.state = dto.SessionAliveInTx
				if dialect == dto.EnginePostgres {
					ts.txBeforeFirstQuery = true
					ts.currentSchema = ""
					ts.currentSchemaKnown = false
					ts.currentSearchPath = ""
					ts.contextVersion = ts.mgr.nextContextVersion()
				}
			} else {
				ts.state = dto.SessionAliveIdle
				ts.txBeforeFirstQuery = false
			}
		case sqlsplit.KindRollback:
			ts.pendingTxFrames = nil
			ts.sqliteOuterSavepoint = false
			if stmt.StartsNextTx && (dialect != dto.EnginePostgres || prevState == dto.SessionAliveInTx || prevState == dto.SessionAliveFailedTx) {
				ts.state = dto.SessionAliveInTx
				if dialect == dto.EnginePostgres {
					ts.txBeforeFirstQuery = true
					ts.currentSchema = ""
					ts.currentSchemaKnown = false
					ts.currentSearchPath = ""
					ts.contextVersion = ts.mgr.nextContextVersion()
				}
			} else {
				ts.state = dto.SessionAliveIdle
				ts.txBeforeFirstQuery = false
			}
		case sqlsplit.KindRollbackToSavepoint:
			if spAction == sqlsplit.SavepointRollbackTo {
				ts.rollbackToSavepointLocked(spName)
			}
			// Savepoint rollback keeps the outer transaction open and recovers PG FailedTx back to InTx.
			if ts.state == dto.SessionAliveFailedTx {
				ts.state = dto.SessionAliveInTx
			}
		case sqlsplit.KindDDL:
			if !caps.DDLTransactional && ts.state == dto.SessionAliveInTx {
				committedDDLs = append(committedDDLs, ts.drainPendingTxDDLLocked()...)
				ts.state = dto.SessionAliveIdle
			}
		case sqlsplit.KindUse:
			_, hasProto := execConn.(driver.ProtocolDatabaseTracker)
			_, hasLiveDB := execConn.(driver.LiveDatabaseInspector)
			if !hasProto && !hasLiveDB {
				if db := sqlsplit.ExtractUseDatabase(stmt.Text); db != "" && db != ts.currentDB {
					ts.currentDB = db
					ts.currentDBKnown = true
					ts.contextVersion = ts.mgr.nextContextVersion()
				}
			}
		default:
			switch spAction {
			case sqlsplit.SavepointCreate:
				ts.pushSavepointLocked(spName)
			case sqlsplit.SavepointRelease:
				ts.releaseSavepointLocked(spName)
			case sqlsplit.SavepointRollbackTo:
				ts.rollbackToSavepointLocked(spName)
			}
		}
	}

	if rolledBackOnServer && dialect == dto.EngineSQLite && ts.state == dto.SessionAliveInTx {
		ts.state = dto.SessionAliveIdle
		ts.sqliteOuterSavepoint = false
		ts.pendingTxFrames = nil
	}

	if ts.state != prevState {
		ts.sessionEpoch = ts.mgr.nextSessionEpoch()
	}

	// Sync current database for MySQL/MariaDB WITHOUT issuing synthetic SELECT DATABASE() queries
	// whenever ProtocolDatabaseTracker (CLIENT_SESSION_TRACK) is active and trusted (preserving
	// ROW_COUNT(), LAST_INSERT_ID(), FOUND_ROWS(), and warnings verbatim).
	var (
		shouldProbeDB bool
		postErr       *dto.AppError
	)
	if pdt, hasProto := execConn.(driver.ProtocolDatabaseTracker); hasProto {
		pstate := pdt.ProtocolDatabaseState()
		if pstate.Trusted && pstate.Known {
			if stmt.Kind == sqlsplit.KindUse && pstate.Seq == beforeProtoSeq {
				// Even USE to the same DB emits SESSION_TRACK_SCHEMA on MySQL 8.4 & MariaDB 11.4+;
				// if KindUse completed without a schema-track packet, fail closed rather than assuming old DB.
				ts.currentDB = ""
				ts.currentDBKnown = false
				ts.contextVersion = ts.mgr.nextContextVersion()
				info := ts.infoLocked()
				postErr = &dto.AppError{
					Code:         dto.ErrPlanInvalidated,
					Message:      "切库语句已执行，但未收到协议层当前数据库确认，已作废旧上下文并暂停后续 SQL；请在工具栏重新切换数据库或重新连接",
					RetrySafe:    false,
					Session:      info.SessionState,
					SessionEpoch: info.SessionEpoch,
				}
			} else if !ts.currentDBKnown || ts.currentDB != pstate.Database {
				ts.currentDB = pstate.Database
				ts.currentDBKnown = true
				ts.contextVersion = ts.mgr.nextContextVersion()
			}
		} else {
			// Protocol tracking is unavailable or was turned off (e.g. SET SESSION session_track_schema = OFF
			// or session_track_system_variables changed): preserve this statement's own result if it is not
			// a DB-changing statement, while IMMEDIATELY invalidating DB context so neither the next statement
			// in the same batch nor any subsequent request (even plain SELECT) can execute before recovery.
			ts.currentDB = ""
			ts.currentDBKnown = false
			ts.contextVersion = ts.mgr.nextContextVersion()
			if stmt.Kind == sqlsplit.KindUse || ddl.IsDropDB {
				info := ts.infoLocked()
				postErr = &dto.AppError{
					Code:         dto.ErrPlanInvalidated,
					Message:      "当前会话未启用协议层数据库状态跟踪 (session_track_schema)，无法在不干扰会话状态的前提下核实切库或删库结果，已作废旧上下文并暂停后续 SQL；请在工具栏重新切换数据库或重新连接",
					RetrySafe:    false,
					Session:      info.SessionState,
					SessionEpoch: info.SessionEpoch,
				}
			}
		}
	} else if _, hasLiveDB := execConn.(driver.LiveDatabaseInspector); hasLiveDB {
		// Non-protocol LiveDatabaseInspector fallback (only on USE / DROP DATABASE, never after CALL).
		if stmt.Kind == sqlsplit.KindUse || ddl.IsDropDB {
			shouldProbeDB = true
		}
	}

	// Determine whether PG live current_schema() probing must be deferred so a new transaction's
	// first snapshot is never stolen before the user runs SET TRANSACTION or their first query.
	// Only statements positively confirmed to acquire a PG snapshot clear txBeforeFirstQuery.
	shouldProbeSchema := false
	if dialect == dto.EnginePostgres {
		if ts.state == dto.SessionAliveIdle {
			ts.txBeforeFirstQuery = false
			shouldProbeSchema = true
		} else if ts.state == dto.SessionAliveInTx {
			if ts.txBeforeFirstQuery {
				if pgStatementDefinitelyTakesSnapshot(stmt) {
					ts.txBeforeFirstQuery = false
					shouldProbeSchema = true
				} else if !pgPreSnapshotPreservesSearchPath(stmt, spAction, ddl) {
					// Always advance contextVersion even when already in unknown state (e.g. a 2nd SET LOCAL
					// search_path before first query) so any prior version or confirm context is invalidated.
					ts.currentSchema = ""
					ts.currentSchemaKnown = false
					ts.currentSearchPath = ""
					ts.contextVersion = ts.mgr.nextContextVersion()
				}
			} else {
				shouldProbeSchema = true
			}
		}
	}
	ts.stateMu.Unlock()

	if shouldProbeDB {
		if perr := ts.syncLiveDatabaseLocked(ctx, execConn); perr != nil {
			postErr = perr
		}
	}
	if shouldProbeSchema {
		ts.syncLiveSchemaLocked(ctx, execConn)
	}

	// Scope and record/publish DDL atomically under execMu. Never rely solely on post-DDL
	// search_path to attribute an unqualified target (a DDL such as CREATE TABLE report AS SELECT
	// set_config('search_path', 'public', false) resolves its target under the pre-DDL path while
	// leaving a different post-DDL path). Require pre-DDL single-schema proof AND no search_path
	// change across the statement; otherwise mark SchemaUnknown=true for database-wide refresh.
	if ddl.Scope != sqlsplit.DDLScopeNone {
		ts.stateMu.Lock()
		if ts.conn == execConn && ts.state != dto.SessionLost && ts.state != dto.SessionCommitUnknown {
			scoped := ddl
			_, hasPathInspector := execConn.(driver.LiveSearchPathInspector)
			preSingleSchemaOK := dialect == dto.EnginePostgres &&
				pgUnqualifiedDDLSchemaUnambiguous(preSchema, preSchemaKnown, preSearchPath, hasPathInspector)
			singleSchemaOK := preSingleSchemaOK &&
				ts.currentSchemaKnown &&
				ts.currentSchema == preSchema &&
				ts.currentSearchPath == preSearchPath
			if scoped.TargetDB == "" {
				scoped.TargetDB = ts.currentDB
			}
			if scoped.TargetSchema == "" && !scoped.SchemaUnknown && dialect == dto.EnginePostgres {
				if singleSchemaOK {
					scoped.TargetSchema = preSchema
				} else if scoped.Scope == sqlsplit.DDLScopeObject {
					scoped.SchemaUnknown = true
				}
			}
			if len(scoped.ExtraObjects) > 0 {
				extras := make([]sqlsplit.DDLObjectTarget, len(scoped.ExtraObjects))
				copy(extras, scoped.ExtraObjects)
				for i := range extras {
					if extras[i].DB == "" {
						extras[i].DB = ts.currentDB
					}
					if extras[i].Schema == "" && !extras[i].SchemaUnknown && dialect == dto.EnginePostgres {
						if singleSchemaOK {
							extras[i].Schema = preSchema
						} else if scoped.Scope == sqlsplit.DDLScopeObject {
							extras[i].SchemaUnknown = true
						}
					}
				}
				scoped.ExtraObjects = extras
			}
			if ts.state == dto.SessionAliveInTx && caps.DDLTransactional {
				if len(ts.pendingTxFrames) == 0 {
					ts.pendingTxFrames = append(ts.pendingTxFrames, txDDLFrame{})
				}
				top := &ts.pendingTxFrames[len(ts.pendingTxFrames)-1]
				top.ddls = append(top.ddls, scoped)
			} else {
				committedDDLs = append(committedDDLs, scoped)
			}
		}
		ts.stateMu.Unlock()
	}

	return committedDDLs, postErr
}

// CancelExecution attempts graceful server-side cancellation for one specific execID.
func (ts *TabSession) CancelExecution(ctx context.Context, execID string) dto.CancelExecutionResponse {
	ts.stateMu.Lock()
	if ts.activeExecID == "" || ts.activeExecID != execID || ts.conn == nil {
		st := ts.state
		ep := ts.sessionEpoch
		ts.stateMu.Unlock()
		return dto.CancelExecutionResponse{
			TabID:        ts.tabID,
			ExecID:       execID,
			Status:       "noop",
			SessionState: st,
			SessionEpoch: ep,
			Message:      "目标语句已结束，忽略迟到的取消请求",
		}
	}
	if !ts.execDispatched {
		// Statement was accepted by ExecuteStatement but has not crossed the dispatch-boundary
		// lock yet: mark it canceled locally without sending a server-side cancel so an async
		// CancelRequest cannot invalidate or close a live session/open transaction.
		ts.cancelSent = true
		ts.cancelConfirmed = true
		st := ts.state
		ep := ts.sessionEpoch
		ts.stateMu.Unlock()
		return dto.CancelExecutionResponse{
			TabID:        ts.tabID,
			ExecID:       execID,
			Status:       "canceled",
			SessionState: st,
			SessionEpoch: ep,
			Message:      "语句在派发前已取消，原会话保持存活",
		}
	}

	targetConn := ts.conn
	canceler, ok := targetConn.(driver.ExecutionCanceler)
	if !ok {
		// Driver has no graceful server-side cancel (e.g. Oracle Read-Only Query Edition):
		// atomically verify this exact execID under the single stateMu lock, transition to
		// SessionLost, and close the physical connection so any blocked read/fetch/rollback
		// wakes immediately without leaving cancelSent/inFlightCancels behind on noop.
		ts.cancelSent = true
		ts.cancelFailed = true
		old, st, ep := ts.transitionToLostLocked(ts.inFlightMayCommit)
		ts.stateMu.Unlock()
		if old != nil {
			_ = old.Close()
		}
		ts.mgr.emitStateChanged(dto.SessionStateEvent{
			TabID:        ts.tabID,
			ConnectionID: ts.connID,
			SessionState: st,
			SessionEpoch: ep,
		})
		return dto.CancelExecutionResponse{
			TabID:        ts.tabID,
			ExecID:       execID,
			Status:       "session_lost",
			SessionState: st,
			SessionEpoch: ep,
			Message:      "已中断当前语句并断开该标签物理会话，请显式重新连接",
		}
	}

	db := ts.currentDB
	ts.inFlightCancels++
	ts.cancelSent = true
	if ts.cancelDoneCh == nil {
		ts.cancelDoneCh = make(chan struct{})
	}
	ts.stateMu.Unlock()

	defer func() {
		ts.stateMu.Lock()
		ts.inFlightCancels--
		if ts.inFlightCancels == 0 && ts.cancelDoneCh != nil {
			close(ts.cancelDoneCh)
			ts.cancelDoneCh = nil
		}
		ts.stateMu.Unlock()
	}()

	markCancelFailed := func(msg string) dto.CancelExecutionResponse {
		ts.stateMu.Lock()
		ts.cancelFailed = true
		st := dto.SessionLost
		if ts.state == dto.SessionCommitUnknown {
			st = dto.SessionCommitUnknown
		}
		ep := ts.sessionEpoch
		ts.stateMu.Unlock()
		return dto.CancelExecutionResponse{
			TabID:        ts.tabID,
			ExecID:       execID,
			Status:       "session_lost",
			SessionState: st,
			SessionEpoch: ep,
			Message:      msg,
		}
	}

	cancelCtx, cancelTimeout := context.WithTimeout(ctx, 4*time.Second)
	defer cancelTimeout()

	var ctrlConn driver.Conn
	releaseCtrl := func(bool) {}
	if targetConn.Dialect() != dto.EngineSQLite {
		var err error
		ctrlConn, releaseCtrl, err = ts.mgr.AcquireBypassControlConn(cancelCtx, ts.connID, db)
		if err != nil {
			return markCancelFailed("无法建立旁路取消连接，原会话已停止复用")
		}
	}

	confirmed, cancelErr := canceler.CancelInFlight(cancelCtx, ctrlConn)
	releaseCtrl(cancelErr != nil)

	if cancelErr != nil {
		return markCancelFailed("取消指令发送失败，无法确认原会话安全，已停止复用")
	}

	if confirmed {
		ts.stateMu.Lock()
		ts.cancelConfirmed = true
		st := ts.state
		ep := ts.sessionEpoch
		ts.stateMu.Unlock()
		return dto.CancelExecutionResponse{
			TabID:        ts.tabID,
			ExecID:       execID,
			Status:       "canceled",
			SessionState: st,
			SessionEpoch: ep,
			Message:      "已通过旁路通道取消当前语句，原会话保持存活",
		}
	}

	// Async protocol cancel sent without server ACK (e.g., PostgreSQL CancelRequest).
	// If query A exits with ErrStatementCanceled, connection remains alive; if A finished naturally,
	// finishExecutionAndDrainCancelFence will close the connection and mark SessionLost.
	st, ep := ts.snapshotState()
	return dto.CancelExecutionResponse{
		TabID:        ts.tabID,
		ExecID:       execID,
		Status:       "canceled",
		SessionState: st,
		SessionEpoch: ep,
		Message:      "已发送服务端取消信号，正在等待语句状态确认",
	}
}

// ForceAbort explicitly tears down the physical connection when a query is unresponsive,
// transitioning the tab into SessionLost — NEVER downgrading SessionCommitUnknown.
func (ts *TabSession) ForceAbort() dto.TabSessionInfo {
	ts.stateMu.Lock()
	old, st, ep := ts.transitionToLostLocked(ts.inFlightMayCommit)
	info := ts.infoLocked()
	ts.stateMu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	ts.mgr.emitStateChanged(dto.SessionStateEvent{
		TabID:        ts.tabID,
		ConnectionID: ts.connID,
		SessionState: st,
		SessionEpoch: ep,
	})
	return info
}

func (ts *TabSession) Close() error {
	ts.stateMu.Lock()
	ts.closed = true
	cancelDial := ts.dialCancel
	ts.dialCancel = nil
	old, _, _ := ts.transitionToLostLocked(false)
	ts.stateMu.Unlock()
	if cancelDial != nil {
		cancelDial()
	}
	if old != nil {
		return old.Close()
	}
	return nil
}

func toSplitDialect(engine dto.EngineType) sqlsplit.Dialect {
	switch engine {
	case dto.EnginePostgres:
		return sqlsplit.DialectPostgres
	case dto.EngineSQLite:
		return sqlsplit.DialectSQLite
	case dto.EngineOracle:
		return sqlsplit.DialectOracle
	default:
		return sqlsplit.DialectMySQL
	}
}
