package service_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	_ "modernc.org/sqlite"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/repository"
	"hesper/internal/secret"
	"hesper/internal/service"
	"hesper/internal/session"
	"hesper/internal/tunnel"
)

func TestConnectionService_ErrorCharsetValidation(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	repo, err := repository.OpenLocalDB(filepath.Join(tmpDir, "app.db"))
	if err != nil {
		t.Fatalf("open local repo: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	svc := service.NewConnectionService(repo, secret.NewFileOnlyStore(tmpDir), nil, nil)

	// Invalid charset rejected by both SaveConnection and TestConnection.
	for _, bad := range []string{"GKB", "SQL_ASCII"} {
		req := dto.SaveConnectionRequest{
			Name:   "pg-bad",
			Driver: dto.EnginePostgres,
			Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, ErrorCharset: bad},
		}
		var ae *dto.AppError
		if _, err := svc.SaveConnection(ctx, req); !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
			t.Fatalf("SaveConnection(%q) err=%v, want ErrInvalidArgument", bad, err)
		}
		if res := svc.TestConnection(ctx, req); res.Success || res.Error == nil || res.Error.Code != dto.ErrInvalidArgument {
			t.Fatalf("TestConnection(%q) = %+v, want ErrInvalidArgument", bad, res)
		}
	}

	// Valid PG charset trimmed & persisted through ResolveConfig.
	pg, err := svc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "pg-ok",
		Driver: dto.EnginePostgres,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 5432, ErrorCharset: " GB2312 "},
	})
	if err != nil || pg.Params.ErrorCharset != "GB2312" {
		t.Fatalf("SaveConnection PG: err=%v charset=%q", err, pg.Params.ErrorCharset)
	}
	if cfg, err := svc.ResolveConfig(ctx, pg.ID, ""); err != nil || cfg.ErrorCharset != "GB2312" {
		t.Fatalf("ResolveConfig: err=%v charset=%q", err, cfg.ErrorCharset)
	}

	// Non-PostgreSQL drivers clear ErrorCharset instead of rejecting.
	my, err := svc.SaveConnection(ctx, dto.SaveConnectionRequest{
		Name:   "my-ok",
		Driver: dto.EngineMySQL,
		Params: dto.ConnectionParams{Host: "127.0.0.1", Port: 3306, ErrorCharset: "GKB"},
	})
	if err != nil || my.Params.ErrorCharset != "" {
		t.Fatalf("SaveConnection MySQL: err=%v charset=%q", err, my.Params.ErrorCharset)
	}
}

func TestOracleProfileAndQueryTab(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	repo, err := repository.OpenLocalDB(filepath.Join(tmp, "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	svc := service.NewConnectionService(repo, secret.NewFileOnlyStore(tmp), nil, nil)
	req := dto.SaveConnectionRequest{
		Name: "Oracle catalog", Driver: dto.EngineOracle, ReadOnly: true,
		Params:   dto.ConnectionParams{Host: "[::1]", Username: "app_user", DefaultDatabase: "pdb.example"},
		Password: "fixture-password", UpdatePassword: true,
	}
	for _, tc := range []struct {
		edit func(*dto.ConnectionParams)
		want dto.ErrorCode
	}{
		{func(p *dto.ConnectionParams) { p.TLS.Mode = "prefer" }, dto.ErrUnsupported},
		{func(p *dto.ConnectionParams) { p.TLS.Mode = "require" }, dto.ErrUnsupported},
		{func(p *dto.ConnectionParams) { p.TLS.Mode = "verify-ca" }, dto.ErrUnsupported},
		{func(p *dto.ConnectionParams) { p.TLS.Mode = "strict" }, dto.ErrInvalidArgument},
		{func(p *dto.ConnectionParams) { p.TLS.CACertPath = "/ca.pem" }, dto.ErrInvalidArgument},
		{func(p *dto.ConnectionParams) { p.TLS.Mode = "verify-full"; p.TLS.CertPath = "/cli.pem" }, dto.ErrInvalidArgument},
		{func(p *dto.ConnectionParams) { p.SSH = &dto.SSHConfig{Enabled: true} }, dto.ErrInvalidArgument},
		{func(p *dto.ConnectionParams) { p.DefaultDatabase = "" }, dto.ErrInvalidArgument},
		{func(p *dto.ConnectionParams) { p.Username = "SYS" }, dto.ErrInvalidArgument},
	} {
		bad := req
		tc.edit(&bad.Params)
		var ae *dto.AppError
		if _, err := svc.SaveConnection(ctx, bad); !errors.As(err, &ae) || ae.Code != tc.want {
			t.Fatalf("SaveConnection: got %v, want %s", err, tc.want)
		}
		res := svc.TestConnection(ctx, bad)
		if res.Success || res.Error == nil || res.Error.Code != tc.want {
			t.Fatalf("TestConnection should reject invalid Oracle settings before dialing: %v", res.Error)
		}
	}
	saved, err := svc.SaveConnection(ctx, req)
	if err != nil || !saved.ReadOnly || !saved.HasPassword || saved.Params.Host != "::1" || saved.Params.Port != 1521 {
		t.Fatalf("saved Oracle profile failed to normalize: %v", err)
	}
	req.ID, req.Password, req.UpdatePassword = saved.ID, "", false
	if _, err := svc.SaveConnection(ctx, req); err != nil {
		t.Fatal(err)
	}
	cfg, err := svc.ResolveConfig(ctx, saved.ID, req.Params.DefaultDatabase)
	if err != nil || cfg.Password != "fixture-password" || cfg.Database != req.Params.DefaultDatabase || !cfg.ReadOnly {
		t.Fatalf("edited profile lost its service, read-only setting or password: %v", err)
	}
	// Explicit writable opt-in (ReadOnly: false) persists through Save, Resolve, and InspectTargetSnapshot.
	req.ReadOnly = false
	savedRW, err := svc.SaveConnection(ctx, req)
	if err != nil || savedRW.ReadOnly {
		t.Fatalf("Oracle writable opt-in (ReadOnly=false) was not preserved: saved=%+v err=%v", savedRW, err)
	}
	cfgRW, err := svc.ResolveConfig(ctx, saved.ID, req.Params.DefaultDatabase)
	if err != nil || cfgRW.ReadOnly || cfgRW.Password != "fixture-password" {
		t.Fatalf("ResolveConfig did not preserve Oracle ReadOnly=false opt-in: cfg=%+v err=%v", cfgRW, err)
	}
	snapRW, err := svc.InspectTargetSnapshot(ctx, saved.ID, req.Params.DefaultDatabase, "APP_USER")
	if err != nil || snapRW.Snapshot.ReadOnly {
		t.Fatalf("InspectTargetSnapshot did not preserve Oracle ReadOnly=false opt-in: snap=%+v err=%v", snapRW, err)
	}
	var ae *dto.AppError
	if _, err := svc.ResolveConfig(ctx, saved.ID, "OTHER_SERVICE"); !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
		t.Fatalf("cross-service resolve: %v", err)
	}
	// An empty registry fails cleanly when opening a tab session and leaves no dangling session.
	mgr := session.NewManager(driver.NewRegistry(), svc.ResolveConfig)
	query := service.NewQueryService(mgr, nil, nil)
	if _, err := query.OpenTabSession(ctx, "query", saved.ID, cfg.Database, "app_user"); !errors.As(err, &ae) ||
		ae.Code != dto.ErrUnsupported {
		t.Fatalf("user query tab with empty registry: %v", err)
	}
	if _, ok := mgr.GetTabSession("query"); ok {
		t.Fatal("failed Oracle tab retained an open session")
	}
}

type fakeOracleTransportOpener struct {
	mu          sync.Mutex
	seenConfigs []driver.ResolvedConfig
}

func (o *fakeOracleTransportOpener) Type() dto.EngineType { return dto.EngineOracle }

func (o *fakeOracleTransportOpener) Open(_ context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	p := dto.ConnectionParams{
		Host:            cfg.Host,
		Port:            cfg.Port,
		Username:        cfg.Username,
		DefaultDatabase: cfg.Database,
		TLS:             cfg.TLS,
		ConnectTimeoutS: cfg.TimeoutSec,
	}
	if err := driver.NormalizeOracleParams(&p); err != nil {
		return nil, err
	}
	o.mu.Lock()
	o.seenConfigs = append(o.seenConfigs, cfg)
	o.mu.Unlock()
	base := "TCP"
	if p.TLS.Mode == "verify-full" {
		if p.TLS.CertPath != "" && p.TLS.KeyPath != "" {
			base = "TCPS (mTLS)"
		} else {
			base = "TCPS (verify-full)"
		}
	}
	if cfg.DialContext != nil || cfg.TunnelGen != 0 {
		base = "SSH+" + base
	}
	return &fakeOracleTransportConn{
		db:            cfg.Database,
		schema:        strings.ToUpper(cfg.Username),
		transportMode: base,
	}, nil
}

type fakeOracleTransportConn struct {
	db            string
	schema        string
	transportMode string
}

func (c *fakeOracleTransportConn) Ping(context.Context) error   { return nil }
func (c *fakeOracleTransportConn) Close() error                 { return nil }
func (c *fakeOracleTransportConn) Dialect() dto.EngineType      { return dto.EngineOracle }
func (c *fakeOracleTransportConn) WriteSent() bool              { return false }
func (c *fakeOracleTransportConn) WriteSentWithoutResponse() bool { return false }
func (c *fakeOracleTransportConn) ResetWireTracker()            {}
func (c *fakeOracleTransportConn) ServerFact(context.Context) (driver.ServerFact, error) {
	return driver.ServerFact{
		DetectedType:  dto.EngineOracle,
		ServerVersion: "23.26.4.0.0",
		CurrentDB:     c.db,
		CurrentSchema: c.schema,
		ServerConnID:  "1/99",
		ServerService: "freepdb1",
		ServerPDB:     "FREEPDB1",
		TransportMode: c.transportMode,
	}, nil
}
func (c *fakeOracleTransportConn) Capabilities(string) dto.Capabilities {
	return dto.Capabilities{
		FixedDatabase:           true,
		ViewsDefinitionOnly:     true,
		RestrictedReadOnlyQuery: true,
		HasDatabases:            true,
		HasSchemas:              true,
		SupportsViews:           true,
		SupportsMatViews:        true,
		SupportsSequences:       true,
	}
}
func (c *fakeOracleTransportConn) ClassifyError(err error, _ bool) *dto.AppError {
	return dto.NewAppError(dto.ErrConnectionFailed, err.Error(), "")
}

type testOracleSSHServer struct {
	host        string
	port        int
	addr        string
	algorithm   string
	fingerprint string
	mu          sync.Mutex
	conns       []*ssh.ServerConn
}

func startTestOracleSSHServer(t *testing.T, validPassword string) *testOracleSSHServer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("gen ssh host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("ssh signer: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ssh: %v", err)
	}
	h, pStr, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(pStr)
	srv := &testOracleSSHServer{
		host:        h,
		port:        p,
		addr:        ln.Addr().String(),
		algorithm:   signer.PublicKey().Type(),
		fingerprint: ssh.FingerprintSHA256(signer.PublicKey()),
	}
	t.Cleanup(func() {
		srv.dropAll()
		_ = ln.Close()
	})
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if string(pass) == validPassword {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("bad ssh password")
		},
	}
	cfg.AddHostKey(signer)
	go func() {
		for {
			raw, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(c net.Conn) {
				sc, chans, reqs, serr := ssh.NewServerConn(c, cfg)
				if serr != nil {
					_ = c.Close()
					return
				}
				srv.mu.Lock()
				srv.conns = append(srv.conns, sc)
				srv.mu.Unlock()
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					_ = ch.Reject(ssh.Prohibited, "not used")
				}
			}(raw)
		}
	}()
	return srv
}

func (s *testOracleSSHServer) dropAll() {
	s.mu.Lock()
	list := append([]*ssh.ServerConn(nil), s.conns...)
	s.conns = nil
	s.mu.Unlock()
	for _, sc := range list {
		_ = sc.Close()
	}
}

func TestOracleSSHAndTCPSServiceFlowAndLegacyRejection(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "app.db")
	repo, err := repository.OpenLocalDB(dbPath)
	if err != nil {
		t.Fatalf("open local db: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })

	sshSrv := startTestOracleSSHServer(t, "bastion-pass")
	opener := &fakeOracleTransportOpener{}
	reg := driver.NewRegistry()
	reg.Register(opener)

	svc := service.NewConnectionService(repo, secret.NewFileOnlyStore(tmp), nil, nil)
	sessMgr := session.NewManager(reg, svc.ResolveConfig)
	t.Cleanup(sessMgr.CloseAll)
	svc.SetSessionManager(sessMgr)

	lostCh := make(chan uint64, 4)
	tunMgr := tunnel.NewManager(repo, func(connID string, lostGen uint64) {
		sessMgr.MarkConnectionLost(connID, lostGen)
		select {
		case lostCh <- lostGen:
		default:
		}
	})
	tunMgr.KeepaliveInterval = 250 * time.Millisecond
	tunMgr.KeepaliveTimeout = 2 * time.Second
	t.Cleanup(tunMgr.CloseAll)
	svc.SetTunnelManager(tunMgr)

	// 1. Save Oracle SSH + TCPS (mTLS) profile with writable opt-in (ReadOnly=false) and SaveCredential=false.
	req := dto.SaveConnectionRequest{
		Name:     "Oracle SSH mTLS",
		Driver:   dto.EngineOracle,
		ReadOnly: false, // Explicit writable opt-in must be preserved in PR #14.
		Params: dto.ConnectionParams{
			Host:            "oracle-db.internal",
			Port:            0, // Must default to 2484 for verify-full!
			Username:        "app_user",
			DefaultDatabase: "FREEPDB1",
			TLS: dto.TLSConfig{
				Mode:       " verify-full ",
				CACertPath: " /etc/ssl/oracle-ca.pem ",
				CertPath:   " /etc/ssl/client.pem ",
				KeyPath:    " /etc/ssl/client.key ",
			},
			SSH: &dto.SSHConfig{
				Enabled:        true,
				Host:           sshSrv.host,
				Port:           sshSrv.port,
				Username:       "bastion",
				AuthMethod:     "password",
				SaveCredential: false,
			},
		},
		Password:       "oracle-pass",
		UpdatePassword: true,
	}
	saved, err := svc.SaveConnection(ctx, req)
	if err != nil {
		t.Fatalf("SaveConnection Oracle SSH+TCPS: %v", err)
	}
	if saved.ReadOnly || saved.Params.Port != 2484 || saved.Params.TLS.Mode != "verify-full" ||
		saved.Params.TLS.CACertPath != "/etc/ssl/oracle-ca.pem" || saved.Params.TLS.CertPath != "/etc/ssl/client.pem" ||
		saved.Params.SSH == nil || !saved.Params.SSH.Enabled {
		t.Fatalf("unexpected normalized Oracle SSH+TCPS profile: %+v", saved)
	}

	// 2. First Connect without saved SSH password triggers SSHAuthPrompt before dialing.
	_, err = svc.Connect(ctx, saved.ID)
	var ae *dto.AppError
	if !errors.As(err, &ae) || ae.Code != dto.ErrAuthFailed || ae.SSHAuthPrompt == nil {
		t.Fatalf("expected SSHAuthPrompt when SSH secret unsaved, got %v", err)
	}

	// 3. ConnectWithSSHSecret against untrusted host triggers TOFU SSH HostKeyChallenge.
	_, err = svc.ConnectWithSSHSecret(ctx, saved.ID, "bastion-pass", false)
	ae = nil
	if !errors.As(err, &ae) || ae.Code != dto.ErrTunnelFailed || ae.HostKeyChallenge == nil {
		t.Fatalf("expected HostKeyChallenge on first Oracle SSH handshake, got %v", err)
	}
	if err := svc.TrustSSHHostKey(ctx, ae.HostKeyChallenge.HostPort, ae.HostKeyChallenge.Algorithm, ae.HostKeyChallenge.Fingerprint); err != nil {
		t.Fatalf("TrustSSHHostKey: %v", err)
	}

	// 4. ConnectWithSSHSecret succeeds after trusting host key and reports SSH+TCPS (mTLS).
	res, err := svc.ConnectWithSSHSecret(ctx, saved.ID, "bastion-pass", false)
	if err != nil {
		t.Fatalf("ConnectWithSSHSecret Oracle SSH+TCPS: %v", err)
	}
	if res.TransportMode != "SSH+TCPS (mTLS)" {
		t.Fatalf("ConnectResult.TransportMode = %q, want SSH+TCPS (mTLS)", res.TransportMode)
	}

	// 4b. Subsequent Connect reuses the live pooled tunnel without prompting for SSH password.
	resReuse, err := svc.Connect(ctx, saved.ID)
	if err != nil || resReuse.TransportMode != "SSH+TCPS (mTLS)" {
		t.Fatalf("pooled tunnel reuse Connect failed: res=%+v err=%v", resReuse, err)
	}

	// 5. TestConnection via transient SSH tunnel succeeds and reports SSH+TCPS (mTLS).
	testReq := req
	testReq.ID = saved.ID
	testReq.SSHPassword = "bastion-pass"
	testRes := svc.TestConnection(ctx, testReq)
	if !testRes.Success || testRes.TransportMode != "SSH+TCPS (mTLS)" {
		t.Fatalf("TestConnection Oracle SSH+TCPS: %+v", testRes)
	}

	// 6. Open Track B query tab, then drop SSH server -> TunnelGen loss retires tab to SessionLost.
	querySvc := service.NewQueryService(sessMgr, nil, repo)
	tabInfo, err := querySvc.OpenTabSession(ctx, "oracle-ssh-tab", saved.ID, "FREEPDB1", "APP_USER")
	if err != nil || tabInfo.TransportMode != "SSH+TCPS (mTLS)" {
		t.Fatalf("OpenTabSession Oracle SSH+TCPS: info=%+v err=%v", tabInfo, err)
	}
	sshSrv.dropAll()
	select {
	case <-lostCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SSH tunnel disconnect callback")
	}
	ts, ok := sessMgr.GetTabSession("oracle-ssh-tab")
	if !ok || ts.Info().SessionState != dto.SessionLost || ts.Info().SessionEpoch <= tabInfo.SessionEpoch {
		t.Fatalf("Oracle tab was not retired on tunnel loss: ok=%v info=%+v", ok, ts.Info())
	}

	// 7. Legacy persisted Oracle rows with prefer/require/verify-ca MUST be rejected by ResolveConfig & InspectTargetSnapshot!
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	t.Cleanup(func() { _ = rawDB.Close() })
	for _, badMode := range []string{"prefer", "require", "verify-ca"} {
		legacyParams := dto.ConnectionParams{
			Host:            "oracle-db.internal",
			Port:            2484,
			Username:        "app_user",
			DefaultDatabase: "FREEPDB1",
			TLS:             dto.TLSConfig{Mode: badMode},
		}
		rawJSON, _ := json.Marshal(legacyParams)
		if _, err := rawDB.ExecContext(ctx, `UPDATE connections SET config_json = ? WHERE id = ?`, string(rawJSON), saved.ID); err != nil {
			t.Fatalf("inject legacy TLS mode %q: %v", badMode, err)
		}
		ae = nil
		if _, err := svc.ResolveConfig(ctx, saved.ID, "FREEPDB1"); !errors.As(err, &ae) || ae.Code != dto.ErrUnsupported {
			t.Fatalf("ResolveConfig legacy mode %q: got %v, want ErrUnsupported", badMode, err)
		}
		ae = nil
		if _, err := svc.InspectTargetSnapshot(ctx, saved.ID, "FREEPDB1", "APP_USER"); !errors.As(err, &ae) || ae.Code != dto.ErrUnsupported {
			t.Fatalf("InspectTargetSnapshot legacy mode %q: got %v, want ErrUnsupported", badMode, err)
		}
	}

	// 8. Even when the credential store fails, ResolveConfig must validate Oracle TLS/SSH params FIRST
	//    and return ErrUnsupported without touching secrets.Get on legacy unsupported Oracle rows.
	failingSecrets := &failingSecretStore{err: errors.New("keyring unavailable")}
	svcFailSecret := service.NewConnectionService(repo, failingSecrets, nil, nil)
	ae = nil
	if _, err := svcFailSecret.ResolveConfig(ctx, saved.ID, "FREEPDB1"); !errors.As(err, &ae) || ae.Code != dto.ErrUnsupported {
		t.Fatalf("ResolveConfig with unreadable secret store on legacy TLS row: got %v, want ErrUnsupported", err)
	}
	if failingSecrets.getCalls != 0 {
		t.Fatalf("ResolveConfig touched secrets.Get %d times before rejecting legacy unsupported Oracle TLS row", failingSecrets.getCalls)
	}
}

type failingSecretStore struct {
	err      error
	getCalls int
}

func (f *failingSecretStore) Get(string) (string, error) {
	f.getCalls++
	return "", f.err
}
func (f *failingSecretStore) Set(string, string) error { return f.err }
func (f *failingSecretStore) Delete(string) error      { return f.err }
