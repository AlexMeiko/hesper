package service_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/repository"
	"hesper/internal/secret"
	"hesper/internal/service"
	"hesper/internal/session"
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
		Name: "Oracle catalog", Driver: dto.EngineOracle,
		Params:   dto.ConnectionParams{Host: "[::1]", Username: "app_user", DefaultDatabase: "pdb.example"},
		Password: "fixture-password", UpdatePassword: true,
	}
	for _, tc := range []struct {
		edit func(*dto.ConnectionParams)
		want dto.ErrorCode
	}{
		{func(p *dto.ConnectionParams) { p.TLS.Mode = "require" }, dto.ErrUnsupported},
		{func(p *dto.ConnectionParams) { p.SSH = &dto.SSHConfig{Enabled: true} }, dto.ErrUnsupported},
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
	var ae *dto.AppError
	if _, err := svc.ResolveConfig(ctx, saved.ID, "OTHER_SERVICE"); !errors.As(err, &ae) || ae.Code != dto.ErrInvalidArgument {
		t.Fatalf("cross-service resolve: %v", err)
	}
	// An empty registry proves the request is rejected before any driver opens.
	mgr := session.NewManager(driver.NewRegistry(), svc.ResolveConfig)
	query := service.NewQueryService(mgr, nil, nil)
	if _, err := query.OpenTabSession(ctx, "query", saved.ID, cfg.Database, "app_user"); !errors.As(err, &ae) ||
		ae.Code != dto.ErrUnsupported || ae.Message != "此 Oracle 连接目前只提供视图声明浏览" {
		t.Fatalf("user query tab: %v", err)
	}
	if _, ok := mgr.GetTabSession("query"); ok {
		t.Fatal("rejected Oracle tab retained an open session")
	}
}
