package oracle

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	go_ora "github.com/sijms/go-ora/v3"
	"github.com/sijms/go-ora/v3/network"

	"hesper/internal/driver"
	"hesper/internal/dto"
)

func testConfig() driver.ResolvedConfig {
	return driver.ResolvedConfig{
		Engine: engine, Host: "db.example.test", Database: "QA.example",
		Username: "Test_User", Password: "p@/?#%:+,$ 測試",
	}
}

func requireCode(t *testing.T, err error, code dto.ErrorCode) *dto.AppError {
	t.Helper()
	var appErr *dto.AppError
	if !errors.As(err, &appErr) || appErr.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
	return appErr
}

func TestConnectorSettings(t *testing.T) {
	for _, host := range []string{"db.example.test", "127.0.0.1", "::1", "[2001:db8::1]"} {
		cfg := testConfig()
		cfg.Host = host
		u, timeout, err := connectURL(cfg)
		if err != nil || timeout != 10*time.Second {
			t.Fatalf("valid endpoint %q rejected, timeout=%v", host, timeout)
		}
		parsed, err := go_ora.ParseConfig(u.String())
		if err != nil {
			t.Fatalf("driver could not parse encoded settings for %q", host)
		}
		server := parsed.GetActiveServer(false)
		if server.Addr != strings.Trim(host, "[]") || server.Port != 1521 ||
			parsed.UserID != cfg.Username || parsed.Password != cfg.Password || parsed.ServiceName != cfg.Database ||
			parsed.DBAPrivilege != 0 || parsed.AuthType != 0 || parsed.FastLogin || parsed.Location != "UTC" {
			t.Errorf("endpoint or authentication settings did not round-trip for %q", host)
		}
	}
}

func TestInvalidProfilesNeverDial(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*driver.ResolvedConfig)
		code dto.ErrorCode
	}{
		{"empty host", func(c *driver.ResolvedConfig) { c.Host = "" }, dto.ErrInvalidArgument},
		{"TNS host", func(c *driver.ResolvedConfig) { c.Host = "(HOST=other)" }, dto.ErrInvalidArgument},
		{"host with port", func(c *driver.ResolvedConfig) { c.Host = "host:123" }, dto.ErrInvalidArgument},
		{"negative port", func(c *driver.ResolvedConfig) { c.Port = -1 }, dto.ErrInvalidArgument},
		{"bad port", func(c *driver.ResolvedConfig) { c.Port = 65536 }, dto.ErrInvalidArgument},
		{"empty service", func(c *driver.ResolvedConfig) { c.Database = "" }, dto.ErrInvalidArgument},
		{"descriptor", func(c *driver.ResolvedConfig) { c.Database = "(SERVICE_NAME=one)" }, dto.ErrInvalidArgument},
		{"DSN options", func(c *driver.ResolvedConfig) { c.Database = "one?SID=two" }, dto.ErrInvalidArgument},
		{"SYS", func(c *driver.ResolvedConfig) { c.Username = "SyS" }, dto.ErrInvalidArgument},
		{"OS", func(c *driver.ResolvedConfig) { c.Password = "" }, dto.ErrInvalidArgument},
		{"proxy", func(c *driver.ResolvedConfig) { c.Username = "qa[other]" }, dto.ErrInvalidArgument},
		{"bad timeout", func(c *driver.ResolvedConfig) { c.TimeoutSec = -1 }, dto.ErrInvalidArgument},
		{"unverified TLS", func(c *driver.ResolvedConfig) { c.TLS.Mode = "prefer" }, dto.ErrUnsupported},
		{"ignored CA", func(c *driver.ResolvedConfig) { c.TLS.CACertPath = "/unused" }, dto.ErrUnsupported},
		{"tunnel", func(c *driver.ResolvedConfig) { c.TunnelGen = 1 }, dto.ErrUnsupported},
		{"transient tunnel", func(c *driver.ResolvedConfig) { c.DialContext = (&net.Dialer{}).DialContext }, dto.ErrUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig()
			tc.edit(&cfg)
			o := Opener{dial: func(context.Context, string, string) (net.Conn, error) {
				t.Fatal("invalid configuration reached the network")
				return nil, nil
			}}
			_, err := o.Open(t.Context(), cfg)
			requireCode(t, err, tc.code)
		})
	}
}

func TestErrorsDoNotExposeCredentials(t *testing.T) {
	const secret = "secret-from-untrusted-text"
	for _, tc := range []struct {
		err  error
		code dto.ErrorCode
	}{
		{&network.OracleError{ErrCode: 1017, ErrMsg: secret}, dto.ErrAuthFailed},
		{&network.OracleError{ErrCode: 12514, ErrMsg: secret}, dto.ErrConnectionFailed},
		{&url.Error{Op: secret, URL: secret, Err: errors.New(secret)}, dto.ErrConnectionFailed},
	} {
		appErr := requireCode(t, classify(tc.err, true), tc.code)
		body, err := json.Marshal(appErr)
		if err != nil || strings.Contains(string(body), secret) {
			t.Fatal("serialized error contains a credential or is not JSON")
		}
		for e := error(appErr); e != nil; e = errors.Unwrap(e) {
			if strings.Contains(e.Error(), secret) {
				t.Fatal("unwrapped error contains a credential")
			}
		}
	}
}

func TestCatalogErrorsPreserveSessionUnlessTransportFailed(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code dto.ErrorCode
	}{
		{network.NewOracleError(904), dto.ErrInternal},
		{network.NewOracleError(1031), dto.ErrUnsupported},
		{network.NewOracleError(31603), dto.ErrNotFound},
		{network.NewOracleError(3113), dto.ErrSessionLost},
		{io.ErrUnexpectedEOF, dto.ErrSessionLost},
	} {
		c := &Conn{active: make(chan struct{}, 1)}
		err := c.use(t.Context(), func(context.Context) error { return tc.err })
		requireCode(t, err, tc.code)
		if c.closed.Load() != (tc.code == dto.ErrSessionLost) {
			t.Fatalf("unexpected physical-session state for %v", tc.err)
		}
	}
}

func TestHandshakeTimeoutClosesTransport(t *testing.T) {
	client, server := net.Pipe()
	t.Cleanup(func() { _ = server.Close() })
	drained := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, server)
		drained <- err
	}()
	o := Opener{dial: func(context.Context, string, string) (net.Conn, error) { return client, nil }}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err := o.Open(ctx, testConfig())
	requireCode(t, err, dto.ErrConnectionFailed)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("lost handshake timeout cause: %v", err)
	}
	select {
	case err := <-drained:
		if err != nil {
			t.Fatalf("closing failed handshake: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("handshake leak: peer still waiting for closure")
	}
}
