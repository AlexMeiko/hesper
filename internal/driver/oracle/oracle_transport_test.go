package oracle

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"hesper/internal/driver"
	"hesper/internal/dto"
	"hesper/internal/session"
	"hesper/internal/tunnel"
)

type oracleTestPKI struct {
	dir        string
	caCert     *x509.Certificate
	caKey      *ecdsa.PrivateKey
	caPath     string
	caPool     *x509.CertPool
	clientCert string
	clientKey  string
}

func generateOracleTestPKI(t *testing.T, caCN string) *oracleTestPKI {
	t.Helper()
	dir := t.TempDir()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: caCN},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create ca cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ca cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caPath, caPEM, 0o600); err != nil {
		t.Fatalf("write ca pem: %v", err)
	}
	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(caPEM)

	cliKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen client key: %v", err)
	}
	cliTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(10),
		Subject:      pkix.Name{CommonName: "oracle-mtls-client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	cliDER, err := x509.CreateCertificate(rand.Reader, cliTmpl, caCert, &cliKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("create client cert: %v", err)
	}
	cliCertPath := filepath.Join(dir, "client.pem")
	cliKeyPath := filepath.Join(dir, "client.key")
	if err := os.WriteFile(cliCertPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cliDER}), 0o600); err != nil {
		t.Fatalf("write client cert: %v", err)
	}
	cliKeyDER, err := x509.MarshalECPrivateKey(cliKey)
	if err != nil {
		t.Fatalf("marshal client key: %v", err)
	}
	if err := os.WriteFile(cliKeyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: cliKeyDER}), 0o600); err != nil {
		t.Fatalf("write client key: %v", err)
	}

	return &oracleTestPKI{
		dir:        dir,
		caCert:     caCert,
		caKey:      caKey,
		caPath:     caPath,
		caPool:     caPool,
		clientCert: cliCertPath,
		clientKey:  cliKeyPath,
	}
}

func (p *oracleTestPKI) issueServerCert(t *testing.T, cn string, dnsNames []string, ips []net.IP) tls.Certificate {
	t.Helper()
	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen server key: %v", err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatalf("rand serial: %v", err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dnsNames,
		IPAddresses:  ips,
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, p.caCert, &srvKey.PublicKey, p.caKey)
	if err != nil {
		t.Fatalf("create server cert: %v", err)
	}
	srvKeyDER, err := x509.MarshalECPrivateKey(srvKey)
	if err != nil {
		t.Fatalf("marshal server key: %v", err)
	}
	cert, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: srvKeyDER}),
	)
	if err != nil {
		t.Fatalf("load server keypair: %v", err)
	}
	return cert
}

type oracleMemKV struct {
	mu   sync.Mutex
	vals map[string]string
}

func newOracleMemKV() *oracleMemKV {
	return &oracleMemKV{vals: make(map[string]string)}
}

func (m *oracleMemKV) GetKV(_ context.Context, key string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.vals[key]
	return v, ok, nil
}

func (m *oracleMemKV) SetKV(_ context.Context, key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.vals[key] = value
	return nil
}

type directTCPIPPayload struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

type oracleTestSSHServer struct {
	host        string
	port        int
	addr        string
	algorithm   string
	fingerprint string
	ln          net.Listener

	mu           sync.Mutex
	serverConns  []*ssh.ServerConn
	forwarded    []string
	channelCount atomic.Int32
}

func startOracleTestSSHServer(t *testing.T, password string, route func(destAddr string) string) *oracleTestSSHServer {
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
	srv := &oracleTestSSHServer{
		host:        h,
		port:        p,
		addr:        ln.Addr().String(),
		algorithm:   signer.PublicKey().Type(),
		fingerprint: ssh.FingerprintSHA256(signer.PublicKey()),
		ln:          ln,
	}
	t.Cleanup(func() {
		srv.dropAll()
		_ = ln.Close()
	})

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if string(pass) == password {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("invalid ssh password")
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
				srv.serverConns = append(srv.serverConns, sc)
				srv.mu.Unlock()
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for ch := range chans {
					if ch.ChannelType() != "direct-tcpip" {
						_ = ch.Reject(ssh.UnknownChannelType, "unsupported channel")
						continue
					}
					var p directTCPIPPayload
					if err := ssh.Unmarshal(ch.ExtraData(), &p); err != nil {
						_ = ch.Reject(ssh.ConnectionFailed, "bad payload")
						continue
					}
					reqTarget := net.JoinHostPort(p.DestAddr, strconv.Itoa(int(p.DestPort)))
					srv.channelCount.Add(1)
					srv.mu.Lock()
					srv.forwarded = append(srv.forwarded, reqTarget)
					srv.mu.Unlock()

					dialTarget := reqTarget
					if route != nil {
						if mapped := route(reqTarget); mapped != "" {
							dialTarget = mapped
						}
					}
					up, derr := net.DialTimeout("tcp", dialTarget, 3*time.Second)
					if derr != nil {
						_ = ch.Reject(ssh.ConnectionFailed, derr.Error())
						continue
					}
					channel, creqs, aerr := ch.Accept()
					if aerr != nil {
						_ = up.Close()
						continue
					}
					go ssh.DiscardRequests(creqs)
					go func() {
						defer channel.Close()
						defer up.Close()
						var wg sync.WaitGroup
						wg.Add(2)
						go func() {
							defer wg.Done()
							_, _ = io.Copy(up, channel)
							if tc, ok := up.(*net.TCPConn); ok {
								_ = tc.CloseWrite()
							}
						}()
						go func() {
							defer wg.Done()
							_, _ = io.Copy(channel, up)
							_ = channel.CloseWrite()
						}()
						wg.Wait()
					}()
				}
			}(raw)
		}
	}()

	return srv
}

func (s *oracleTestSSHServer) dropAll() {
	s.mu.Lock()
	conns := append([]*ssh.ServerConn(nil), s.serverConns...)
	s.serverConns = nil
	s.mu.Unlock()
	for _, sc := range conns {
		_ = sc.Close()
	}
}

func (s *oracleTestSSHServer) forwardedTargets() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.forwarded...)
}

func readTNSConnectPayload(conn net.Conn) (string, error) {
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	readPacket := func() (uint8, []byte, error) {
		head := make([]byte, 8)
		if _, err := io.ReadFull(conn, head); err != nil {
			return 0, nil, err
		}
		length := int(binary.BigEndian.Uint16(head[0:2]))
		if length < 8 {
			return 0, nil, fmt.Errorf("short TNS packet length %d", length)
		}
		body := make([]byte, length-8)
		if _, err := io.ReadFull(conn, body); err != nil {
			return 0, nil, err
		}
		return head[4], append(head, body...), nil
	}

	pckType, raw, err := readPacket()
	if err != nil {
		return "", err
	}
	if pckType != 1 {
		return "", fmt.Errorf("expected TNS CONNECT packet (1), got %d", pckType)
	}
	if len(raw) < 28 {
		return "", fmt.Errorf("short TNS CONNECT packet (%d bytes)", len(raw))
	}
	dataOffset := int(binary.BigEndian.Uint16(raw[26:28]))
	if len(raw) > dataOffset {
		return string(raw[dataOffset:]), nil
	}
	// Long CONNECT_DATA is sent by go-ora in an immediately following TNS DATA packet.
	pckType2, raw2, err := readPacket()
	if err != nil {
		return "", err
	}
	if pckType2 != 6 || len(raw2) < 10 {
		return "", fmt.Errorf("expected TNS DATA packet (6), got %d (%d bytes)", pckType2, len(raw2))
	}
	return string(raw2[10:]), nil
}

func tnsRefusePacket(errCode int) []byte {
	msg := fmt.Sprintf("(DESCRIPTION=(TMP=)(VSNNUM=0)(ERR=%d))", errCode)
	total := 12 + len(msg)
	out := make([]byte, total)
	binary.BigEndian.PutUint16(out[0:2], uint16(total))
	out[4] = 4 // REFUSE
	out[8] = 0x22
	out[9] = 0x00
	binary.BigEndian.PutUint16(out[10:12], uint16(len(msg)))
	copy(out[12:], msg)
	return out
}

func tnsRedirectPacket(addr string) []byte {
	total := 10 + len(addr)
	out := make([]byte, total)
	binary.BigEndian.PutUint16(out[0:2], uint16(total))
	out[4] = 5 // REDIRECT
	binary.BigEndian.PutUint16(out[8:10], uint16(len(addr)))
	copy(out[10:], addr)
	return out
}

type tlsTNSObservation struct {
	handshakeErr    error
	state           tls.ConnectionState
	tnsConnectData  string
	decryptedBytes  int
}

func awaitTLSTNSObservation(t *testing.T, obsCh <-chan tlsTNSObservation) tlsTNSObservation {
	t.Helper()
	select {
	case obs := <-obsCh:
		return obs
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for TLS TNS server observation")
		return tlsTNSObservation{}
	}
}

func startTLSTNSServer(t *testing.T, srvTLS *tls.Config, reply func(payload string) []byte) (addr string, port int, obsCh <-chan tlsTNSObservation) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("tcp listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	_, pStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ = strconv.Atoi(pStr)
	ch := make(chan tlsTNSObservation, 8)

	go func() {
		for {
			raw, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(rawConn net.Conn) {
				defer rawConn.Close()
				tc := tls.Server(rawConn, srvTLS)
				_ = tc.SetDeadline(time.Now().Add(3 * time.Second))
				obs := tlsTNSObservation{}
				if herr := tc.Handshake(); herr != nil {
					obs.handshakeErr = herr
					ch <- obs
					// Send a clean TCP FIN after the TLS alert and drain client bytes
					// so Windows TCP does not race with an immediate RST before the client reads the alert.
					if tcpConn, ok := rawConn.(*net.TCPConn); ok {
						_ = tcpConn.CloseWrite()
					}
					_, _ = io.Copy(io.Discard, rawConn)
					return
				}
				obs.state = tc.ConnectionState()
				payload, rerr := readTNSConnectPayload(tc)
				if rerr == nil {
					obs.tnsConnectData = payload
					obs.decryptedBytes = len(payload)
					if reply != nil {
						if resp := reply(payload); len(resp) > 0 {
							_, _ = tc.Write(resp)
						}
					}
				}
				ch <- obs
			}(raw)
		}
	}()
	return ln.Addr().String(), port, ch
}

// startTCPTLSProxy terminates real TLS/mTLS and pipes decrypted bytes to upstreamAddr (real Oracle Free).
func startTCPTLSProxy(t *testing.T, srvTLS *tls.Config, upstreamAddr string) (addr string, port int, handshakeCount *atomic.Int32, lastState func() tls.ConnectionState) {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srvTLS)
	if err != nil {
		t.Fatalf("tls proxy listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	_, pStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ = strconv.Atoi(pStr)

	var count atomic.Int32
	var stateMu sync.Mutex
	var saved tls.ConnectionState

	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func(client net.Conn) {
				defer client.Close()
				tc := client.(*tls.Conn)
				_ = tc.SetDeadline(time.Now().Add(5 * time.Second))
				if err := tc.Handshake(); err != nil {
					return
				}
				_ = tc.SetDeadline(time.Time{})
				count.Add(1)
				stateMu.Lock()
				saved = tc.ConnectionState()
				stateMu.Unlock()

				up, derr := net.DialTimeout("tcp", upstreamAddr, 5*time.Second)
				if derr != nil {
					return
				}
				defer up.Close()
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					_, _ = io.Copy(up, tc)
					if u, ok := up.(*net.TCPConn); ok {
						_ = u.CloseWrite()
					}
				}()
				go func() {
					defer wg.Done()
					_, _ = io.Copy(tc, up)
					_ = tc.CloseWrite()
				}()
				wg.Wait()
			}(c)
		}
	}()
	return ln.Addr().String(), port, &count, func() tls.ConnectionState {
		stateMu.Lock()
		defer stateMu.Unlock()
		return saved
	}
}

func TestOracleTransportModeLabels(t *testing.T) {
	cases := []struct {
		tlsMode string
		mTLS    bool
		viaSSH  bool
		want    string
	}{
		{"disable", false, false, "TCP"},
		{"disable", false, true, "SSH+TCP"},
		{"verify-full", false, false, "TCPS (verify-full)"},
		{"verify-full", true, false, "TCPS (mTLS)"},
		{"verify-full", false, true, "SSH+TCPS (verify-full)"},
		{"verify-full", true, true, "SSH+TCPS (mTLS)"},
	}
	for _, tc := range cases {
		if got := oracleTransportMode(tc.tlsMode, tc.mTLS, tc.viaSSH); got != tc.want {
			t.Errorf("oracleTransportMode(%q, mTLS=%v, ssh=%v) = %q, want %q",
				tc.tlsMode, tc.mTLS, tc.viaSSH, got, tc.want)
		}
	}
}

func TestOracleTLSConfigClonedAndServerNamePinned(t *testing.T) {
	pki := generateOracleTestPKI(t, "Oracle Clone CA")
	tlsDTO := dto.TLSConfig{
		Mode:       "verify-full",
		CACertPath: pki.caPath,
		CertPath:   pki.clientCert,
		KeyPath:    pki.clientKey,
	}
	c1, err := buildOracleTLSConfig(tlsDTO, "oracle-db.internal")
	if err != nil {
		t.Fatalf("buildOracleTLSConfig 1: %v", err)
	}
	c2, err := buildOracleTLSConfig(tlsDTO, "oracle-db.internal")
	if err != nil {
		t.Fatalf("buildOracleTLSConfig 2: %v", err)
	}
	if c1 == c2 {
		t.Fatal("buildOracleTLSConfig must return a distinct cloned *tls.Config per connection")
	}
	c1.ServerName = "mutated-by-driver.test"
	if c2.ServerName != "oracle-db.internal" || c2.InsecureSkipVerify || c2.MinVersion < tls.VersionTLS12 || len(c2.Certificates) != 1 {
		t.Fatalf("cloned tls.Config polluted or misconfigured: ServerName=%q InsecureSkipVerify=%v MinVersion=%x certs=%d",
			c2.ServerName, c2.InsecureSkipVerify, c2.MinVersion, len(c2.Certificates))
	}
}

func TestOracleClientCertObserverDistinguishesOneWayVsMTLS(t *testing.T) {
	pki := generateOracleTestPKI(t, "Oracle Observer CA")
	pkiOther := generateOracleTestPKI(t, "Oracle Other Client CA")
	dbCert := pki.issueServerCert(t, "oracle-db.internal", []string{"oracle-db.internal"}, nil)
	tlsDTO := dto.TLSConfig{
		Mode:       "verify-full",
		CACertPath: pki.caPath,
		CertPath:   pki.clientCert,
		KeyPath:    pki.clientKey,
	}

	runHandshake := func(t *testing.T, clientAuth tls.ClientAuthType, clientCAs *x509.CertPool) (bool, tls.ConnectionState) {
		t.Helper()
		clientCfg, err := buildOracleTLSConfig(tlsDTO, "oracle-db.internal")
		if err != nil {
			t.Fatalf("buildOracleTLSConfig: %v", err)
		}
		var clientCertSent atomic.Bool
		attachClientCertObserver(clientCfg, &clientCertSent)
		if len(clientCfg.Certificates) != 0 || clientCfg.GetClientCertificate == nil {
			t.Fatal("attachClientCertObserver must clear static Certificates and install GetClientCertificate")
		}

		cConn, sConn := net.Pipe()
		t.Cleanup(func() {
			_ = cConn.Close()
			_ = sConn.Close()
		})

		srvErrCh := make(chan error, 1)
		srvStateCh := make(chan tls.ConnectionState, 1)
		go func() {
			srvTLS := tls.Server(sConn, &tls.Config{
				MinVersion:   tls.VersionTLS12,
				Certificates: []tls.Certificate{dbCert},
				ClientAuth:   clientAuth,
				ClientCAs:    clientCAs,
			})
			err := srvTLS.Handshake()
			srvStateCh <- srvTLS.ConnectionState()
			srvErrCh <- err
		}()

		cliTLS := tls.Client(cConn, clientCfg.Clone())
		if err := cliTLS.Handshake(); err != nil {
			t.Fatalf("client TLS handshake: %v", err)
		}
		if err := <-srvErrCh; err != nil {
			t.Fatalf("server TLS handshake: %v", err)
		}
		return clientCertSent.Load(), <-srvStateCh
	}

	t.Run("one-way server NoClientCert reports TCPS (verify-full) even when client keypair configured", func(t *testing.T) {
		sent, state := runHandshake(t, tls.NoClientCert, pki.caPool)
		if sent || len(state.PeerCertificates) != 0 {
			t.Fatalf("expected no client cert sent to NoClientCert server: sent=%v peers=%d", sent, len(state.PeerCertificates))
		}
		if got := oracleTransportMode("verify-full", sent, false); got != "TCPS (verify-full)" {
			t.Fatalf("direct mode = %q, want TCPS (verify-full)", got)
		}
		if got := oracleTransportMode("verify-full", sent, true); got != "SSH+TCPS (verify-full)" {
			t.Fatalf("ssh mode = %q, want SSH+TCPS (verify-full)", got)
		}
	})

	t.Run("optional-auth server VerifyClientCertIfGiven with incompatible ClientCAs skips client cert and reports TCPS (verify-full)", func(t *testing.T) {
		sent, state := runHandshake(t, tls.VerifyClientCertIfGiven, pkiOther.caPool)
		if sent || len(state.PeerCertificates) != 0 {
			t.Fatalf("expected incompatible client cert skipped for VerifyClientCertIfGiven server: sent=%v peers=%d", sent, len(state.PeerCertificates))
		}
		if got := oracleTransportMode("verify-full", sent, false); got != "TCPS (verify-full)" {
			t.Fatalf("direct mode = %q, want TCPS (verify-full)", got)
		}
		if got := oracleTransportMode("verify-full", sent, true); got != "SSH+TCPS (verify-full)" {
			t.Fatalf("ssh mode = %q, want SSH+TCPS (verify-full)", got)
		}
	})

	t.Run("mTLS server RequireAndVerifyClientCert reports TCPS (mTLS)", func(t *testing.T) {
		sent, state := runHandshake(t, tls.RequireAndVerifyClientCert, pki.caPool)
		if !sent || len(state.PeerCertificates) != 1 || state.PeerCertificates[0].Subject.CommonName != "oracle-mtls-client" {
			t.Fatalf("expected client cert sent to mTLS server: sent=%v peers=%d", sent, len(state.PeerCertificates))
		}
		if got := oracleTransportMode("verify-full", sent, false); got != "TCPS (mTLS)" {
			t.Fatalf("direct mode = %q, want TCPS (mTLS)", got)
		}
		if got := oracleTransportMode("verify-full", sent, true); got != "SSH+TCPS (mTLS)" {
			t.Fatalf("ssh mode = %q, want SSH+TCPS (mTLS)", got)
		}
	})
}

func TestOracleTCPSVerifyFullAndMTLSHandshake(t *testing.T) {
	pkiA := generateOracleTestPKI(t, "Oracle Test CA A")
	pkiB := generateOracleTestPKI(t, "Oracle Test CA B")
	dbCertA := pkiA.issueServerCert(t, "oracle-db.internal", []string{"oracle-db.internal"}, nil)
	wrongHostCertA := pkiA.issueServerCert(t, "other-db.internal", []string{"other-db.internal"}, nil)
	wrongCACertB := pkiB.issueServerCert(t, "oracle-db.internal", []string{"oracle-db.internal"}, nil)

	t.Run("valid verify-full one-way CA succeeds through go-ora TCPS", func(t *testing.T) {
		srvAddr, srvPort, obsCh := startTLSTNSServer(t, &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{dbCertA},
			ClientAuth:   tls.NoClientCert,
		}, func(string) []byte { return tnsRefusePacket(12514) })

		var dialCount atomic.Int32
		var dialedAddr string
		o := Opener{dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialCount.Add(1)
			dialedAddr = addr
			return (&net.Dialer{}).DialContext(ctx, network, srvAddr)
		}}
		cfg := testConfig()
		cfg.Host = "oracle-db.internal"
		cfg.Port = srvPort
		cfg.TLS = dto.TLSConfig{Mode: "verify-full", CACertPath: pkiA.caPath}

		_, err := o.Open(t.Context(), cfg)
		ae := requireCode(t, err, dto.ErrConnectionFailed)
		if ae.Detail != "ORA-12514" {
			t.Fatalf("expected decrypted ORA-12514 after TCPS handshake, got %+v", ae)
		}
		if dialCount.Load() != 1 || dialedAddr != net.JoinHostPort("oracle-db.internal", strconv.Itoa(srvPort)) {
			t.Fatalf("unexpected dial behavior: count=%d addr=%q", dialCount.Load(), dialedAddr)
		}
		obs := awaitTLSTNSObservation(t, obsCh)
		if obs.handshakeErr != nil || !obs.state.HandshakeComplete || obs.state.ServerName != "oracle-db.internal" {
			t.Fatalf("server TLS observation failed: %+v", obs)
		}
		if !strings.Contains(obs.tnsConnectData, "(PROTOCOL=tcps)") || !strings.Contains(obs.tnsConnectData, "(ssl_server_dn_match=yes)") {
			t.Fatalf("decrypted TNS CONNECT missing TCPS flags: %q", obs.tnsConnectData)
		}
	})

	t.Run("valid mTLS presents client certificate verified by server", func(t *testing.T) {
		srvAddr, srvPort, obsCh := startTLSTNSServer(t, &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{dbCertA},
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    pkiA.caPool,
		}, func(string) []byte { return tnsRefusePacket(12514) })

		var dialCount atomic.Int32
		o := Opener{dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			dialCount.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, srvAddr)
		}}
		cfg := testConfig()
		cfg.Host = "oracle-db.internal"
		cfg.Port = srvPort
		cfg.TLS = dto.TLSConfig{
			Mode:       "verify-full",
			CACertPath: pkiA.caPath,
			CertPath:   pkiA.clientCert,
			KeyPath:    pkiA.clientKey,
		}

		_, err := o.Open(t.Context(), cfg)
		ae := requireCode(t, err, dto.ErrConnectionFailed)
		if ae.Detail != "ORA-12514" {
			t.Fatalf("expected decrypted ORA-12514 after mTLS handshake, got %+v", ae)
		}
		if dialCount.Load() != 1 {
			t.Fatalf("expected single dial, got %d", dialCount.Load())
		}
		obs := awaitTLSTNSObservation(t, obsCh)
		if obs.handshakeErr != nil || !obs.state.HandshakeComplete || len(obs.state.PeerCertificates) != 1 ||
			obs.state.PeerCertificates[0].Subject.CommonName != "oracle-mtls-client" {
			t.Fatalf("server did not verify expected mTLS client cert: %+v", obs)
		}
	})

	t.Run("wrong CA fails closed with zero TCP fallback", func(t *testing.T) {
		srvAddr, srvPort, obsCh := startTLSTNSServer(t, &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{wrongCACertB},
		}, func(string) []byte { return tnsRefusePacket(12514) })

		var dialCount atomic.Int32
		o := Opener{dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			dialCount.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, srvAddr)
		}}
		cfg := testConfig()
		cfg.Host = "oracle-db.internal"
		cfg.Port = srvPort
		cfg.TLS = dto.TLSConfig{Mode: "verify-full", CACertPath: pkiA.caPath}

		_, err := o.Open(t.Context(), cfg)
		ae := requireCode(t, err, dto.ErrConnectionFailed)
		if ae.Detail != "tls: unknown authority" {
			t.Fatalf("expected tls: unknown authority, got %+v", ae)
		}
		if dialCount.Load() != 1 {
			t.Fatalf("TCPS failure must never retry or fall back to TCP, dialCount=%d", dialCount.Load())
		}
		obs := awaitTLSTNSObservation(t, obsCh)
		if obs.decryptedBytes != 0 {
			t.Fatalf("client sent %d TNS bytes despite untrusted CA", obs.decryptedBytes)
		}
	})

	t.Run("wrong hostname SAN mismatch fails closed with zero TCP fallback", func(t *testing.T) {
		srvAddr, srvPort, obsCh := startTLSTNSServer(t, &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{wrongHostCertA},
		}, func(string) []byte { return tnsRefusePacket(12514) })

		var dialCount atomic.Int32
		o := Opener{dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			dialCount.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, srvAddr)
		}}
		cfg := testConfig()
		cfg.Host = "oracle-db.internal"
		cfg.Port = srvPort
		cfg.TLS = dto.TLSConfig{Mode: "verify-full", CACertPath: pkiA.caPath}

		_, err := o.Open(t.Context(), cfg)
		ae := requireCode(t, err, dto.ErrConnectionFailed)
		if ae.Detail != "tls: hostname mismatch" {
			t.Fatalf("expected tls: hostname mismatch, got %+v", ae)
		}
		if dialCount.Load() != 1 {
			t.Fatalf("hostname mismatch must never retry or fall back to TCP, dialCount=%d", dialCount.Load())
		}
		obs := awaitTLSTNSObservation(t, obsCh)
		if obs.decryptedBytes != 0 {
			t.Fatalf("client sent %d TNS bytes despite SAN mismatch", obs.decryptedBytes)
		}
	})

	for _, ver := range []struct {
		name       string
		max        uint16
		wantDetail string
	}{
		{"TLS1.2", tls.VersionTLS12, "tls: remote alert: handshake failure"},
		{"TLS1.3", tls.VersionTLS13, "tls: remote alert: certificate required"},
	} {
		t.Run("missing client cert rejected by mTLS server ("+ver.name+") with zero TCP fallback", func(t *testing.T) {
			srvAddr, srvPort, obsCh := startTLSTNSServer(t, &tls.Config{
				MinVersion:   ver.max,
				MaxVersion:   ver.max,
				Certificates: []tls.Certificate{dbCertA},
				ClientAuth:   tls.RequireAndVerifyClientCert,
				ClientCAs:    pkiA.caPool,
			}, func(string) []byte { return tnsRefusePacket(12514) })

			var dialCount atomic.Int32
			o := Opener{dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				dialCount.Add(1)
				return (&net.Dialer{}).DialContext(ctx, network, srvAddr)
			}}
			cfg := testConfig()
			cfg.Host = "oracle-db.internal"
			cfg.Port = srvPort
			cfg.TLS = dto.TLSConfig{Mode: "verify-full", CACertPath: pkiA.caPath}

			_, err := o.Open(t.Context(), cfg)
			ae := requireCode(t, err, dto.ErrConnectionFailed)
			const wantMsg = "Oracle TCPS TLS 握手被服务端拒绝 (请检查客户端证书/私钥或服务端信任链)"
			if ae.Message != wantMsg || ae.Detail != ver.wantDetail {
				t.Fatalf("expected client-cert alert diagnostic msg=%q detail=%q, got msg=%q detail=%q",
					wantMsg, ver.wantDetail, ae.Message, ae.Detail)
			}
			if dialCount.Load() != 1 {
				t.Fatalf("missing client cert must never fall back to TCP, dialCount=%d", dialCount.Load())
			}
			obs := awaitTLSTNSObservation(t, obsCh)
			if obs.handshakeErr == nil || obs.decryptedBytes != 0 {
				t.Fatalf("expected server handshake failure and 0 decrypted TNS bytes, got %+v", obs)
			}
		})
	}

	t.Run("plaintext TCP server rejected under TCPS verify-full with zero TCP fallback", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen plain: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		_, pStr, _ := net.SplitHostPort(ln.Addr().String())
		plainPort, _ := strconv.Atoi(pStr)
		go func() {
			for {
				c, aerr := ln.Accept()
				if aerr != nil {
					return
				}
				go func(conn net.Conn) {
					defer conn.Close()
					_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
					buf := make([]byte, 4096)
					_, _ = conn.Read(buf)
					_, _ = conn.Write(tnsRefusePacket(12514))
					// Wait for client to close after seeing non-TLS bytes so Windows TCP
					// does not emit an immediate RST before the client reads the response.
					_, _ = io.Copy(io.Discard, conn)
				}(c)
			}
		}()

		var dialCount atomic.Int32
		o := Opener{dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			dialCount.Add(1)
			return (&net.Dialer{}).DialContext(ctx, network, ln.Addr().String())
		}}
		cfg := testConfig()
		cfg.Host = "oracle-db.internal"
		cfg.Port = plainPort
		cfg.TLS = dto.TLSConfig{Mode: "verify-full", CACertPath: pkiA.caPath}

		_, err = o.Open(t.Context(), cfg)
		ae := requireCode(t, err, dto.ErrConnectionFailed)
		if ae.Detail != "tls: non-tls server response" {
			t.Fatalf("expected tls: non-tls server response (never ORA-12514 fallback), got %+v", ae)
		}
		if dialCount.Load() != 1 {
			t.Fatalf("expected single dial with zero plaintext fallback, got %d", dialCount.Load())
		}
	})

	t.Run("TCPS listener REDIRECT fails closed on both other host and same host", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			dest func(port int) string
		}{
			{"different host", func(int) string { return "(ADDRESS=(PROTOCOL=tcps)(HOST=evil.redirect.test)(PORT=2484))" }},
			{"same host and port", func(port int) string {
				return fmt.Sprintf("(ADDRESS=(PROTOCOL=tcps)(HOST=oracle-db.internal)(PORT=%d))", port)
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var srvPort int
				srvAddr, port, _ := startTLSTNSServer(t, &tls.Config{
					MinVersion:   tls.VersionTLS12,
					Certificates: []tls.Certificate{dbCertA},
				}, func(string) []byte { return tnsRedirectPacket(tc.dest(srvPort)) })
				srvPort = port

				var dialCount atomic.Int32
				o := Opener{dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
					dialCount.Add(1)
					return (&net.Dialer{}).DialContext(ctx, network, srvAddr)
				}}
				cfg := testConfig()
				cfg.Host = "oracle-db.internal"
				cfg.Port = srvPort
				cfg.TLS = dto.TLSConfig{Mode: "verify-full", CACertPath: pkiA.caPath}

				_, err := o.Open(t.Context(), cfg)
				requireCode(t, err, dto.ErrUnsupported)
				if dialCount.Load() != 1 {
					t.Fatalf("redirect must not reach underlying dialer a second time, dialCount=%d", dialCount.Load())
				}
			})
		}
	})
}

func TestOracleSSHDirectTCPIPAndTCPSHostnamePinning(t *testing.T) {
	pkiA := generateOracleTestPKI(t, "Oracle SSH+TCPS CA")
	// Cert valid ONLY for oracle-db.internal (NOT 127.0.0.1 and NOT bastion.example.test).
	dbOnlyCert := pkiA.issueServerCert(t, "oracle-db.internal", []string{"oracle-db.internal"}, nil)
	// Cert valid ONLY for SSH bastion / loopback (must be rejected when cfg.Host is oracle-db.internal!).
	bastionOnlyCert := pkiA.issueServerCert(t, "bastion.example.test", []string{"bastion.example.test"}, []net.IP{net.ParseIP("127.0.0.1")})

	newTunnelDialer := func(t *testing.T, sshSrv *oracleTestSSHServer) (*tunnel.Manager, tunnel.DialFunc, uint64) {
		t.Helper()
		kv := newOracleMemKV()
		mgr := tunnel.NewManager(kv, nil)
		t.Cleanup(mgr.CloseAll)
		if err := mgr.TrustHostKey(t.Context(), sshSrv.addr, sshSrv.algorithm, sshSrv.fingerprint); err != nil {
			t.Fatalf("TrustHostKey: %v", err)
		}
		dialFn, gen, err := mgr.AcquireDialer(t.Context(), "oracle-ssh-conn", 1, tunnel.SSHConfig{
			Host:           sshSrv.host,
			Port:           sshSrv.port,
			Username:       "bastion-user",
			AuthMethod:     "password",
			Password:       "bastion-secret",
			ConnectTimeout: 5 * time.Second,
		})
		if err != nil {
			t.Fatalf("AcquireDialer: %v", err)
		}
		return mgr, dialFn, gen
	}

	t.Run("SSH+TCPS verify-full verifies DB hostname oracle-db.internal not SSH host", func(t *testing.T) {
		tlsAddr, tlsPort, obsCh := startTLSTNSServer(t, &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{dbOnlyCert},
		}, func(string) []byte { return tnsRefusePacket(12514) })

		expectedTarget := net.JoinHostPort("oracle-db.internal", strconv.Itoa(tlsPort))
		sshSrv := startOracleTestSSHServer(t, "bastion-secret", func(dest string) string {
			if dest == expectedTarget {
				return tlsAddr
			}
			return ""
		})
		_, dialFn, gen := newTunnelDialer(t, sshSrv)

		cfg := testConfig()
		cfg.Host = "oracle-db.internal"
		cfg.Port = tlsPort
		cfg.TLS = dto.TLSConfig{Mode: "verify-full", CACertPath: pkiA.caPath}
		cfg.DialContext = dialFn
		cfg.TunnelGen = gen

		_, err := NewOpener().Open(t.Context(), cfg)
		ae := requireCode(t, err, dto.ErrConnectionFailed)
		if ae.Detail != "ORA-12514" {
			t.Fatalf("expected ORA-12514 over SSH+TCPS, got %+v", ae)
		}
		targets := sshSrv.forwardedTargets()
		if len(targets) != 1 || targets[0] != expectedTarget {
			t.Fatalf("SSH direct-tcpip targets=%v, want [%s]", targets, expectedTarget)
		}
		obs := awaitTLSTNSObservation(t, obsCh)
		if obs.handshakeErr != nil || !obs.state.HandshakeComplete || obs.state.ServerName != "oracle-db.internal" {
			t.Fatalf("SSH+TCPS TLS observation failed: %+v", obs)
		}
	})

	t.Run("SSH+TCPS mTLS authenticates client cert and DB hostname over SSH", func(t *testing.T) {
		tlsAddr, tlsPort, obsCh := startTLSTNSServer(t, &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{dbOnlyCert},
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    pkiA.caPool,
		}, func(string) []byte { return tnsRefusePacket(12514) })

		expectedTarget := net.JoinHostPort("oracle-db.internal", strconv.Itoa(tlsPort))
		sshSrv := startOracleTestSSHServer(t, "bastion-secret", func(dest string) string {
			if dest == expectedTarget {
				return tlsAddr
			}
			return ""
		})
		_, dialFn, gen := newTunnelDialer(t, sshSrv)

		cfg := testConfig()
		cfg.Host = "oracle-db.internal"
		cfg.Port = tlsPort
		cfg.TLS = dto.TLSConfig{
			Mode:       "verify-full",
			CACertPath: pkiA.caPath,
			CertPath:   pkiA.clientCert,
			KeyPath:    pkiA.clientKey,
		}
		cfg.DialContext = dialFn
		cfg.TunnelGen = gen

		_, err := NewOpener().Open(t.Context(), cfg)
		ae := requireCode(t, err, dto.ErrConnectionFailed)
		if ae.Detail != "ORA-12514" {
			t.Fatalf("expected ORA-12514 over SSH+TCPS mTLS, got %+v", ae)
		}
		obs := awaitTLSTNSObservation(t, obsCh)
		if obs.handshakeErr != nil || len(obs.state.PeerCertificates) != 1 ||
			obs.state.PeerCertificates[0].Subject.CommonName != "oracle-mtls-client" ||
			obs.state.ServerName != "oracle-db.internal" {
			t.Fatalf("SSH+TCPS mTLS observation failed: %+v", obs)
		}
	})

	t.Run("SSH+TCPS rejects cert issued only to SSH bastion or 127.0.0.1", func(t *testing.T) {
		tlsAddr, tlsPort, obsCh := startTLSTNSServer(t, &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{bastionOnlyCert},
		}, func(string) []byte { return tnsRefusePacket(12514) })

		expectedTarget := net.JoinHostPort("oracle-db.internal", strconv.Itoa(tlsPort))
		sshSrv := startOracleTestSSHServer(t, "bastion-secret", func(dest string) string {
			if dest == expectedTarget {
				return tlsAddr
			}
			return ""
		})
		_, dialFn, gen := newTunnelDialer(t, sshSrv)

		cfg := testConfig()
		cfg.Host = "oracle-db.internal"
		cfg.Port = tlsPort
		cfg.TLS = dto.TLSConfig{Mode: "verify-full", CACertPath: pkiA.caPath}
		cfg.DialContext = dialFn
		cfg.TunnelGen = gen

		_, err := NewOpener().Open(t.Context(), cfg)
		ae := requireCode(t, err, dto.ErrConnectionFailed)
		if ae.Detail != "tls: hostname mismatch" {
			t.Fatalf("expected tls: hostname mismatch when server cert only matches 127.0.0.1/bastion, got %+v", ae)
		}
		if sshSrv.channelCount.Load() != 1 {
			t.Fatalf("expected exactly 1 SSH direct-tcpip dial (zero TCP fallback), got %d", sshSrv.channelCount.Load())
		}
		obs := awaitTLSTNSObservation(t, obsCh)
		if obs.decryptedBytes != 0 {
			t.Fatalf("client sent %d TNS bytes despite hostname mismatch over SSH", obs.decryptedBytes)
		}
	})

	t.Run("SSH+TCPS listener REDIRECT fails closed with single direct-tcpip channel", func(t *testing.T) {
		tlsAddr, tlsPort, _ := startTLSTNSServer(t, &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{dbOnlyCert},
		}, func(string) []byte {
			return tnsRedirectPacket("(ADDRESS=(PROTOCOL=tcps)(HOST=redirected.internal)(PORT=2484))")
		})

		expectedTarget := net.JoinHostPort("oracle-db.internal", strconv.Itoa(tlsPort))
		sshSrv := startOracleTestSSHServer(t, "bastion-secret", func(dest string) string {
			if dest == expectedTarget {
				return tlsAddr
			}
			return ""
		})
		_, dialFn, gen := newTunnelDialer(t, sshSrv)

		cfg := testConfig()
		cfg.Host = "oracle-db.internal"
		cfg.Port = tlsPort
		cfg.TLS = dto.TLSConfig{Mode: "verify-full", CACertPath: pkiA.caPath}
		cfg.DialContext = dialFn
		cfg.TunnelGen = gen

		_, err := NewOpener().Open(t.Context(), cfg)
		requireCode(t, err, dto.ErrUnsupported)
		if sshSrv.channelCount.Load() != 1 {
			t.Fatalf("redirect over SSH must not open second direct-tcpip channel, got %d", sshSrv.channelCount.Load())
		}
	})
}

type stubOracleTunnelOpener struct {
	mu          sync.Mutex
	seenGens    []uint64
	openedConns []*Conn
}

func (o *stubOracleTunnelOpener) Type() dto.EngineType { return dto.EngineOracle }

func (o *stubOracleTunnelOpener) Open(_ context.Context, cfg driver.ResolvedConfig) (driver.Conn, error) {
	if _, _, err := connectURL(cfg); err != nil {
		return nil, err
	}
	mode := oracleTransportMode(
		driver.NormalizeTLSMode(cfg.TLS.Mode),
		strings.TrimSpace(cfg.TLS.CertPath) != "" && strings.TrimSpace(cfg.TLS.KeyPath) != "",
		cfg.DialContext != nil || cfg.TunnelGen != 0,
	)
	drv := &mockOracleSQLDriver{wire: newFakeWireNetConn()}
	db := sql.OpenDB(drv)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(0)
	sess, err := db.Conn(context.Background())
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	c := &Conn{
		route:         cfg.Database,
		transportMode: mode,
		active:        make(chan struct{}, 1),
		db:            db,
		session:       sess,
		identity: Identity{
			Product:            "Oracle AI Database 26ai Free",
			Version:            "23.26.4.0.0",
			Service:            "freepdb1",
			PDB:                "FREEPDB1",
			ContainerID:        "3",
			DatabaseUniqueName: "FREE",
			SessionUser:        strings.ToUpper(cfg.Username),
			Schema:             strings.ToUpper(cfg.Username),
			Instance:           "1",
			SID:                "42",
		},
	}
	c.wire.Store(driver.NewTrackedConn(drv.wire))
	o.mu.Lock()
	o.seenGens = append(o.seenGens, cfg.TunnelGen)
	o.openedConns = append(o.openedConns, c)
	o.mu.Unlock()
	return c, nil
}

func TestOracleTunnelGenLossRetiresTabAndMetaSessions(t *testing.T) {
	sshSrv := startOracleTestSSHServer(t, "ssh-pass", nil)
	kv := newOracleMemKV()

	var sessMgr *session.Manager
	lostCh := make(chan uint64, 4)
	tunMgr := tunnel.NewManager(kv, func(connID string, lostGen uint64) {
		if sessMgr != nil {
			sessMgr.MarkConnectionLost(connID, lostGen)
		}
		select {
		case lostCh <- lostGen:
		default:
		}
	})
	tunMgr.KeepaliveInterval = 250 * time.Millisecond
	tunMgr.KeepaliveTimeout = 2 * time.Second
	t.Cleanup(tunMgr.CloseAll)

	if err := tunMgr.TrustHostKey(t.Context(), sshSrv.addr, sshSrv.algorithm, sshSrv.fingerprint); err != nil {
		t.Fatalf("TrustHostKey: %v", err)
	}

	opener := &stubOracleTunnelOpener{}
	reg := driver.NewRegistry()
	reg.Register(opener)

	resolver := func(ctx context.Context, connID, overrideDB string) (driver.ResolvedConfig, error) {
		dialFn, gen, err := tunMgr.AcquireDialer(ctx, connID, 1, tunnel.SSHConfig{
			Host:           sshSrv.host,
			Port:           sshSrv.port,
			Username:       "bastion",
			AuthMethod:     "password",
			Password:       "ssh-pass",
			ConnectTimeout: 3 * time.Second,
		})
		if err != nil {
			return driver.ResolvedConfig{}, err
		}
		db := "FREEPDB1"
		if overrideDB != "" {
			db = overrideDB
		}
		return driver.ResolvedConfig{
			ConnectionID: connID,
			Engine:       dto.EngineOracle,
			Host:         "oracle-db.internal",
			Port:         2484,
			Username:     "app_user",
			Password:     "oracle-pw",
			Database:     db,
			ReadOnly:     true,
			TLS:          dto.TLSConfig{Mode: "verify-full"},
			DialContext:  dialFn,
			TunnelGen:    gen,
		}, nil
	}

	sessMgr = session.NewManager(reg, resolver)
	t.Cleanup(sessMgr.CloseAll)

	// Open Track A metadata connection and Track B tab session on tunnel gen 1.
	var metaMode string
	if err := sessMgr.WithMetaConn(t.Context(), "ora-1", "FREEPDB1", func(conn driver.Conn) error {
		f, err := conn.ServerFact(t.Context())
		if err != nil {
			return err
		}
		metaMode = f.TransportMode
		return nil
	}); err != nil {
		t.Fatalf("WithMetaConn: %v", err)
	}
	if metaMode != "SSH+TCPS (verify-full)" {
		t.Fatalf("meta TransportMode = %q, want SSH+TCPS (verify-full)", metaMode)
	}

	ts, err := sessMgr.GetOrCreateTabSession(t.Context(), "ora-tab-1", "ora-1", "FREEPDB1", "")
	if err != nil {
		t.Fatalf("GetOrCreateTabSession: %v", err)
	}
	info1 := ts.Info()
	if info1.TransportMode != "SSH+TCPS (verify-full)" || info1.SessionState != dto.SessionAliveIdle {
		t.Fatalf("unexpected initial tab info: %+v", info1)
	}

	opener.mu.Lock()
	if len(opener.seenGens) < 2 || opener.seenGens[0] == 0 || opener.seenGens[0] != opener.seenGens[1] {
		opener.mu.Unlock()
		t.Fatalf("expected Track A and Track B to share positive tunnelGen, got %v", opener.seenGens)
	}
	gen1 := opener.seenGens[0]
	opener.mu.Unlock()

	// Drop the SSH server connection to force real tunnel loss!
	sshSrv.dropAll()
	select {
	case lostGen := <-lostCh:
		if lostGen != gen1 {
			t.Fatalf("lostGen=%d, want %d", lostGen, gen1)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for tunnel loss callback")
	}

	// Track B tab must be retired to SessionLost with bumped SessionEpoch.
	infoLost := ts.Info()
	if infoLost.SessionState != dto.SessionLost || infoLost.SessionEpoch <= info1.SessionEpoch {
		t.Fatalf("tab did not retire on tunnelGen loss: before=%+v after=%+v", info1, infoLost)
	}

	// Reconnecting Track A opens a fresh connection on a strictly higher TunnelGen.
	if err := sessMgr.WithMetaConn(t.Context(), "ora-1", "FREEPDB1", func(conn driver.Conn) error {
		return conn.Ping(t.Context())
	}); err != nil {
		t.Fatalf("WithMetaConn reconnect after tunnel loss: %v", err)
	}
	opener.mu.Lock()
	lastGen := opener.seenGens[len(opener.seenGens)-1]
	opener.mu.Unlock()
	if lastGen <= gen1 {
		t.Fatalf("expected new tunnelGen > %d after tunnel loss, got %d", gen1, lastGen)
	}
}
