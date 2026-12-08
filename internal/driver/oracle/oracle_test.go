package oracle

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	sqldriver "database/sql/driver"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	go_ora "github.com/sijms/go-ora/v3"
	"github.com/sijms/go-ora/v3/converters"
	"github.com/sijms/go-ora/v3/network"
	oraTypes "github.com/sijms/go-ora/v3/types"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/sqlsplit"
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
			parsed.DBAPrivilege != 0 || parsed.AuthType != 0 || parsed.FastLogin || parsed.Location != "UTC" ||
			parsed.SSL || parsed.Protocol != "tcp" {
			t.Errorf("endpoint or authentication settings did not round-trip for %q", host)
		}

		// TCPS verify-full defaults port 0 -> 2484 and enables SSL + SSL VERIFY.
		tcpsCfg := testConfig()
		tcpsCfg.Host = host
		tcpsCfg.TLS.Mode = "verify-full"
		tu, _, err := connectURL(tcpsCfg)
		if err != nil {
			t.Fatalf("valid TCPS endpoint %q rejected: %v", host, err)
		}
		tparsed, err := go_ora.ParseConfig(tu.String())
		if err != nil {
			t.Fatalf("driver could not parse TCPS settings for %q: %v", host, err)
		}
		tserver := tparsed.GetActiveServer(false)
		connData := tparsed.ConnectionData()
		if tserver.Addr != strings.Trim(host, "[]") || tserver.Port != 2484 ||
			!tparsed.SSL || !tparsed.SSLVerify || tparsed.Protocol != "tcps" ||
			!strings.Contains(connData, "(PROTOCOL=tcps)") || !strings.Contains(connData, "(ssl_server_dn_match=yes)") {
			t.Errorf("TCPS settings did not round-trip for %q: port=%d ssl=%v verify=%v proto=%q data=%s",
				host, tserver.Port, tparsed.SSL, tparsed.SSLVerify, tparsed.Protocol, connData)
		}

		// Explicit port is preserved for TCPS.
		tcpsCfg.Port = 1522
		tu2, _, err := connectURL(tcpsCfg)
		if err != nil {
			t.Fatalf("valid TCPS explicit port rejected for %q: %v", host, err)
		}
		tparsed2, err := go_ora.ParseConfig(tu2.String())
		if err != nil || tparsed2.GetActiveServer(false).Port != 1522 {
			t.Errorf("TCPS explicit port did not round-trip for %q: err=%v", host, err)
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
		{"prefer TLS", func(c *driver.ResolvedConfig) { c.TLS.Mode = "prefer" }, dto.ErrUnsupported},
		{"require TLS", func(c *driver.ResolvedConfig) { c.TLS.Mode = "require" }, dto.ErrUnsupported},
		{"verify-ca TLS", func(c *driver.ResolvedConfig) { c.TLS.Mode = "verify-ca" }, dto.ErrUnsupported},
		{"prefer TLS without password", func(c *driver.ResolvedConfig) { c.TLS.Mode = "prefer"; c.Password = "" }, dto.ErrUnsupported},
		{"require TLS without password", func(c *driver.ResolvedConfig) { c.TLS.Mode = "require"; c.Password = "" }, dto.ErrUnsupported},
		{"verify-ca TLS without password", func(c *driver.ResolvedConfig) { c.TLS.Mode = "verify-ca"; c.Password = "" }, dto.ErrUnsupported},
		{"unknown TLS mode", func(c *driver.ResolvedConfig) { c.TLS.Mode = "strict" }, dto.ErrInvalidArgument},
		{"ignored CA under disable", func(c *driver.ResolvedConfig) { c.TLS.CACertPath = "/unused" }, dto.ErrInvalidArgument},
		{"client cert under disable", func(c *driver.ResolvedConfig) { c.TLS.CertPath = "/c.pem"; c.TLS.KeyPath = "/c.key" }, dto.ErrInvalidArgument},
		{"verify-full cert without key", func(c *driver.ResolvedConfig) { c.TLS.Mode = "verify-full"; c.TLS.CertPath = "/c.pem" }, dto.ErrInvalidArgument},
		{"verify-full key without cert", func(c *driver.ResolvedConfig) { c.TLS.Mode = "verify-full"; c.TLS.KeyPath = "/c.key" }, dto.ErrInvalidArgument},
		{"verify-full missing CA file", func(c *driver.ResolvedConfig) { c.TLS.Mode = "verify-full"; c.TLS.CACertPath = "/definitely-missing-oracle-ca.pem" }, dto.ErrInvalidArgument},
		{"tunnelGen without dialer", func(c *driver.ResolvedConfig) { c.TunnelGen = 1 }, dto.ErrInvalidArgument},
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
	fakeCert := &x509.Certificate{
		Subject:  pkix.Name{CommonName: secret},
		DNSNames: []string{secret},
	}
	for _, tc := range []struct {
		err  error
		code dto.ErrorCode
	}{
		{&network.OracleError{ErrCode: 1017, ErrMsg: secret}, dto.ErrAuthFailed},
		{&network.OracleError{ErrCode: 12514, ErrMsg: secret}, dto.ErrConnectionFailed},
		{&url.Error{Op: secret, URL: secret, Err: errors.New(secret)}, dto.ErrConnectionFailed},
		{x509.HostnameError{Certificate: fakeCert, Host: secret}, dto.ErrConnectionFailed},
		{x509.UnknownAuthorityError{Cert: fakeCert}, dto.ErrConnectionFailed},
		{tls.RecordHeaderError{Msg: secret}, dto.ErrConnectionFailed},
		{tls.AlertError(42), dto.ErrConnectionFailed},
		{&net.OpError{Op: "remote error", Err: errors.New(secret)}, dto.ErrConnectionFailed},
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

func TestQuoteOracleIdent(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"ORDERS", `"ORDERS"`},
		{"Sales.Orders", `"Sales.Orders"`},
		{" trailing ", `" trailing "`},
		{`a"b`, `"a""b"`},
	}
	for _, tc := range cases {
		got, err := quoteOracleIdent(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("quoteOracleIdent(%q) = (%q, %v), want %q", tc.in, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "a\x00b"} {
		if _, err := quoteOracleIdent(bad); err == nil {
			t.Errorf("quoteOracleIdent(%q) should fail", bad)
		}
	}
}

func TestEncodeOracleNumberLiteralRoundTrip(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"0", "0"},
		{"-0", "0"},
		{"0.000", "0"},
		{"1", "1"},
		{"-1", "-1"},
		{"10", "10"},
		{"-10", "-10"},
		{"100", "100"},
		{"10000", "10000"},
		{"0.5", "0.5"},
		{"-0.5", "-0.5"},
		{"0.05", "0.05"},
		{"-0.05", "-0.05"},
		{"0.005", "0.005"},
		{"-0.005", "-0.005"},
		{"0.0000001234", "0.0000001234"},
		{"-0.0000001234", "-0.0000001234"},
		{"123.45", "123.45"},
		{"-123.45", "-123.45"},
		{"1.5e-6", "0.0000015"},
		{"2E+10", "20000000000"},
		{"9007199254740993", "9007199254740993"},
		{"-9007199254740993", "-9007199254740993"},
		{"1234567890123456789012", "1234567890123456789012"},
		{"-1234567890123456789012", "-1234567890123456789012"},
		{"12345678901234567890123456789012345678", "12345678901234567890123456789012345678"},
		{"-12345678901234567890123456789012345678", "-12345678901234567890123456789012345678"},
		{"12345678901234567890.123456789012345678", "12345678901234567890.123456789012345678"},
		{"-12345678901234567890.123456789012345678", "-12345678901234567890.123456789012345678"},
	}
	for _, tc := range cases {
		num, err := encodeOracleNumberLiteral(tc.in)
		if err != nil {
			t.Fatalf("encodeOracleNumberLiteral(%q): %v", tc.in, err)
		}
		gotStr, err := num.String()
		if err != nil {
			t.Fatalf("num.String() for %q: %v", tc.in, err)
		}
		if gotStr != tc.want {
			t.Errorf("num.String(%q) = %q, want %q (bytes=%x)", tc.in, gotStr, tc.want, num.Bytes())
		}
		convStr, err := converters.NumberToString(num.Bytes())
		if err != nil {
			t.Fatalf("converters.NumberToString(%q): %v", tc.in, err)
		}
		if convStr != tc.want {
			t.Errorf("converters.NumberToString(%q) = %q, want %q (bytes=%x)", tc.in, convStr, tc.want, num.Bytes())
		}
	}
	// Verify negative <20 base-100 pairs always include the 0x66 Oracle terminator byte.
	neg22, err := encodeOracleNumberLiteral("-1234567890123456789012")
	if err != nil {
		t.Fatal(err)
	}
	wire := neg22.Bytes()
	if wire[len(wire)-1] != 0x66 {
		t.Fatalf("expected 0x66 terminator on negative 22-digit NUMBER, got %x", wire)
	}

	for _, bad := range []string{"", "+", "-", "abc", "1.2.3", "1e200", "12345678901234567890123456789012345678901"} {
		if _, err := encodeOracleNumberLiteral(bad); err == nil {
			t.Errorf("encodeOracleNumberLiteral(%q) should fail", bad)
		}
	}
}

func TestClassifyOracleColumnAndProjection(t *testing.T) {
	supported := []struct {
		name      string
		spec      oracleColumnSpec
		wantKind  dto.ValueKind
		wantSubsq string
	}{
		{"small int", oracleColumnSpec{Detail: dto.ColumnDetail{Name: "ID"}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 8, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}}, dto.KindInt, `t_hesper."ID"`},
		{"bigint", oracleColumnSpec{Detail: dto.ColumnDetail{Name: "BIG"}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 18, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}}, dto.KindBigInt, `t_hesper."BIG"`},
		{"38-digit decimal", oracleColumnSpec{Detail: dto.ColumnDetail{Name: "HUGE"}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 38, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}}, dto.KindDecimal, `t_hesper."HUGE"`},
		{"float subtype", oracleColumnSpec{Detail: dto.ColumnDetail{Name: "FLT"}, BaseType: "FLOAT", Precision: sql.NullInt64{Int64: 63, Valid: true}}, dto.KindDecimal, `t_hesper."FLT"`},
		{"binary double", oracleColumnSpec{Detail: dto.ColumnDetail{Name: "DBL"}, BaseType: "BINARY_DOUBLE"}, dto.KindFloat, `t_hesper."DBL"`},
		{"varchar2", oracleColumnSpec{Detail: dto.ColumnDetail{Name: "TXT"}, BaseType: "VARCHAR2"}, dto.KindString, `t_hesper."TXT"`},
		{"boolean", oracleColumnSpec{Detail: dto.ColumnDetail{Name: "FLAG"}, BaseType: "BOOLEAN"}, dto.KindBool, `t_hesper."FLAG"`},
		{"date", oracleColumnSpec{Detail: dto.ColumnDetail{Name: "DT"}, BaseType: "DATE"}, dto.KindDateTime, `SYYYY-MM-DD HH24:MI:SS`},
		{"timestamp0", oracleColumnSpec{Detail: dto.ColumnDetail{Name: "TS0"}, BaseType: "TIMESTAMP(0)"}, dto.KindDateTime, `'SYYYY-MM-DD HH24:MI:SS'`},
		{"timestamp9", oracleColumnSpec{Detail: dto.ColumnDetail{Name: "TS9"}, BaseType: "TIMESTAMP(9)"}, dto.KindDateTime, `SYYYY-MM-DD HH24:MI:SS.FF9`},
		{"timestamptz", oracleColumnSpec{Detail: dto.ColumnDetail{Name: "TSTZ"}, BaseType: "TIMESTAMP(6) WITH TIME ZONE"}, dto.KindDateTime, `TZH:TZM TZR`},
		{"timestampltz", oracleColumnSpec{Detail: dto.ColumnDetail{Name: "TSLTZ"}, BaseType: "TIMESTAMP(3) WITH LOCAL TIME ZONE"}, dto.KindDateTime, `SESSIONTIMEZONE`},
		{"raw", oracleColumnSpec{Detail: dto.ColumnDetail{Name: "BIN"}, BaseType: "RAW", DataLength: 16}, dto.KindBinary, `t_hesper."BIN"`},
		{"char0_view_placeholder", oracleColumnSpec{Detail: dto.ColumnDetail{Name: "SCREEN_RESULT"}, BaseType: "CHAR", ZeroLength: true}, dto.KindString, `CAST(t_hesper."SCREEN_RESULT" AS VARCHAR2(1))`},
		{"nchar0_view_placeholder", oracleColumnSpec{Detail: dto.ColumnDetail{Name: "NSCREEN"}, BaseType: "NVARCHAR2", ZeroLength: true}, dto.KindString, `CAST(t_hesper."NSCREEN" AS NVARCHAR2(1))`},
		{"raw0_view_placeholder", oracleColumnSpec{Detail: dto.ColumnDetail{Name: "R0"}, BaseType: "RAW", ZeroLength: true}, dto.KindBinary, `CAST(t_hesper."R0" AS RAW(1))`},
	}
	for _, tc := range supported {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.spec
			classifyOracleColumn(&s)
			if !s.Supported || s.ValueKind != tc.wantKind {
				t.Fatalf("got supported=%v kind=%s, want true/%s", s.Supported, s.ValueKind, tc.wantKind)
			}
			q, _ := quoteOracleIdent(s.Detail.Name)
			expr := s.projectionExpr("t_hesper." + q)
			if !strings.Contains(expr, tc.wantSubsq) {
				t.Fatalf("projection %q missing %q", expr, tc.wantSubsq)
			}
		})
	}

	rejected := []oracleColumnSpec{
		{Detail: dto.ColumnDetail{Name: "C"}, BaseType: "CLOB"},
		{Detail: dto.ColumnDetail{Name: "NC"}, BaseType: "NCLOB"},
		{Detail: dto.ColumnDetail{Name: "B"}, BaseType: "BLOB"},
		{Detail: dto.ColumnDetail{Name: "BF"}, BaseType: "BFILE"},
		{Detail: dto.ColumnDetail{Name: "L"}, BaseType: "LONG"},
		{Detail: dto.ColumnDetail{Name: "LR"}, BaseType: "LONG RAW"},
		{Detail: dto.ColumnDetail{Name: "X"}, BaseType: "XMLTYPE"},
		{Detail: dto.ColumnDetail{Name: "J"}, BaseType: "JSON"},
		{Detail: dto.ColumnDetail{Name: "V"}, BaseType: "VECTOR"},
		{Detail: dto.ColumnDetail{Name: "UDT"}, BaseType: "CUSTOM_OBJ", DataTypeOwner: "APP"},
		{Detail: dto.ColumnDetail{Name: "VIRT"}, BaseType: "NUMBER", Virtual: true},
	}
	for _, spec := range rejected {
		s := spec
		classifyOracleColumn(&s)
		if s.Supported || s.UnsupportedReason == "" {
			t.Errorf("expected unsupported column for %s (%s, virtual=%v)", s.Detail.Name, s.BaseType, s.Virtual)
		}
	}
}

func TestCompileRestrictedSelect(t *testing.T) {
	colOrderID := oracleColumnSpec{Detail: dto.ColumnDetail{Name: "ORDER_ID", ColumnType: "NUMBER(18)", IsPrimaryKey: true}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 18, Valid: true}, Scale: sql.NullInt64{Int64: 0, Valid: true}}
	classifyOracleColumn(&colOrderID)
	colState := oracleColumnSpec{Detail: dto.ColumnDetail{Name: "STATE", ColumnType: "VARCHAR2(32 CHAR)"}, BaseType: "VARCHAR2"}
	classifyOracleColumn(&colState)
	colTotal := oracleColumnSpec{Detail: dto.ColumnDetail{Name: "TOTAL", ColumnType: "NUMBER(20,2)"}, BaseType: "NUMBER", Precision: sql.NullInt64{Int64: 20, Valid: true}, Scale: sql.NullInt64{Int64: 2, Valid: true}}
	classifyOracleColumn(&colTotal)
	colCreated := oracleColumnSpec{Detail: dto.ColumnDetail{Name: "CREATED_AT", ColumnType: "DATE"}, BaseType: "DATE"}
	classifyOracleColumn(&colCreated)
	colDoc := oracleColumnSpec{Detail: dto.ColumnDetail{Name: "DOC", ColumnType: "CLOB"}, BaseType: "CLOB"}
	classifyOracleColumn(&colDoc)

	metaScalar := &oracleTableMeta{
		Owner:           "SALES",
		Name:            "ORDERS",
		IsOrdinaryTable: true,
		Columns:         []oracleColumnSpec{colOrderID, colState, colTotal, colCreated},
		ColumnByName:    map[string]int{"ORDER_ID": 0, "STATE": 1, "TOTAL": 2, "CREATED_AT": 3},
	}

	t.Run("roadmap section 5.4 query compiles with bound args and aliased ORDER BY", func(t *testing.T) {
		ast, err := sqlsplit.ParseOracleRestrictedSelect(`
			SELECT "ORDER_ID", "TOTAL"
			FROM "SALES"."ORDERS"
			WHERE "STATE" = 'OPEN' AND "TOTAL" >= 100.25
			ORDER BY "TOTAL" DESC, "ORDER_ID"
			FETCH FIRST 50 ROWS ONLY
		`)
		if err != nil {
			t.Fatal(err)
		}
		compiled, err := compileRestrictedSelect(ast, metaScalar)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(compiled.SQL, `FROM "SALES"."ORDERS" t_hesper`) ||
			!strings.Contains(compiled.SQL, `WHERE (t_hesper."STATE" = :1 AND t_hesper."TOTAL" >= :2)`) ||
			!strings.Contains(compiled.SQL, `ORDER BY t_hesper."TOTAL" DESC, t_hesper."ORDER_ID" ASC`) ||
			!strings.Contains(compiled.SQL, `FETCH NEXT :3 ROWS ONLY`) {
			t.Fatalf("unexpected compiled SQL: %s", compiled.SQL)
		}
		if len(compiled.Args) != 3 {
			t.Fatalf("want 3 bound args, got %d", len(compiled.Args))
		}
		if compiled.Args[0] != "OPEN" {
			t.Fatalf("arg[0] = %#v, want OPEN", compiled.Args[0])
		}
		num, ok := compiled.Args[1].(oraTypes.Number)
		if !ok {
			t.Fatalf("arg[1] = %T, want oraTypes.Number", compiled.Args[1])
		}
		if s, err := num.String(); err != nil || s != "100.25" {
			t.Fatalf("bound decimal = (%q, %v), want 100.25", s, err)
		}
		if compiled.Args[2] != int64(50) {
			t.Fatalf("arg[2] = %#v, want int64(50)", compiled.Args[2])
		}
	})

	t.Run("SELECT * rejects table with CLOB but explicit scalar projection succeeds", func(t *testing.T) {
		metaWithLob := &oracleTableMeta{
			Owner:           "SALES",
			Name:            "ORDERS",
			IsOrdinaryTable: true,
			Columns:         []oracleColumnSpec{colOrderID, colDoc},
			ColumnByName:    map[string]int{"ORDER_ID": 0, "DOC": 1},
		}
		astStar, err := sqlsplit.ParseOracleRestrictedSelect(`SELECT * FROM "SALES"."ORDERS"`)
		if err != nil {
			t.Fatal(err)
		}
		_, err = compileRestrictedSelect(astStar, metaWithLob)
		ae := requireCode(t, err, dto.ErrUnsupported)
		if !strings.Contains(ae.Message, "DOC") || !strings.Contains(ae.Message, "CLOB") {
			t.Fatalf("error should identify offending LOB column: %v", ae)
		}

		astScalar, err := sqlsplit.ParseOracleRestrictedSelect(`SELECT "ORDER_ID" FROM "SALES"."ORDERS"`)
		if err != nil {
			t.Fatal(err)
		}
		compiled, err := compileRestrictedSelect(astScalar, metaWithLob)
		if err != nil {
			t.Fatalf("explicit scalar column projection should succeed: %v", err)
		}
		if len(compiled.Columns) != 1 || compiled.Columns[0].Name != "ORDER_ID" {
			t.Fatalf("unexpected columns: %+v", compiled.Columns)
		}
	})

	t.Run("SELECT 1 FROM DUAL rewrites to SYS.DUAL", func(t *testing.T) {
		ast, err := sqlsplit.ParseOracleRestrictedSelect(`SELECT 1 AS ok FROM DUAL`)
		if err != nil {
			t.Fatal(err)
		}
		compiled, err := compileRestrictedSelect(ast, nil)
		if err != nil {
			t.Fatal(err)
		}
		if compiled.SQL != `SELECT :1 AS "OK" FROM SYS.DUAL` || len(compiled.Args) != 1 {
			t.Fatalf("unexpected DUAL SQL: %s args=%#v", compiled.SQL, compiled.Args)
		}
	})

	t.Run("ORDER BY resolves select-list aliases before table columns", func(t *testing.T) {
		astShadow, err := sqlsplit.ParseOracleRestrictedSelect(
			`SELECT "ORDER_ID" AS "TOTAL" FROM "SALES"."ORDERS" ORDER BY "TOTAL" DESC`)
		if err != nil {
			t.Fatal(err)
		}
		compiledShadow, err := compileRestrictedSelect(astShadow, metaScalar)
		if err != nil {
			t.Fatalf("alias shadowing table column should compile: %v", err)
		}
		if !strings.Contains(compiledShadow.SQL, `ORDER BY t_hesper."ORDER_ID" DESC`) {
			t.Fatalf("unqualified ORDER BY must resolve alias before table column, got: %s", compiledShadow.SQL)
		}

		astDistinct, err := sqlsplit.ParseOracleRestrictedSelect(
			`SELECT DISTINCT "ORDER_ID" AS "TOTAL" FROM "SALES"."ORDERS" ORDER BY "TOTAL" ASC`)
		if err != nil {
			t.Fatal(err)
		}
		compiledDistinct, err := compileRestrictedSelect(astDistinct, metaScalar)
		if err != nil {
			t.Fatalf("SELECT DISTINCT with shadowing alias in ORDER BY should compile: %v", err)
		}
		if !strings.Contains(compiledDistinct.SQL, `ORDER BY t_hesper."ORDER_ID" ASC`) {
			t.Fatalf("unexpected DISTINCT ORDER BY SQL: %s", compiledDistinct.SQL)
		}

		astQual, err := sqlsplit.ParseOracleRestrictedSelect(
			`SELECT "ORDER_ID" AS "TOTAL" FROM "SALES"."ORDERS" ORDER BY "ORDERS"."TOTAL" DESC`)
		if err != nil {
			t.Fatal(err)
		}
		compiledQual, err := compileRestrictedSelect(astQual, metaScalar)
		if err != nil {
			t.Fatalf("qualified ORDER BY should resolve table column: %v", err)
		}
		if !strings.Contains(compiledQual.SQL, `ORDER BY t_hesper."TOTAL" DESC`) {
			t.Fatalf("qualified ORDER BY must resolve table column, got: %s", compiledQual.SQL)
		}

		astAmbig, err := sqlsplit.ParseOracleRestrictedSelect(
			`SELECT "ORDER_ID" AS "TOTAL", "TOTAL" FROM "SALES"."ORDERS" ORDER BY "TOTAL"`)
		if err != nil {
			t.Fatal(err)
		}
		_, err = compileRestrictedSelect(astAmbig, metaScalar)
		requireCode(t, err, dto.ErrInvalidArgument)
	})
}

func TestDecodeOracleCell(t *testing.T) {
	// Lossless 38-digit NUMBER
	c := decodeOracleCell(dto.ColumnMeta{Name: "N", Kind: dto.KindDecimal}, "12345678901234567890123456789012345678", nil)
	if c.Kind != dto.KindDecimal || c.Text != "12345678901234567890123456789012345678" {
		t.Fatalf("unexpected NUMBER cell: %+v", c)
	}
	// NULL vs CHAR trailing spaces
	if nul := decodeOracleCell(dto.ColumnMeta{Name: "S", Kind: dto.KindString}, nil, nil); nul.Kind != dto.KindNull {
		t.Fatalf("want KindNull, got %+v", nul)
	}
	if sp := decodeOracleCell(dto.ColumnMeta{Name: "S", Kind: dto.KindString}, "abc   ", nil); sp.Kind != dto.KindString || sp.Text != "abc   " {
		t.Fatalf("trailing spaces lost: %+v", sp)
	}
	// RAW binary with blob registration
	var registered []byte
	raw := []byte{0xDE, 0xAD, 0xBE, 0xEF}
	bin := decodeOracleCell(dto.ColumnMeta{Name: "R", Kind: dto.KindBinary}, raw, func(_, _ string, data []byte) string {
		registered = data
		return "blob-1"
	})
	if bin.Kind != dto.KindBinary || bin.Text != "0xDEADBEEF" || bin.ByteLength != 4 || bin.StreamRef != "blob-1" || len(registered) != 4 {
		t.Fatalf("unexpected RAW cell: %+v", bin)
	}
}

func TestOfflineWriteAndQueryGuards(t *testing.T) {
	c := &Conn{route: "FREEPDB1", active: make(chan struct{}, 1)}

	// Capabilities remain strictly honest for Oracle (views & matviews support read-only browsing + definitions).
	caps := c.Capabilities("23.26.4.0.0")
	if !caps.HasDatabases || !caps.FixedDatabase || !caps.HasSchemas || !caps.SupportsViews ||
		!caps.SupportsMatViews || !caps.SupportsSequences ||
		caps.ViewsDefinitionOnly || !caps.RestrictedReadOnlyQuery || caps.ViewDefinitionsOnly ||
		caps.SwitchDBReconnects || caps.SupportsCancel || caps.SupportsRoutines ||
		caps.SupportsTriggers || caps.SupportsSavepoint || caps.SupportsExplain ||
		caps.DDLTransactional || caps.SupportsSingleStmtAlterAll {
		t.Fatalf("unexpected Oracle capabilities: %+v", caps)
	}

	// Exec always fails closed without touching network.
	_, err := c.Exec(t.Context(), driver.BoundStatement{SQL: "DELETE FROM orders"})
	requireCode(t, err, dto.ErrReadOnlyDenied)

	// Query rejects disallowed SQL before acquiring connection.
	for _, sqlText := range []string{
		"DELETE FROM orders",
		"BEGIN NULL; END;",
		"SELECT * FROM orders FOR UPDATE",
		"WITH FUNCTION f RETURN NUMBER IS BEGIN RETURN 1; END; SELECT f() FROM DUAL",
		"SELECT pkg.fn(1) FROM DUAL",
	} {
		_, err := c.Query(t.Context(), driver.BoundStatement{SQL: sqlText})
		requireCode(t, err, dto.ErrUnsupported)
	}

	// BrowseTableAtomic rejects wrong service, bad FilterWhere, and offset overflow before touching network.
	_, err = c.BrowseTableAtomic(t.Context(), dto.BrowseTableRequest{Database: "OTHER", Table: "ORDERS"}, true)
	requireCode(t, err, dto.ErrInvalidArgument)
	_, err = c.BrowseTableAtomic(t.Context(), dto.BrowseTableRequest{Database: "FREEPDB1", Table: "ORDERS", FilterWhere: "1 = 1 OR (SELECT 1 FROM DUAL) = 1"}, true)
	requireCode(t, err, dto.ErrUnsupported)
	if strconv.IntSize >= 64 {
		_, err = c.BrowseTableAtomic(t.Context(), dto.BrowseTableRequest{
			Database: "FREEPDB1",
			Table:    "ORDERS",
			Page:     math.MaxInt,
			PageSize: 5000,
		}, true)
		requireCode(t, err, dto.ErrInvalidArgument)
	}

	// ORA-01456 and ORA-01435 classification without leaking arbitrary server text.
	const secret = "untrusted-server-detail"
	ae := requireCode(t, classify(&network.OracleError{ErrCode: 1456, ErrMsg: secret}, false), dto.ErrReadOnlyDenied)
	if strings.Contains(ae.Error(), secret) || ae.Detail != "ORA-01456" {
		t.Fatalf("unexpected ORA-01456 classification: %+v", ae)
	}
	ae = requireCode(t, classify(&network.OracleError{ErrCode: 1435, ErrMsg: secret}, false), dto.ErrNotFound)
	if strings.Contains(ae.Error(), secret) || ae.Detail != "ORA-01435" {
		t.Fatalf("unexpected ORA-01435 classification: %+v", ae)
	}
}

type fakeWireNetConn struct {
	closeOnce sync.Once
	closedCh  chan struct{}
	closed    atomic.Bool
}

func newFakeWireNetConn() *fakeWireNetConn {
	return &fakeWireNetConn{closedCh: make(chan struct{})}
}

func (f *fakeWireNetConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (f *fakeWireNetConn) Write(p []byte) (int, error)      { return len(p), nil }
func (f *fakeWireNetConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (f *fakeWireNetConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (f *fakeWireNetConn) SetDeadline(time.Time) error      { return nil }
func (f *fakeWireNetConn) SetReadDeadline(time.Time) error  { return nil }
func (f *fakeWireNetConn) SetWriteDeadline(time.Time) error { return nil }
func (f *fakeWireNetConn) Close() error {
	f.closed.Store(true)
	f.closeOnce.Do(func() { close(f.closedCh) })
	return nil
}

type mockOracleSQLDriver struct {
	wire                *fakeWireNetConn
	queryFn             func(query string, args []sqldriver.NamedValue) (sqldriver.Rows, error)
	queryErr            error
	rollbackErr         error
	blockRollback       bool
	rollbackEnteredCh   chan struct{}
	rollbackEntered     sync.Once
	rollbackReleaseCh   chan struct{}
	rollbackReleaseOnce sync.Once
}

func (d *mockOracleSQLDriver) releaseRollback() {
	if d.rollbackReleaseCh != nil {
		d.rollbackReleaseOnce.Do(func() { close(d.rollbackReleaseCh) })
	}
}

func (d *mockOracleSQLDriver) Connect(context.Context) (sqldriver.Conn, error) {
	return &mockOracleSQLConn{drv: d}, nil
}
func (d *mockOracleSQLDriver) Driver() sqldriver.Driver { return d }
func (d *mockOracleSQLDriver) Open(string) (sqldriver.Conn, error) {
	return &mockOracleSQLConn{drv: d}, nil
}

type mockOracleSQLConn struct{ drv *mockOracleSQLDriver }

func (c *mockOracleSQLConn) Prepare(string) (sqldriver.Stmt, error) {
	return nil, errors.New("unused")
}
func (c *mockOracleSQLConn) Close() error                 { return nil }
func (c *mockOracleSQLConn) Begin() (sqldriver.Tx, error) { return &mockOracleSQLTx{drv: c.drv}, nil }
func (c *mockOracleSQLConn) BeginTx(context.Context, sqldriver.TxOptions) (sqldriver.Tx, error) {
	return &mockOracleSQLTx{drv: c.drv}, nil
}
func (c *mockOracleSQLConn) Ping(context.Context) error { return nil }
func (c *mockOracleSQLConn) CheckNamedValue(*sqldriver.NamedValue) error {
	return nil
}
func (c *mockOracleSQLConn) ExecContext(_ context.Context, _ string, _ []sqldriver.NamedValue) (sqldriver.Result, error) {
	return sqldriver.RowsAffected(0), nil
}
func (c *mockOracleSQLConn) QueryContext(_ context.Context, query string, args []sqldriver.NamedValue) (sqldriver.Rows, error) {
	if c.drv.queryFn != nil {
		return c.drv.queryFn(query, args)
	}
	if c.drv.queryErr != nil {
		return nil, c.drv.queryErr
	}
	return &mockOracleSQLRows{vals: []sqldriver.Value{int64(1)}}, nil
}

type mockOracleSQLTx struct{ drv *mockOracleSQLDriver }

func (tx *mockOracleSQLTx) Commit() error { return nil }
func (tx *mockOracleSQLTx) Rollback() error {
	if tx.drv.rollbackEnteredCh != nil {
		tx.drv.rollbackEntered.Do(func() { close(tx.drv.rollbackEnteredCh) })
	}
	if tx.drv.rollbackReleaseCh != nil {
		<-tx.drv.rollbackReleaseCh
	}
	if tx.drv.blockRollback {
		<-tx.drv.wire.closedCh
		return net.ErrClosed
	}
	return tx.drv.rollbackErr
}

type mockOracleSQLRows struct {
	cols []string
	vals []sqldriver.Value
	done bool
}

func (r *mockOracleSQLRows) Columns() []string {
	if len(r.cols) > 0 {
		return r.cols
	}
	return []string{"C1"}
}
func (r *mockOracleSQLRows) Close() error      { return nil }
func (r *mockOracleSQLRows) Next(dest []sqldriver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	copy(dest, r.vals)
	return nil
}

func newMockOracleConn(t *testing.T, drv *mockOracleSQLDriver) *Conn {
	t.Helper()
	db := sql.OpenDB(drv)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	sess, err := db.Conn(t.Context())
	if err != nil {
		t.Fatalf("open mock sql.Conn: %v", err)
	}
	c := &Conn{
		route:   "FREEPDB1",
		active:  make(chan struct{}, 1),
		db:      db,
		session: sess,
	}
	c.wire.Store(driver.NewTrackedConn(drv.wire))
	t.Cleanup(func() {
		drv.releaseRollback()
		if drv.wire != nil {
			_ = drv.wire.Close()
		}
		_ = sess.Close()
		_ = db.Close()
	})
	return c
}

func TestQueryCleanupInterruptAndRollbackErrors(t *testing.T) {
	t.Run("stream Close returns ErrSessionLost when rollback fails after rows drain", func(t *testing.T) {
		wire := newFakeWireNetConn()
		drv := &mockOracleSQLDriver{
			wire:        wire,
			rollbackErr: errors.New("rollback failed"),
		}
		c := newMockOracleConn(t, drv)

		stream, err := c.Query(t.Context(), driver.BoundStatement{SQL: "SELECT 1 FROM DUAL"})
		if err != nil {
			t.Fatalf("Query failed: %v", err)
		}
		cells, ok, err := stream.Next(nil)
		if err != nil || !ok || len(cells) != 1 {
			t.Fatalf("first Next: cells=%+v ok=%v err=%v", cells, ok, err)
		}
		_, ok, err = stream.Next(nil)
		if err != nil || ok {
			t.Fatalf("EOF Next: ok=%v err=%v", ok, err)
		}

		// Rollback fails and discards the wire: Close must report ErrSessionLost instead of nil.
		requireCode(t, stream.Close(), dto.ErrSessionLost)
		if !c.closed.Load() || !wire.closed.Load() {
			t.Fatalf("connection and wire must be marked closed after rollback failure")
		}
		requireCode(t, c.Ping(t.Context()), dto.ErrSessionLost)
	})

	t.Run("stream Close keeps query interrupt armed through stalled rollback", func(t *testing.T) {
		wire := newFakeWireNetConn()
		entered := make(chan struct{})
		drv := &mockOracleSQLDriver{
			wire:              wire,
			blockRollback:     true,
			rollbackEnteredCh: entered,
		}
		c := newMockOracleConn(t, drv)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stream, err := c.Query(ctx, driver.BoundStatement{SQL: "SELECT 1 FROM DUAL"})
		if err != nil {
			t.Fatalf("Query failed: %v", err)
		}
		_, _, _ = stream.Next(nil)

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- stream.Close()
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("stream Close did not enter Rollback")
		}

		cancel()
		select {
		case closeErr := <-closeDone:
			requireCode(t, closeErr, dto.ErrSessionLost)
		case <-time.After(2 * time.Second):
			t.Fatal("canceling ctx did not interrupt stalled rollback in stream Close")
		}
		if !c.closed.Load() || !wire.closed.Load() {
			t.Fatal("cancel during stalled rollback must abort wire and mark connection closed")
		}
		// Active slot must be released once Close returns.
		select {
		case c.active <- struct{}{}:
			<-c.active
		default:
			t.Fatal("active slot leaked after interrupted stream Close")
		}
	})

	t.Run("failCleanup keeps interrupt armed during rollback and aborts before releasing slot", func(t *testing.T) {
		wire := newFakeWireNetConn()
		entered := make(chan struct{})
		drv := &mockOracleSQLDriver{
			wire:              wire,
			queryErr:          &network.OracleError{ErrCode: 942, ErrMsg: "missing"},
			blockRollback:     true,
			rollbackEnteredCh: entered,
		}
		c := newMockOracleConn(t, drv)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		queryDone := make(chan error, 1)
		go func() {
			_, err := c.Query(ctx, driver.BoundStatement{SQL: "SELECT 1 FROM DUAL"})
			queryDone <- err
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("failCleanup did not enter Rollback")
		}

		cancel()
		select {
		case qErr := <-queryDone:
			requireCode(t, qErr, dto.ErrSessionLost)
		case <-time.After(2 * time.Second):
			t.Fatal("canceling ctx did not interrupt stalled rollback in failCleanup")
		}

		// Verify AbortInFlight runs BEFORE releasing c.active when rollback succeeds on a session-loss query error.
		wire2 := newFakeWireNetConn()
		entered2 := make(chan struct{})
		releaseRb := make(chan struct{})
		drv2 := &mockOracleSQLDriver{
			wire:              wire2,
			queryErr:          io.EOF,
			rollbackErr:       nil,
			rollbackEnteredCh: entered2,
			rollbackReleaseCh: releaseRb,
		}
		c2 := newMockOracleConn(t, drv2)

		query2Done := make(chan error, 1)
		go func() {
			_, err := c2.Query(t.Context(), driver.BoundStatement{SQL: "SELECT 1 FROM DUAL"})
			query2Done <- err
		}()
		select {
		case <-entered2:
		case <-time.After(2 * time.Second):
			t.Fatal("second failCleanup did not enter Rollback")
		}
		if c2.closed.Load() || wire2.closed.Load() {
			t.Fatal("connection should not yet be closed before failCleanup runs AbortInFlight")
		}

		waiterStarted := make(chan struct{})
		waiterResult := make(chan bool, 1)
		go func() {
			close(waiterStarted)
			// Blocks until failCleanup releases c2.active; once acquired, AbortInFlight must already have run.
			c2.active <- struct{}{}
			waiterResult <- (c2.closed.Load() && wire2.closed.Load())
			<-c2.active
		}()
		<-waiterStarted
		drv2.releaseRollback()

		select {
		case err := <-query2Done:
			requireCode(t, err, dto.ErrSessionLost)
		case <-time.After(2 * time.Second):
			t.Fatal("second Query did not return")
		}
		if !<-waiterResult {
			t.Fatal("failCleanup released active slot before AbortInFlight marked connection and wire closed")
		}
	})
}

func TestReadIdentityAndNonCDBSupport(t *testing.T) {
	idCols := []string{
		"PRODUCT", "VERSION_FULL", "SERVICE_NAME", "CON_NAME", "CON_ID",
		"DB_UNIQUE_NAME", "SESSION_USER", "CURRENT_SCHEMA", "INSTANCE", "SID", "ISDBA",
	}

	makeRow := func(product, ver, svc, conName, conID, dbUnique, user, schema, inst, sid, isDBA any) []sqldriver.Value {
		return []sqldriver.Value{product, ver, svc, conName, conID, dbUnique, user, schema, inst, sid, isDBA}
	}

	t.Run("accepts Oracle 19c Non-CDB (CON_ID=0) and trims fields", func(t *testing.T) {
		drv := &mockOracleSQLDriver{
			wire: newFakeWireNetConn(),
			queryFn: func(string, []sqldriver.NamedValue) (sqldriver.Rows, error) {
				return &mockOracleSQLRows{
					cols: idCols,
					vals: makeRow("Oracle Database 19c Enterprise Edition ", "19.3.0.0.0", "JHEMR", "JHEMR", "0", "JHEMR", "VIEW_YYXT", "VIEW_YYXT", "1", "3634", "FALSE"),
				}, nil
			},
		}
		c := newMockOracleConn(t, drv)
		if err := c.readIdentity(t.Context()); err != nil {
			t.Fatalf("readIdentity rejected valid Non-CDB: %v", err)
		}
		id := c.Identity()
		if id.Product != "Oracle Database 19c Enterprise Edition" || id.Version != "19.3.0.0.0" ||
			id.PDB != "JHEMR" || id.ContainerID != "0" || id.SessionUser != "VIEW_YYXT" {
			t.Fatalf("unexpected identity: %+v", id)
		}
	})

	t.Run("preserves verbatim CURRENT_SCHEMA with surrounding spaces for quoted identifiers", func(t *testing.T) {
		drv := &mockOracleSQLDriver{
			wire: newFakeWireNetConn(),
			queryFn: func(string, []sqldriver.NamedValue) (sqldriver.Rows, error) {
				return &mockOracleSQLRows{
					cols: idCols,
					vals: makeRow("Oracle Database 19c Enterprise Edition ", "19.3.0.0.0", "JHEMR", "JHEMR", "0", "JHEMR", " APP ", " APP ", "1", "3634", "FALSE"),
				}, nil
			},
		}
		c := newMockOracleConn(t, drv)
		if err := c.readIdentity(t.Context()); err != nil {
			t.Fatalf("readIdentity rejected quoted schema: %v", err)
		}
		id := c.Identity()
		if id.Product != "Oracle Database 19c Enterprise Edition" || id.Schema != " APP " || id.SessionUser != " APP " {
			t.Fatalf("expected display Product trimmed and verbatim Schema/SessionUser, got %+v", id)
		}
	})

	t.Run("accepts Oracle 12c Non-CDB (CON_NAME=NON$CDB, CON_ID=0) and user PDB (CON_ID>=3)", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			conName string
			conID   string
		}{
			{"12c Non-CDB", "NON$CDB", "0"},
			{"user PDB", "FREEPDB1", "3"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				drv := &mockOracleSQLDriver{
					wire: newFakeWireNetConn(),
					queryFn: func(string, []sqldriver.NamedValue) (sqldriver.Rows, error) {
						return &mockOracleSQLRows{
							cols: idCols,
							vals: makeRow("Oracle Database 19c", "19.3.0.0.0", "SVC", tc.conName, tc.conID, "DBU", "APPUSER", "APPUSER", "1", "42", "FALSE"),
						}, nil
					},
				}
				c := newMockOracleConn(t, drv)
				if err := c.readIdentity(t.Context()); err != nil {
					t.Fatalf("readIdentity rejected %s: %v", tc.name, err)
				}
			})
		}
	})

	t.Run("rejects CDB$ROOT, PDB$SEED, SYS, ISDBA=TRUE, and invalid/NULL CON_ID with specific messages", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			row         []sqldriver.Value
			wantMsgPart string
		}{
			{"CDB$ROOT by CON_ID=1", makeRow("Oracle Database 19c", "19.3.0.0.0", "ORCL", "CDB$ROOT", "1", "ORCL", "C##APP", "C##APP", "1", "10", "FALSE"), "CDB$ROOT"},
			{"CDB$ROOT by CON_NAME even if CON_ID=0", makeRow("Oracle Database 19c", "19.3.0.0.0", "ORCL", "CDB$ROOT", "0", "ORCL", "APP", "APP", "1", "10", "FALSE"), "CDB$ROOT"},
			{"PDB$SEED by CON_ID=2", makeRow("Oracle Database 19c", "19.3.0.0.0", "SEED", "PDB$SEED", "2", "ORCL", "APP", "APP", "1", "10", "FALSE"), "PDB$SEED"},
			{"PDB$SEED by CON_NAME even if CON_ID=0", makeRow("Oracle Database 19c", "19.3.0.0.0", "SEED", "PDB$SEED", "0", "ORCL", "APP", "APP", "1", "10", "FALSE"), "PDB$SEED"},
			{"SYS session user", makeRow("Oracle Database 19c", "19.3.0.0.0", "JHEMR", "JHEMR", "0", "JHEMR", "SYS", "SYS", "1", "10", "FALSE"), "SYS"},
			{"ISDBA TRUE", makeRow("Oracle Database 19c", "19.3.0.0.0", "JHEMR", "JHEMR", "0", "JHEMR", "APP", "APP", "1", "10", "TRUE"), "特权身份"},
			{"ISDBA empty/NULL", makeRow("Oracle Database 19c", "19.3.0.0.0", "JHEMR", "JHEMR", "0", "JHEMR", "APP", "APP", "1", "10", nil), "特权身份"},
			{"negative CON_ID", makeRow("Oracle Database 19c", "19.3.0.0.0", "JHEMR", "JHEMR", "-1", "JHEMR", "APP", "APP", "1", "10", "FALSE"), "容器身份"},
			{"NULL CON_ID", makeRow("Oracle Database 19c", "19.3.0.0.0", "JHEMR", "JHEMR", nil, "JHEMR", "APP", "APP", "1", "10", "FALSE"), "容器身份"},
			{"non-numeric CON_ID", makeRow("Oracle Database 19c", "19.3.0.0.0", "JHEMR", "JHEMR", "abc", "JHEMR", "APP", "APP", "1", "10", "FALSE"), "容器身份"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				drv := &mockOracleSQLDriver{
					wire: newFakeWireNetConn(),
					queryFn: func(string, []sqldriver.NamedValue) (sqldriver.Rows, error) {
						return &mockOracleSQLRows{cols: idCols, vals: tc.row}, nil
					},
				}
				c := newMockOracleConn(t, drv)
				appErr := requireCode(t, c.readIdentity(t.Context()), dto.ErrUnsupported)
				if !strings.Contains(appErr.Message, tc.wantMsgPart) {
					t.Fatalf("message = %q, want substring %q", appErr.Message, tc.wantMsgPart)
				}
			})
		}
	})

	t.Run("readOraclePhysicalTarget mirrors Non-CDB acceptance and CDB$ROOT/PDB$SEED rejection", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			conID   string
			conName string
			wantErr bool
		}{
			{"Non-CDB CON_ID=0", "0", "JHEMR", false},
			{"User PDB CON_ID=3", "3", "FREEPDB1", false},
			{"CDB$ROOT CON_ID=1", "1", "ROOT_ALIAS", true},
			{"PDB$SEED CON_ID=2", "2", "SEED_ALIAS", true},
			{"invalid CON_ID", "bad", "JHEMR", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				drv := &mockOracleSQLDriver{
					wire: newFakeWireNetConn(),
					queryFn: func(query string, _ []sqldriver.NamedValue) (sqldriver.Rows, error) {
						switch {
						case strings.Contains(query, "SYS_CONTEXT('USERENV', 'DB_UNIQUE_NAME')"):
							return &mockOracleSQLRows{
								cols: []string{"DB_UNIQUE_NAME", "CON_NAME", "CON_ID", "SERVICE_NAME", "SESSION_USER"},
								vals: []sqldriver.Value{"JHEMR", tc.conName, tc.conID, "JHEMR", "VIEW_YYXT"},
							}, nil
						case strings.Contains(query, "SYS.GLOBAL_NAME"):
							return &mockOracleSQLRows{cols: []string{"GLOBAL_NAME"}, vals: []sqldriver.Value{"JHEMR"}}, nil
						case strings.Contains(query, "SYS.ALL_USERS"):
							return &mockOracleSQLRows{cols: []string{"USER_ID"}, vals: []sqldriver.Value{int64(108)}}, nil
						case strings.Contains(query, "SYS.ALL_TABLES"):
							return &mockOracleSQLRows{
								cols: []string{"OBJECT_ID", "DATA_OBJECT_ID", "READ_ONLY", "TEMPORARY"},
								vals: []sqldriver.Value{int64(5001), int64(5001), "NO", "N"},
							}, nil
						default:
							return nil, errors.New("unexpected query: " + query)
						}
					},
				}
				c := newMockOracleConn(t, drv)
				pt, err := c.readOraclePhysicalTarget(t.Context(), c.session, "VIEW_YYXT", "ORDERS", 0, true)
				if tc.wantErr {
					requireCode(t, err, dto.ErrUnsupported)
					return
				}
				if err != nil {
					t.Fatalf("unexpected error for %s: %v", tc.name, err)
				}
				if pt.ConID != tc.conID || pt.ConName != tc.conName || pt.OwnerUserID != 108 || pt.ObjectID != 5001 {
					t.Fatalf("unexpected physical target: %+v", pt)
				}
			})
		}
	})
}

func TestClassifyTTCDecoderDesyncAsSessionLost(t *testing.T) {
	ae := classify(errors.New("TTC error: received code 17 during response reading"), false)
	if ae.Code != dto.ErrSessionLost || ae.Detail != "ttc: protocol desync" {
		t.Fatalf("expected ErrSessionLost with sanitized detail for TTC desync, got %+v", ae)
	}
	if strings.Contains(ae.Message, "17") || strings.Contains(ae.Detail, "17") {
		t.Fatalf("TTC error classification leaked raw error text: %+v", ae)
	}
	// Server-side ORA error must still take precedence over TTC text matching.
	oraErr := network.NewOracleError(942)
	oraAE := classify(oraErr, false)
	if oraAE.Code != dto.ErrNotFound || oraAE.Detail != "ORA-00942" {
		t.Fatalf("expected ORA-00942 ErrNotFound, got %+v", oraAE)
	}
}
