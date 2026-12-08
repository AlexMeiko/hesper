// Package oracle opens a single password-authenticated Oracle PDB session for
// read-only catalog inspection, parameterized table browsing, schema switching,
// and restricted read-only SELECT execution.
package oracle

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	sqldriver "database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	go_ora "github.com/sijms/go-ora/v3"
	"github.com/sijms/go-ora/v3/network"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

const engine = dto.EngineOracle

var errRedirect = errors.New("Oracle listener requested another dial")

type Opener struct {
	dial dialFunc
}

func NewOpener() *Opener { return &Opener{} }

func (*Opener) Type() dto.EngineType { return engine }

func connectURL(cfg driver.ResolvedConfig) (url.URL, time.Duration, error) {
	if cfg.Engine != "" && cfg.Engine != engine {
		return url.URL{}, 0, dto.NewAppError(dto.ErrInvalidArgument, "连接配置与 Oracle 驱动不匹配", "")
	}
	p := dto.ConnectionParams{Host: cfg.Host, Port: cfg.Port, DefaultDatabase: cfg.Database, Username: cfg.Username, TLS: cfg.TLS, ConnectTimeoutS: cfg.TimeoutSec}
	if err := driver.NormalizeOracleParams(&p); err != nil {
		return url.URL{}, 0, err
	}
	if cfg.Password == "" {
		return url.URL{}, 0, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 普通密码认证需要密码", "")
	}
	if cfg.TunnelGen != 0 && cfg.DialContext == nil {
		return url.URL{}, 0, dto.NewAppError(dto.ErrInvalidArgument, "SSH 隧道配置缺少隧道拨号器", "")
	}
	timeout := time.Duration(cfg.TimeoutSec) * time.Second
	if timeout == 0 {
		timeout = 10 * time.Second
	}
	q := url.Values{
		// Negotiate each physical session independently of the process-wide cookie.
		"FAST LOGIN": {"FALSE"},
		// Catalogs return text. Skip go-ora's timezone probe against an
		// unqualified DUAL that could resolve to an application view.
		"SERVER LOCATION": {"UTC"},
	}
	if p.TLS.Mode == "verify-full" {
		q.Set("SSL", "enable")
		q.Set("SSL VERIFY", "true")
	}
	return url.URL{
		Scheme:   "oracle",
		User:     url.UserPassword(cfg.Username, cfg.Password),
		Host:     net.JoinHostPort(p.Host, strconv.Itoa(p.Port)),
		Path:     "/" + cfg.Database,
		RawQuery: q.Encode(),
	}, timeout, nil
}

func oracleTransportMode(tlsMode string, mTLS bool, viaSSH bool) string {
	base := "TCP"
	if tlsMode == "verify-full" {
		if mTLS {
			base = "TCPS (mTLS)"
		} else {
			base = "TCPS (verify-full)"
		}
	}
	if viaSSH {
		return "SSH+" + base
	}
	return base
}

func buildOracleTLSConfig(cfg dto.TLSConfig, serverHost string) (*tls.Config, error) {
	mode := driver.NormalizeTLSMode(cfg.Mode)
	if mode == "disable" {
		return nil, nil
	}
	if mode != "verify-full" {
		return nil, dto.NewAppError(
			dto.ErrUnsupported,
			fmt.Sprintf("Oracle 暂不支持 TLS %s 模式，仅支持 disable (TCP) 或 verify-full (TCPS)", mode),
			"supported Oracle TLS modes: disable, verify-full",
		)
	}
	if strings.TrimSpace(serverHost) == "" {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 监听地址无效", "")
	}
	built, err := driver.BuildTLSConfig(cfg, serverHost)
	if err != nil {
		return nil, err
	}
	// Always return a fresh per-connection clone with ServerName strictly pinned to
	// the configured Oracle DB host (go-ora/v3 mutates TLSConfig.ServerName in place
	// inside network.Session.negotiate).
	cloned := built.Clone()
	cloned.ServerName = serverHost
	cloned.InsecureSkipVerify = false
	if cloned.MinVersion < tls.VersionTLS12 {
		cloned.MinVersion = tls.VersionTLS12
	}
	return cloned, nil
}

// Identity records the server's answers. Service is independent of the
// caller's configured route, which may have a different spelling.
type Identity struct {
	Product, Version          string
	Service, PDB, ContainerID string
	DatabaseUniqueName        string
	SessionUser, Schema       string
	Instance, SID             string
}

const identitySQL = `SELECT p.product, p.version_full,
	SYS_CONTEXT('USERENV', 'SERVICE_NAME'), SYS_CONTEXT('USERENV', 'CON_NAME'),
	SYS_CONTEXT('USERENV', 'CON_ID'), SYS_CONTEXT('USERENV', 'DB_UNIQUE_NAME'),
	SYS_CONTEXT('USERENV', 'SESSION_USER'), SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA'),
	SYS_CONTEXT('USERENV', 'INSTANCE'), SYS_CONTEXT('USERENV', 'SID'),
	SYS_CONTEXT('USERENV', 'ISDBA')
	FROM SYS.PRODUCT_COMPONENT_VERSION p
	WHERE p.product LIKE 'Oracle Database%' OR p.product LIKE 'Oracle AI Database%'`

// Conn owns exactly one physical session. active serializes go-ora calls. A
// canceler only touches the underlying net.Conn, which is safe to close while
// the sole driver caller is performing the handshake, fetch, or logoff.
type Conn struct {
	active           chan struct{}
	wire             atomic.Pointer[driver.TrackedConn]
	closed           atomic.Bool
	closeOnce        sync.Once
	closeErr         error
	db               *sql.DB
	session          *sql.Conn
	exportTx         *sql.Tx
	importTx         *sql.Tx
	importTxExplicit bool
	importTxDirty    bool
	idMu             sync.RWMutex
	identity         Identity
	route            string
	transportMode    string
	readOnly         bool
}

type dialFunc func(context.Context, string, string) (net.Conn, error)

func (f dialFunc) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return f(ctx, network, address)
}

// attachClientCertObserver replaces static tlsCfg.Certificates with a
// GetClientCertificate callback that preserves crypto/tls's native
// cri.SupportsCertificate selection and records whether a client certificate
// was actually presented in response to a server CertificateRequest.
// Note: a TLS client cannot observe a server's internal verification policy,
// only that the server requested a client certificate and accepted our
// Certificate+CertificateVerify without a TLS alert.
func attachClientCertObserver(tlsCfg *tls.Config, clientCertSent *atomic.Bool) {
	if tlsCfg == nil || len(tlsCfg.Certificates) == 0 {
		return
	}
	certs := append([]tls.Certificate(nil), tlsCfg.Certificates...)
	tlsCfg.Certificates = nil
	tlsCfg.GetClientCertificate = func(cri *tls.CertificateRequestInfo) (*tls.Certificate, error) {
		for i := range certs {
			certCopy := certs[i]
			if cri != nil && cri.SupportsCertificate(&certCopy) != nil {
				continue
			}
			if clientCertSent != nil {
				clientCertSent.Store(true)
			}
			return &certCopy, nil
		}
		return new(tls.Certificate), nil
	}
}

func (o *Opener) Open(ctx context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	u, timeout, err := connectURL(cfg)
	if err != nil {
		return nil, err
	}
	serverHost, _, err := net.SplitHostPort(u.Host)
	if err != nil {
		return nil, dto.NewAppError(dto.ErrInvalidArgument, "Oracle 监听地址无效", "")
	}
	tlsCfg, err := buildOracleTLSConfig(cfg.TLS, serverHost)
	if err != nil {
		return nil, classify(err, true)
	}
	tlsMode := driver.NormalizeTLSMode(cfg.TLS.Mode)
	viaSSH := cfg.DialContext != nil || cfg.TunnelGen != 0
	var clientCertSent atomic.Bool
	attachClientCertObserver(tlsCfg, &clientCertSent)

	openCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c := &Conn{
		route:         cfg.Database,
		transportMode: oracleTransportMode(tlsMode, false, viaSSH),
		readOnly:      cfg.ReadOnly,
		active:        make(chan struct{}, 1),
	}
	connector := go_ora.NewConnector(u.String()).(*go_ora.OracleConnector)
	if tlsCfg != nil {
		connector.WithTLSConfig(tlsCfg.Clone())
	}
	dial := cfg.DialContext
	if dial == nil {
		dial = o.dial
	}
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	var dialed atomic.Bool
	connector.Dialer(dialFunc(func(_ context.Context, network, address string) (net.Conn, error) {
		// go-ora follows listener redirects by calling Connect/DialContext
		// again, including when the advertised address is unchanged.
		if network != "tcp" || address != u.Host || !dialed.CompareAndSwap(false, true) {
			return nil, errRedirect
		}
		sock, err := dial(openCtx, network, address)
		if err != nil {
			return nil, err
		}
		tracked := driver.NewTrackedConn(sock)
		c.wire.Store(tracked)
		if c.closed.Load() {
			_ = tracked.Close()
			return nil, net.ErrClosed
		}
		return tracked, nil
	}))
	c.db = sql.OpenDB(connector)
	c.db.SetMaxOpenConns(1)
	c.db.SetMaxIdleConns(0)
	err = c.withInterrupt(openCtx, func() error {
		// Own interruption via the socket. go-ora's context watcher can
		// issue a late Break and does not cover every network fetch.
		physicalCtx := context.WithoutCancel(openCtx)
		var connectErr error
		c.session, connectErr = c.db.Conn(physicalCtx)
		if connectErr != nil {
			return connectErr
		}
		return c.readIdentity(physicalCtx)
	})
	if err != nil {
		c.AbortInFlight()
		_ = c.Close()
		return nil, classify(err, true)
	}
	c.transportMode = oracleTransportMode(tlsMode, clientCertSent.Load(), viaSSH)
	c.ResetWireTracker()
	return c, nil
}

// validateOracleContainer ensures the target Oracle session is a business database:
// either a Non-CDB instance (CON_ID=0) or a user PDB (CON_ID>=3), while strictly
// rejecting CDB$ROOT (CON_ID=1), PDB$SEED (CON_ID=2), and invalid/negative IDs.
func validateOracleContainer(conID, conName string) error {
	conID = strings.TrimSpace(conID)
	conName = strings.TrimSpace(conName)
	container, err := strconv.Atoi(conID)
	if err != nil || container < 0 {
		return dto.NewAppError(dto.ErrUnsupported, "无法核实 Oracle 容器身份，已拒绝操作", "")
	}
	if container == 1 || strings.EqualFold(conName, "CDB$ROOT") {
		return dto.NewAppError(dto.ErrUnsupported, "不支持连接 Oracle 根容器 CDB$ROOT，请改填业务 PDB 的 Service Name", "")
	}
	if container == 2 || strings.EqualFold(conName, "PDB$SEED") {
		return dto.NewAppError(dto.ErrUnsupported, "不支持连接 Oracle 种子容器 PDB$SEED，请改填业务 PDB 的 Service Name", "")
	}
	return nil
}

func (c *Conn) readIdentity(ctx context.Context) (err error) {
	rows, err := c.session.QueryContext(ctx, identitySQL)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return err
		}
		return dto.NewAppError(dto.ErrUnsupported, "无法确定 Oracle 数据库版本", "")
	}
	id := &c.identity
	var (
		product, version, service, pdb, containerID, dbUnique, sessUser, schema, instance, sid, isDBA sql.NullString
	)
	if err := rows.Scan(&product, &version, &service, &pdb, &containerID,
		&dbUnique, &sessUser, &schema, &instance, &sid, &isDBA); err != nil {
		return err
	}
	if rows.Next() {
		return dto.NewAppError(dto.ErrUnsupported, "Oracle 返回了多个产品版本，无法确定目标", "")
	}
	if err := rows.Err(); err != nil {
		return err
	}
	id.Product = strings.TrimSpace(product.String)
	id.Version = strings.TrimSpace(version.String)
	id.Service = strings.TrimSpace(service.String)
	id.PDB = strings.TrimSpace(pdb.String)
	id.ContainerID = strings.TrimSpace(containerID.String)
	id.DatabaseUniqueName = strings.TrimSpace(dbUnique.String)
	id.SessionUser = sessUser.String
	id.Schema = schema.String
	id.Instance = strings.TrimSpace(instance.String)
	id.SID = strings.TrimSpace(sid.String)
	isDBAVal := strings.TrimSpace(isDBA.String)

	if strings.EqualFold(strings.TrimSpace(id.SessionUser), "SYS") || !strings.EqualFold(isDBAVal, "FALSE") {
		return dto.NewAppError(dto.ErrUnsupported, "Oracle 连接不支持 SYS 账号或 SYSDBA 等特权身份，请改用普通业务账号", "")
	}
	if err := validateOracleContainer(id.ContainerID, id.PDB); err != nil {
		return err
	}
	if id.Version == "" || id.Service == "" || id.PDB == "" || id.DatabaseUniqueName == "" || id.SessionUser == "" || id.Schema == "" || id.Instance == "" || id.SID == "" {
		return dto.NewAppError(dto.ErrUnsupported, "Oracle 返回的会话身份不完整", "")
	}
	return nil
}

func (c *Conn) withInterrupt(ctx context.Context, run func() error) error {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		c.AbortInFlight()
		close(done)
	})
	err := run()
	if !stop() {
		<-done
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		c.AbortInFlight()
		return ctxErr
	}
	return err
}

func (c *Conn) Identity() Identity {
	c.idMu.RLock()
	defer c.idMu.RUnlock()
	return c.identity
}

func (c *Conn) currentSchema() string {
	c.idMu.RLock()
	defer c.idMu.RUnlock()
	return c.identity.Schema
}

func (c *Conn) setCurrentSchema(schema string) {
	c.idMu.Lock()
	c.identity.Schema = schema
	c.idMu.Unlock()
}

func (c *Conn) ServerFact(ctx context.Context) (driver.ServerFact, error) {
	if err := ctx.Err(); err != nil {
		return driver.ServerFact{}, err
	}
	if c.closed.Load() {
		return driver.ServerFact{}, classify(net.ErrClosed, false)
	}
	id := c.Identity()
	mode := c.transportMode
	if mode == "" {
		mode = "TCP"
	}
	return driver.ServerFact{
		DetectedType:  engine,
		ServerVersion: id.Version,
		CurrentDB:     c.route,
		CurrentSchema: id.Schema,
		ServerConnID:  id.Instance + "/" + id.SID,
		ServerService: id.Service,
		ServerPDB:     id.PDB,
		TransportMode: mode,
	}, nil
}

// beginReadOnlyTx starts a default go-ora transaction and immediately executes
// SET TRANSACTION READ ONLY as its first statement. Caller must already own c.active.
func (c *Conn) beginReadOnlyTx(ctx context.Context) (*sql.Tx, error) {
	tx, err := c.session.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, "SET TRANSACTION READ ONLY"); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			c.AbortInFlight()
		}
		return nil, err
	}
	return tx, nil
}

// rollbackReadOnlyTx ends a read-only transaction and aborts the physical socket if
// rollback fails while the session is still open so no dirty transaction leaks.
// When rollback discards the physical connection, it returns ErrSessionLost.
func (c *Conn) rollbackReadOnlyTx(tx *sql.Tx) error {
	if tx == nil {
		return nil
	}
	err := tx.Rollback()
	if err != nil && !errors.Is(err, sql.ErrTxDone) {
		c.AbortInFlight()
		appErr := classify(err, false)
		if appErr.Code != dto.ErrSessionLost {
			return classify(net.ErrClosed, false)
		}
		return appErr
	}
	return nil
}

func (c *Conn) use(ctx context.Context, run func(context.Context) error) error {
	select {
	case c.active <- struct{}{}:
		defer func() { <-c.active }()
	case <-ctx.Done():
		return dto.NewAppError(dto.ErrStatementCanceled, "Oracle 操作尚未发出", "").WithCause(ctx.Err())
	}
	if c.closed.Load() {
		return classify(net.ErrClosed, false)
	}
	if err := ctx.Err(); err != nil {
		return dto.NewAppError(dto.ErrStatementCanceled, "Oracle 操作尚未发出", "").WithCause(err)
	}
	err := c.withInterrupt(ctx, func() error { return run(context.WithoutCancel(ctx)) })
	if err == nil {
		return nil
	}
	appErr := classify(err, false)
	if c.closed.Load() && appErr.Code != dto.ErrSessionLost {
		return classify(net.ErrClosed, false)
	}
	if appErr.Code == dto.ErrSessionLost {
		c.AbortInFlight()
	}
	return appErr
}

func (c *Conn) Ping(ctx context.Context) error { return c.use(ctx, c.session.PingContext) }

func (c *Conn) cutWire() {
	if w := c.wire.Load(); w != nil {
		_ = w.Close()
	}
}

func (c *Conn) AbortInFlight() {
	c.closed.Store(true)
	c.cutWire()
}

func (c *Conn) Close() error {
	c.closeOnce.Do(func() {
		interrupted := c.closed.Swap(true)
		select {
		case c.active <- struct{}{}:
		default:
			interrupted = true
			c.cutWire()
			c.active <- struct{}{}
		}
		defer func() { <-c.active }()
		timeout := time.AfterFunc(2*time.Second, c.cutWire)
		defer timeout.Stop()
		var err error
		if c.exportTx != nil {
			_ = c.exportTx.Rollback()
			c.exportTx = nil
		}
		if c.importTx != nil {
			_ = c.importTx.Rollback()
			c.importTx = nil
			c.importTxExplicit = false
			c.importTxDirty = false
		}
		if c.session != nil {
			err = c.session.Close()
		}
		if c.db != nil {
			err = errors.Join(err, c.db.Close())
		}
		c.cutWire()
		if err != nil && !interrupted {
			c.closeErr = classify(err, false)
		}
	})
	return c.closeErr
}

func (*Conn) Dialect() dto.EngineType { return engine }
func (*Conn) Capabilities(string) dto.Capabilities {
	return dto.Capabilities{
		ViewDefinitionsOnly:        false,
		FixedDatabase:              true,
		ViewsDefinitionOnly:        false,
		RestrictedReadOnlyQuery:    true,
		HasDatabases:               true,
		HasSchemas:                 true,
		SwitchDBReconnects:         false,
		SupportsCancel:             false,
		SupportsViews:              true,
		SupportsMatViews:           true,
		SupportsRoutines:           false,
		SupportsTriggers:           false,
		SupportsSequences:          true,
		SupportsSavepoint:          false,
		SupportsExplain:            false,
		DDLTransactional:           false,
		SupportsSingleStmtAlterAll: false,
	}
}
func (c *Conn) WriteSent() bool                               { return c.wire.Load().WriteSent() }
func (c *Conn) WriteSentWithoutResponse() bool                { return c.wire.Load().WriteSentWithoutResponse() }
func (c *Conn) ClassifyError(err error, _ bool) *dto.AppError { return classify(err, false) }
func (c *Conn) ResetWireTracker() {
	if wire := c.wire.Load(); wire != nil {
		wire.Reset()
	}
}

func classify(err error, opening bool) *dto.AppError {
	if err == nil {
		return nil
	}
	var appErr *dto.AppError
	if errors.As(err, &appErr) {
		return appErr
	}
	if errors.Is(err, errRedirect) {
		return dto.NewAppError(dto.ErrUnsupported, "Oracle 监听重定向或重复拨号不受支持", "")
	}
	code, msg := dto.ErrInternal, "Oracle 读取元数据失败"
	if opening {
		var hostErr x509.HostnameError
		if errors.As(err, &hostErr) {
			return dto.NewAppError(dto.ErrConnectionFailed, "Oracle TCPS 服务端证书主机名校验失败", "tls: hostname mismatch")
		}
		var unknownAuth x509.UnknownAuthorityError
		if errors.As(err, &unknownAuth) {
			return dto.NewAppError(dto.ErrConnectionFailed, "Oracle TCPS 服务端证书链不受信任 (CA 校验失败)", "tls: unknown authority")
		}
		var certInvalid x509.CertificateInvalidError
		if errors.As(err, &certInvalid) {
			return dto.NewAppError(dto.ErrConnectionFailed, "Oracle TCPS 服务端证书无效或已过期", "tls: certificate invalid")
		}
		var verifyErr *tls.CertificateVerificationError
		if errors.As(err, &verifyErr) {
			return dto.NewAppError(dto.ErrConnectionFailed, "Oracle TCPS 服务端证书校验失败", "tls: certificate verification failed")
		}
		var recErr tls.RecordHeaderError
		if errors.As(err, &recErr) {
			return dto.NewAppError(dto.ErrConnectionFailed, "Oracle TCPS TLS 握手失败，目标端口可能未启用 TCPS (拒绝降级为明文 TCP)", "tls: non-tls server response")
		}
		if alertErr, ok := extractRemoteTLSAlert(err); ok {
			alertMsg := "Oracle TCPS TLS 握手失败"
			// RFC 5246 / RFC 8446 certificate- and handshake-rejection TLS alert codes
			// (TLS 1.2 sends handshake_failure (40) when a required client cert is omitted).
			switch uint8(alertErr) {
			case 40, 42, 43, 44, 45, 46, 48, 116:
				alertMsg = "Oracle TCPS TLS 握手被服务端拒绝 (请检查客户端证书/私钥或服务端信任链)"
			}
			alertDetail := strings.TrimPrefix(alertErr.Error(), "tls: ")
			return dto.NewAppError(dto.ErrConnectionFailed, alertMsg, "tls: remote alert: "+alertDetail).WithCause(alertErr)
		}
		code, msg = dto.ErrConnectionFailed, "无法连接或识别 Oracle 数据库"
	} else {
		var opErr *net.OpError
		var alertErr tls.AlertError
		if errors.As(err, &opErr) || errors.As(err, &alertErr) || errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) ||
			errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, sqldriver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) ||
			errors.Is(err, network.ErrConnReset) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			code, msg = dto.ErrSessionLost, "Oracle 物理会话已断开"
		}
	}
	var dbErr *network.OracleError
	if errors.As(err, &dbErr) {
		if !opening && dbErr.Bad() {
			code, msg = dto.ErrSessionLost, "Oracle 物理会话已断开"
		}
		switch dbErr.ErrCode {
		case 1017, 28000, 28001:
			code, msg = dto.ErrAuthFailed, "Oracle 账号认证失败"
		case 12514, 12504:
			code, msg = dto.ErrConnectionFailed, "Oracle 监听器无法提供请求的 service"
		case 1013:
			code, msg = dto.ErrStatementCanceled, "Oracle 已确认中断当前操作"
		case 54:
			code, msg = dto.ErrConcurrencyConflict, "目标表或行当前被其他会话锁定，请稍后重试"
		case 1466:
			code, msg = dto.ErrConcurrencyConflict, "目标表定义刚发生变更 (ORA-01466)，只读快照暂不可读取，请稍后重试"
		case 60:
			code, msg = dto.ErrTxAborted, "Oracle 检测到死锁，当前事务已中止"
		case 2091, 2092:
			code, msg = dto.ErrTxAborted, "延迟约束校验失败，Oracle 已回滚当前事务"
		case 1:
			code, msg = dto.ErrInvalidArgument, "违反唯一约束，写入已被 Oracle 拒绝"
		case 1400, 1407:
			code, msg = dto.ErrInvalidArgument, "目标列不允许写入 NULL，操作已被 Oracle 拒绝"
		case 1438:
			code, msg = dto.ErrInvalidArgument, "数值精度或位数超出目标列定义范围"
		case 2290:
			code, msg = dto.ErrInvalidArgument, "违反 CHECK 约束，写入已被 Oracle 拒绝"
		case 2291, 2292, 2266, 2449:
			code, msg = dto.ErrInvalidArgument, "违反外键引用约束，操作已被 Oracle 拒绝"
		case 12899:
			code, msg = dto.ErrInvalidArgument, "字段值长度超出目标列最大允许长度"
		case 32795, 32796:
			code, msg = dto.ErrInvalidArgument, "GENERATED ALWAYS 标识列不可手动写入"
		case 54013, 54017:
			code, msg = dto.ErrInvalidArgument, "虚拟列不可手动写入"
		case 1456:
			code, msg = dto.ErrReadOnlyDenied, "Oracle 只读事务已拒绝写入操作"
		case 12081:
			code, msg = dto.ErrReadOnlyDenied, "目标 Oracle 表处于只读状态，已拒绝写入"
		case 1435:
			code, msg = dto.ErrNotFound, "指定的 Oracle Schema (owner) 不存在或当前账号不可见"
		case 1722, 1830, 1839, 1840, 1841, 1843, 1847, 1850, 1851, 1852, 1858, 1861:
			code, msg = dto.ErrInvalidArgument, "Oracle 字面量格式与目标列类型不兼容"
		case 31603, 942, 2289, 4043, 12003:
			code, msg = dto.ErrNotFound, "目标对象不存在或当前 Oracle 账号无权查看"
		case 20001:
			code, msg = dto.ErrUnsupported, "对象声明超过显示上限"
		case 900, 907, 911, 917, 920, 922, 923, 928, 933, 936, 947, 1756, 6550:
			code, msg = dto.ErrSQLSyntax, "Oracle SQL 或 PL/SQL 语法无效"
		case 955, 2264:
			code, msg = dto.ErrInvalidArgument, "目标对象或约束名称已存在，操作已被 Oracle 拒绝"
		case 2260, 2261:
			code, msg = dto.ErrInvalidArgument, "目标表已存在相同主键或唯一键定义，操作已被 Oracle 拒绝"
		case 1408, 2275:
			code, msg = dto.ErrInvalidArgument, "目标列组合上的索引或引用约束定义已存在，操作已被 Oracle 拒绝"
		case 1031:
			code, msg = dto.ErrUnsupported, "当前 Oracle 账号缺少执行此操作的权限"
		}
		// Credentials, raw descriptors and arbitrary server error text must
		// never escape through the message, detail or unwrapped error.
		return dto.NewAppError(code, msg, fmt.Sprintf("ORA-%05d", dbErr.ErrCode)).WithCause(network.NewOracleError(dbErr.ErrCode))
	}
	// go-ora TTC wire desynchronization leaves unread bytes in the TCP stream; treat as
	// ErrSessionLost so callers discard the physical connection instead of reusing a dirty session.
	if !opening && strings.Contains(err.Error(), "TTC error:") {
		return dto.NewAppError(dto.ErrSessionLost, "Oracle 协议响应解包异常，物理会话已断开", "ttc: protocol desync")
	}
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled, net.ErrClosed} {
		if errors.Is(err, cause) {
			return dto.NewAppError(code, msg, cause.Error()).WithCause(cause)
		}
	}
	return dto.NewAppError(code, msg, "")
}

// stdTLSAlertByText maps Go stdlib crypto/tls unexported alert.Error() strings
// back to typed RFC 5246/8446 tls.AlertError codes without ever reflecting
// arbitrary untrusted error text.
var stdTLSAlertByText = map[string]tls.AlertError{
	"tls: close notify":                    0,
	"tls: unexpected message":              10,
	"tls: bad record MAC":                  20,
	"tls: decryption failed":               21,
	"tls: record overflow":                 22,
	"tls: decompression failure":           30,
	"tls: handshake failure":               40,
	"tls: bad certificate":                 42,
	"tls: unsupported certificate":         43,
	"tls: revoked certificate":             44,
	"tls: expired certificate":             45,
	"tls: unknown certificate":             46,
	"tls: illegal parameter":               47,
	"tls: unknown certificate authority":   48,
	"tls: access denied":                   49,
	"tls: error decoding message":          50,
	"tls: error decrypting message":        51,
	"tls: export restriction":              60,
	"tls: protocol version not supported":  70,
	"tls: insufficient security level":     71,
	"tls: internal error":                  80,
	"tls: inappropriate fallback":          86,
	"tls: user canceled":                   90,
	"tls: no renegotiation":                100,
	"tls: missing extension":               109,
	"tls: unsupported extension":           110,
	"tls: certificate unobtainable":        111,
	"tls: unrecognized name":               112,
	"tls: bad certificate status response": 113,
	"tls: bad certificate hash value":      114,
	"tls: unknown PSK identity":            115,
	"tls: certificate required":            116,
	"tls: no application protocol":         120,
	"tls: encrypted client hello required": 121,
}

func extractRemoteTLSAlert(err error) (tls.AlertError, bool) {
	var alertErr tls.AlertError
	if errors.As(err, &alertErr) {
		return alertErr, true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "remote error" && opErr.Err != nil {
		text := opErr.Err.Error()
		if code, ok := stdTLSAlertByText[text]; ok {
			return code, true
		}
		if strings.HasPrefix(text, "tls: alert(") && strings.HasSuffix(text, ")") {
			rawNum := text[len("tls: alert(") : len(text)-1]
			if v, parseErr := strconv.ParseUint(rawNum, 10, 8); parseErr == nil {
				return tls.AlertError(v), true
			}
		}
	}
	return 0, false
}
