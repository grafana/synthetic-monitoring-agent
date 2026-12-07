package cache

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// testTimeout is generous so that handshakes under -race on slow machines
// do not turn into flaky timeouts; the timeout itself is not under test.
const testTimeout = 5 * time.Second

type testCA struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	certPEM []byte
}

type testLeaf struct {
	certPEM []byte
	keyPEM  []byte
	serial  *big.Int
}

func newTestCA(t *testing.T, name string) *testCA {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber:          randomSerial(t),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return &testCA{
		cert:    cert,
		key:     key,
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
	}
}

func (ca *testCA) issueServer(t *testing.T, dnsNames ...string) testLeaf {
	t.Helper()

	return ca.issue(t, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "test server"},
		DNSNames:    dnsNames,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
}

func (ca *testCA) issueClient(t *testing.T, name string) testLeaf {
	t.Helper()

	return ca.issue(t, &x509.Certificate{
		Subject:     pkix.Name{CommonName: name},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
}

func (ca *testCA) issue(t *testing.T, tmpl *x509.Certificate) testLeaf {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl.SerialNumber = randomSerial(t)
	tmpl.NotBefore = time.Now().Add(-time.Hour)
	tmpl.NotAfter = time.Now().Add(time.Hour)
	tmpl.KeyUsage = x509.KeyUsageDigitalSignature

	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)

	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	return testLeaf{
		certPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		keyPEM:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
		serial:  tmpl.SerialNumber,
	}
}

func (l testLeaf) tlsCertificate(t *testing.T) tls.Certificate {
	t.Helper()

	cert, err := tls.X509KeyPair(l.certPEM, l.keyPEM)
	require.NoError(t, err)

	return cert
}

// writeTo writes the pair as cert/key files in dir and returns their paths.
func (l testLeaf) writeTo(t *testing.T, dir, name string) (string, string) {
	t.Helper()

	certFile := filepath.Join(dir, name+".crt")
	keyFile := filepath.Join(dir, name+".key")

	require.NoError(t, os.WriteFile(certFile, l.certPEM, 0o600))
	require.NoError(t, os.WriteFile(keyFile, l.keyPEM, 0o600))

	return certFile, keyFile
}

func randomSerial(t *testing.T) *big.Int {
	t.Helper()

	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	require.NoError(t, err)

	return n
}

func writeFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()

	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, data, 0o600))

	return path
}

// fakeMemcached is an in-process TLS server that speaks just enough of the
// memcached text protocol for the gomemcache client, and records the serial
// number of the client certificate presented in each completed handshake.
type fakeMemcached struct {
	listener net.Listener
	port     string

	mu      sync.Mutex
	serials []*big.Int
	items   map[string]fakeItem
	conns   map[net.Conn]struct{}
	wg      sync.WaitGroup
}

type fakeItem struct {
	flags string
	data  []byte
}

// pki is the set of certificates shared by the TLS tests: CA A signs the
// server certificate and the trusted client certificates; CA B is a CA the
// server does not trust.
type pki struct {
	dir                   string
	caA, caB              *testCA
	caAFile               string
	server                testLeaf
	clientA1, clientA2    testLeaf
	clientB1              testLeaf
	certA1File, keyA1File string
}

func newPKI(t *testing.T) *pki {
	t.Helper()

	p := &pki{dir: t.TempDir()}
	p.caA = newTestCA(t, "test CA A")
	p.caB = newTestCA(t, "test CA B")
	p.caAFile = writeFile(t, p.dir, "ca-a.crt", p.caA.certPEM)
	// No IP SAN on purpose: the client dials an IP, so verification only
	// succeeds if the server name comes from the configured host name.
	p.server = p.caA.issueServer(t, "localhost")
	p.clientA1 = p.caA.issueClient(t, "client A1")
	p.clientA2 = p.caA.issueClient(t, "client A2")
	p.clientB1 = p.caB.issueClient(t, "client B1")
	p.certA1File, p.keyA1File = p.clientA1.writeTo(t, p.dir, "client")

	return p
}

func (p *pki) serverTLSConfig(t *testing.T) *tls.Config {
	t.Helper()

	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(p.caA.cert)

	return &tls.Config{
		Certificates: []tls.Certificate{p.server.tlsCertificate(t)},
		ClientCAs:    clientCAs,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS12,
	}
}

func startFakeMemcached(t *testing.T, cfg *tls.Config) *fakeMemcached {
	t.Helper()

	l, err := tls.Listen("tcp", "127.0.0.1:0", cfg)
	require.NoError(t, err)

	_, port, err := net.SplitHostPort(l.Addr().String())
	require.NoError(t, err)

	s := &fakeMemcached{
		listener: l,
		port:     port,
		items:    make(map[string]fakeItem),
		conns:    make(map[net.Conn]struct{}),
	}

	s.wg.Add(1)

	go s.acceptLoop()

	t.Cleanup(s.close)

	return s
}

func (s *fakeMemcached) acceptLoop() {
	defer s.wg.Done()

	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}

		s.mu.Lock()
		s.conns[conn] = struct{}{}
		s.mu.Unlock()

		s.wg.Add(1)

		go s.serve(conn)
	}
}

func (s *fakeMemcached) close() {
	_ = s.listener.Close()

	s.mu.Lock()
	for conn := range s.conns {
		_ = conn.Close()
	}
	s.mu.Unlock()

	s.wg.Wait()
}

func (s *fakeMemcached) handshakeSerials() []*big.Int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]*big.Int(nil), s.serials...)
}

func (s *fakeMemcached) serve(conn net.Conn) {
	defer s.wg.Done()

	defer func() {
		_ = conn.Close()

		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
	}()

	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return
	}

	if err := tlsConn.Handshake(); err != nil {
		return
	}

	if peers := tlsConn.ConnectionState().PeerCertificates; len(peers) > 0 {
		s.mu.Lock()
		s.serials = append(s.serials, peers[0].SerialNumber)
		s.mu.Unlock()
	}

	rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))

	for {
		line, err := rw.ReadString('\n')
		if err != nil {
			return
		}

		if err := s.handle(rw, strings.Fields(line)); err != nil {
			return
		}

		if err := rw.Flush(); err != nil {
			return
		}
	}
}

func (s *fakeMemcached) handle(rw *bufio.ReadWriter, fields []string) error {
	if len(fields) == 0 {
		return errors.New("empty command")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case fields[0] == "set" && len(fields) == 5:
		n, err := strconv.Atoi(fields[4])
		if err != nil {
			return err
		}

		data := make([]byte, n+2) // value followed by \r\n
		if _, err := io.ReadFull(rw, data); err != nil {
			return err
		}

		s.items[fields[1]] = fakeItem{flags: fields[2], data: data[:n]}
		_, err = rw.WriteString("STORED\r\n")

		return err

	case fields[0] == "gets" && len(fields) >= 2:
		for _, key := range fields[1:] {
			if it, ok := s.items[key]; ok {
				if _, err := fmt.Fprintf(rw, "VALUE %s %s %d 1\r\n%s\r\n", key, it.flags, len(it.data), it.data); err != nil {
					return err
				}
			}
		}

		_, err := rw.WriteString("END\r\n")

		return err

	case fields[0] == "delete" && len(fields) == 2:
		reply := "NOT_FOUND\r\n"

		if _, ok := s.items[fields[1]]; ok {
			delete(s.items, fields[1])

			reply = "DELETED\r\n"
		}

		_, err := rw.WriteString(reply)

		return err

	case fields[0] == "version":
		_, err := rw.WriteString("VERSION fake\r\n")

		return err

	default:
		return fmt.Errorf("unsupported command %q", fields[0])
	}
}

// newTLSTestClient builds a client for the fake server, addressed by host name
// but resolved to 127.0.0.1 only, which is where the fake server listens.
func newTLSTestClient(t *testing.T, port string, tlsConfig *MemcachedTLSConfig) *MemcachedClient {
	t.Helper()

	resolver := newMockResolver()
	resolver.setResponse("localhost", "127.0.0.1")

	client, err := NewMemcachedClient(t.Context(), MemcachedConfig{
		Servers:  []string{net.JoinHostPort("localhost", port)},
		Logger:   testLogger(),
		Timeout:  testTimeout,
		Resolver: resolver,
		TLS:      tlsConfig,
	})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = client.Close()
		_ = client.mc.Close()
	})

	return client
}

func TestMemcachedTLSRoundTrip(t *testing.T) {
	p := newPKI(t)
	srv := startFakeMemcached(t, p.serverTLSConfig(t))

	client := newTLSTestClient(t, srv.port, &MemcachedTLSConfig{
		CAFile:   p.caAFile,
		CertFile: p.certA1File,
		KeyFile:  p.keyA1File,
	})

	require.NoError(t, client.Set(t.Context(), "k", "v", time.Minute))

	var got string

	require.NoError(t, client.Get(t.Context(), "k", &got))
	require.Equal(t, "v", got)

	require.NoError(t, client.Delete(t.Context(), "k"))
	require.ErrorIs(t, client.Get(t.Context(), "k", &got), ErrCacheMiss)
	require.NoError(t, client.mc.Ping())

	// All operations above reuse one pooled connection.
	require.Equal(t, []*big.Int{p.clientA1.serial}, srv.handshakeSerials())
}

func TestMemcachedTLSWithoutClientCert(t *testing.T) {
	p := newPKI(t)
	srv := startFakeMemcached(t, p.serverTLSConfig(t))

	client := newTLSTestClient(t, srv.port, &MemcachedTLSConfig{CAFile: p.caAFile})

	var got string

	err := client.Get(t.Context(), "k", &got)
	require.ErrorContains(t, err, "certificate required")
	require.Empty(t, srv.handshakeSerials())
}

func TestMemcachedTLSUntrustedClientCert(t *testing.T) {
	p := newPKI(t)
	srv := startFakeMemcached(t, p.serverTLSConfig(t))

	certFile, keyFile := p.clientB1.writeTo(t, p.dir, "client-b1")
	client := newTLSTestClient(t, srv.port, &MemcachedTLSConfig{
		CAFile:   p.caAFile,
		CertFile: certFile,
		KeyFile:  keyFile,
	})

	var got string

	err := client.Get(t.Context(), "k", &got)
	require.ErrorContains(t, err, "unknown certificate authority")
	require.Empty(t, srv.handshakeSerials())
}

func TestMemcachedTLSUntrustedServer(t *testing.T) {
	p := newPKI(t)
	srv := startFakeMemcached(t, p.serverTLSConfig(t))

	caBFile := writeFile(t, p.dir, "ca-b.crt", p.caB.certPEM)
	client := newTLSTestClient(t, srv.port, &MemcachedTLSConfig{
		CAFile:   caBFile,
		CertFile: p.certA1File,
		KeyFile:  p.keyA1File,
	})

	var got string

	err := client.Get(t.Context(), "k", &got)
	require.ErrorContains(t, err, "certificate signed by unknown authority")
}

func TestMemcachedTLSWrongServerName(t *testing.T) {
	p := newPKI(t)
	srv := startFakeMemcached(t, p.serverTLSConfig(t))

	client := newTLSTestClient(t, srv.port, &MemcachedTLSConfig{
		CAFile:     p.caAFile,
		CertFile:   p.certA1File,
		KeyFile:    p.keyA1File,
		ServerName: "other.example",
	})

	var got string

	err := client.Get(t.Context(), "k", &got)
	require.ErrorContains(t, err, "certificate is valid for localhost")
}

func TestMemcachedTLSRereadsClientCert(t *testing.T) {
	p := newPKI(t)
	srv := startFakeMemcached(t, p.serverTLSConfig(t))

	client := newTLSTestClient(t, srv.port, &MemcachedTLSConfig{
		CAFile:   p.caAFile,
		CertFile: p.certA1File,
		KeyFile:  p.keyA1File,
	})

	require.NoError(t, client.Set(t.Context(), "k", "v", time.Minute))

	// Replace the files in place and drop the pooled connection, so the
	// next operation needs a new handshake.
	p.clientA2.writeTo(t, p.dir, "client")
	require.NoError(t, client.mc.Close())

	var got string

	require.NoError(t, client.Get(t.Context(), "k", &got))
	require.Equal(t, "v", got)
	require.Equal(t, []*big.Int{p.clientA1.serial, p.clientA2.serial}, srv.handshakeSerials())
}

func TestMemcachedTLSUnreadableClientCertFailsDial(t *testing.T) {
	p := newPKI(t)
	srv := startFakeMemcached(t, p.serverTLSConfig(t))

	client := newTLSTestClient(t, srv.port, &MemcachedTLSConfig{
		CAFile:   p.caAFile,
		CertFile: p.certA1File,
		KeyFile:  p.keyA1File,
	})

	require.NoError(t, os.WriteFile(p.keyA1File, []byte("garbage"), 0o600))

	var got string

	err := client.Get(t.Context(), "k", &got)
	require.ErrorContains(t, err, "loading client certificate")
	require.Empty(t, srv.handshakeSerials())
}

func TestMemcachedTLSRereadsCAFile(t *testing.T) {
	p := newPKI(t)
	srv := startFakeMemcached(t, p.serverTLSConfig(t))

	// Start out trusting a CA that did not sign the server certificate.
	caFile := writeFile(t, p.dir, "ca.crt", p.caB.certPEM)
	client := newTLSTestClient(t, srv.port, &MemcachedTLSConfig{
		CAFile:   caFile,
		CertFile: p.certA1File,
		KeyFile:  p.keyA1File,
	})

	var got string

	require.ErrorContains(t, client.Get(t.Context(), "k", &got), "certificate signed by unknown authority")

	// A failed handshake leaves no pooled connection, so the next operation
	// dials again and must see the replaced CA file.
	writeFile(t, p.dir, "ca.crt", p.caA.certPEM)

	require.NoError(t, client.Set(t.Context(), "k", "v", time.Minute))
	require.NoError(t, client.Get(t.Context(), "k", &got))
	require.Equal(t, "v", got)
	require.Equal(t, []*big.Int{p.clientA1.serial}, srv.handshakeSerials())
}

func TestMemcachedTLSUnreadableCAFileFailsDial(t *testing.T) {
	p := newPKI(t)
	srv := startFakeMemcached(t, p.serverTLSConfig(t))

	caFile := writeFile(t, p.dir, "ca.crt", p.caA.certPEM)
	client := newTLSTestClient(t, srv.port, &MemcachedTLSConfig{
		CAFile:   caFile,
		CertFile: p.certA1File,
		KeyFile:  p.keyA1File,
	})

	writeFile(t, p.dir, "ca.crt", []byte("garbage"))

	var got string

	err := client.Get(t.Context(), "k", &got)
	require.ErrorContains(t, err, "no certificates found in CA file")
	require.Empty(t, srv.handshakeSerials())
}

func TestMemcachedTLSMinVersion(t *testing.T) {
	p := newPKI(t)
	cfg := p.serverTLSConfig(t)
	cfg.MaxVersion = tls.VersionTLS12
	srv := startFakeMemcached(t, cfg)

	client := newTLSTestClient(t, srv.port, &MemcachedTLSConfig{
		CAFile:   p.caAFile,
		CertFile: p.certA1File,
		KeyFile:  p.keyA1File,
	})

	var got string

	err := client.Get(t.Context(), "k", &got)
	require.ErrorContains(t, err, "protocol version")
}

func TestMemcachedTLSConfigErrors(t *testing.T) {
	p := newPKI(t)
	missing := filepath.Join(p.dir, "does-not-exist.crt")
	emptyCA := writeFile(t, p.dir, "empty.crt", nil)
	notPEM := writeFile(t, p.dir, "not-pem.crt", []byte("this is not a certificate\n"))
	_, otherKey := p.clientA2.writeTo(t, p.dir, "other")

	testcases := map[string]struct {
		config  MemcachedTLSConfig
		servers []string
		wantErr string
	}{
		"cert without key": {
			config:  MemcachedTLSConfig{CertFile: p.certA1File},
			servers: []string{"localhost:11211"},
			wantErr: "without a key file",
		},
		"key without cert": {
			config:  MemcachedTLSConfig{KeyFile: p.keyA1File},
			servers: []string{"localhost:11211"},
			wantErr: "without a cert file",
		},
		"mismatched cert and key": {
			config:  MemcachedTLSConfig{CertFile: p.certA1File, KeyFile: otherKey},
			servers: []string{"localhost:11211"},
			wantErr: "client certificate",
		},
		"missing cert file": {
			config:  MemcachedTLSConfig{CertFile: missing, KeyFile: p.keyA1File},
			servers: []string{"localhost:11211"},
			wantErr: "client certificate",
		},
		"missing CA file": {
			config:  MemcachedTLSConfig{CAFile: missing},
			servers: []string{"localhost:11211"},
			wantErr: "does-not-exist.crt",
		},
		"empty CA file": {
			config:  MemcachedTLSConfig{CAFile: emptyCA},
			servers: []string{"localhost:11211"},
			wantErr: "no certificates",
		},
		"CA file without certificates": {
			config:  MemcachedTLSConfig{CAFile: notPEM},
			servers: []string{"localhost:11211"},
			wantErr: "no certificates",
		},
		"different hosts": {
			config:  MemcachedTLSConfig{},
			servers: []string{"a:1", "b:1"},
			wantErr: "server name",
		},
		"empty host": {
			config:  MemcachedTLSConfig{},
			servers: []string{":11211"},
			wantErr: "server name",
		},
		"empty host first": {
			config:  MemcachedTLSConfig{},
			servers: []string{":11211", "a:11211"},
			wantErr: "server name",
		},
		"different IP literals": {
			config:  MemcachedTLSConfig{},
			servers: []string{"10.0.0.1:1", "10.0.0.2:1"},
			wantErr: "server name",
		},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			cfg, err := tc.config.tlsConfig(tc.servers)
			require.ErrorContains(t, err, tc.wantErr)
			require.Nil(t, cfg)
		})
	}
}

func TestMemcachedTLSConfigServerName(t *testing.T) {
	testcases := map[string]struct {
		servers    []string
		serverName string
		want       string
	}{
		"single host":                  {servers: []string{"cache.example.com:11211"}, want: "cache.example.com"},
		"trailing dot is trimmed":      {servers: []string{"cache.example.com.:11211"}, want: "cache.example.com"},
		"same host on several ports":   {servers: []string{"cache.example.com:1", "cache.example.com.:2"}, want: "cache.example.com"},
		"hosts differing only in case": {servers: []string{"Cache.example.com:1", "cache.example.com:1"}, want: "Cache.example.com"},
		"IPv4 literal":                 {servers: []string{"10.0.0.1:11211"}, want: "10.0.0.1"},
		"IPv6 literal":                 {servers: []string{"[::1]:11211"}, want: "::1"},
		"explicit name wins":           {servers: []string{"a:1", "b:1"}, serverName: "cache.example.com", want: "cache.example.com"},
		"explicit name over IP":        {servers: []string{"10.0.0.1:11211"}, serverName: "cache.example.com", want: "cache.example.com"},
		"explicit name used unchanged": {servers: []string{"a:1"}, serverName: "cache.example.com.", want: "cache.example.com."},
	}

	for name, tc := range testcases {
		t.Run(name, func(t *testing.T) {
			cfg, err := MemcachedTLSConfig{ServerName: tc.serverName}.tlsConfig(tc.servers)
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.ServerName)
			require.Equal(t, uint16(tls.VersionTLS13), cfg.MinVersion)
		})
	}
}

func TestMemcachedTLSConfigTrust(t *testing.T) {
	p := newPKI(t)

	t.Run("without CA file uses system roots", func(t *testing.T) {
		cfg, err := MemcachedTLSConfig{}.tlsConfig([]string{"localhost:1"})
		require.NoError(t, err)
		require.Nil(t, cfg.RootCAs)
		require.Nil(t, cfg.GetClientCertificate)
		require.Equal(t, uint16(tls.VersionTLS13), cfg.MinVersion)
	})

	t.Run("CA file is the only trust anchor", func(t *testing.T) {
		cfg, err := MemcachedTLSConfig{CAFile: p.caAFile}.tlsConfig([]string{"localhost:1"})
		require.NoError(t, err)

		want := x509.NewCertPool()
		want.AddCert(p.caA.cert)
		require.True(t, want.Equal(cfg.RootCAs))
	})

	t.Run("client certificate is read when the config is built", func(t *testing.T) {
		dir := t.TempDir()
		certFile, keyFile := p.clientA1.writeTo(t, dir, "client")
		c := MemcachedTLSConfig{CertFile: certFile, KeyFile: keyFile}

		cfg, err := c.tlsConfig([]string{"localhost:1"})
		require.NoError(t, err)
		require.Empty(t, cfg.Certificates)
		require.NotNil(t, cfg.GetClientCertificate)

		p.clientA2.writeTo(t, dir, "client")

		cert, err := cfg.GetClientCertificate(&tls.CertificateRequestInfo{})
		require.NoError(t, err)
		require.Equal(t, p.clientA1.tlsCertificate(t).Certificate, cert.Certificate)

		cfg, err = c.tlsConfig([]string{"localhost:1"})
		require.NoError(t, err)

		cert, err = cfg.GetClientCertificate(&tls.CertificateRequestInfo{})
		require.NoError(t, err)
		require.Equal(t, p.clientA2.tlsCertificate(t).Certificate, cert.Certificate)
	})
}

func TestNewMemcachedClientTLS(t *testing.T) {
	t.Run("plaintext when TLS is not configured", func(t *testing.T) {
		client, err := NewMemcachedClient(t.Context(), MemcachedConfig{
			Servers: []string{"127.0.0.1:11211"},
			Logger:  testLogger(),
		})
		require.NoError(t, err)
		require.Nil(t, client.mc.DialContext)
	})

	t.Run("TLS dialer when TLS is configured", func(t *testing.T) {
		client, err := NewMemcachedClient(t.Context(), MemcachedConfig{
			Servers: []string{"127.0.0.1:11211"},
			Logger:  testLogger(),
			TLS:     &MemcachedTLSConfig{},
		})
		require.NoError(t, err)
		require.NotNil(t, client.mc.DialContext)
	})

	t.Run("invalid TLS configuration", func(t *testing.T) {
		client, err := NewMemcachedClient(t.Context(), MemcachedConfig{
			Servers: []string{"127.0.0.1:11211"},
			Logger:  testLogger(),
			TLS:     &MemcachedTLSConfig{CertFile: "client.crt"},
		})
		require.ErrorContains(t, err, "memcached TLS configuration")
		require.Nil(t, client)
	})

	t.Run("server name comes from trimmed server list", func(t *testing.T) {
		p := newPKI(t)
		srv := startFakeMemcached(t, p.serverTLSConfig(t))

		resolver := newMockResolver()
		resolver.setResponse("localhost", "127.0.0.1")

		client, err := NewMemcachedClient(t.Context(), MemcachedConfig{
			Servers:  []string{"  " + net.JoinHostPort("localhost", srv.port) + " "},
			Logger:   testLogger(),
			Timeout:  testTimeout,
			Resolver: resolver,
			TLS:      &MemcachedTLSConfig{CAFile: p.caAFile, CertFile: p.certA1File, KeyFile: p.keyA1File},
		})
		require.NoError(t, err)

		t.Cleanup(func() {
			_ = client.Close()
			_ = client.mc.Close()
		})

		require.NoError(t, client.Set(t.Context(), "k", "v", time.Minute))

		var got string

		require.NoError(t, client.Get(t.Context(), "k", &got))
		require.Equal(t, "v", got)
	})
}

// TestMemcachedTLSIntegration runs against a real memcached that requires
// client certificates. MEMCACHED_TLS_ADDR is its host:port and
// MEMCACHED_TLS_CERT_DIR holds ca.crt, client.crt and client.key.
func TestMemcachedTLSIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test in short mode")
	}

	addr := os.Getenv("MEMCACHED_TLS_ADDR")
	dir := os.Getenv("MEMCACHED_TLS_CERT_DIR")

	if addr == "" || dir == "" {
		t.Skip("MEMCACHED_TLS_ADDR and MEMCACHED_TLS_CERT_DIR are not set")
	}

	newClient := func(t *testing.T, tlsConfig *MemcachedTLSConfig) *MemcachedClient {
		t.Helper()

		client, err := NewMemcachedClient(t.Context(), MemcachedConfig{
			Servers:  []string{addr},
			Logger:   testLogger(),
			Timeout:  testTimeout,
			Resolver: ipv4Resolver{},
			TLS:      tlsConfig,
		})
		require.NoError(t, err)

		t.Cleanup(func() {
			_ = client.Close()
			_ = client.mc.Close()
		})

		return client
	}

	caFile := filepath.Join(dir, "ca.crt")
	key := fmt.Sprintf("test:tls:%d", time.Now().UnixNano())

	t.Run("with client certificate", func(t *testing.T) {
		client := newClient(t, &MemcachedTLSConfig{
			CAFile:   caFile,
			CertFile: filepath.Join(dir, "client.crt"),
			KeyFile:  filepath.Join(dir, "client.key"),
		})

		require.NoError(t, client.Set(t.Context(), key, "v", time.Minute))

		var got string

		require.NoError(t, client.Get(t.Context(), key, &got))
		require.Equal(t, "v", got)
		require.NoError(t, client.Delete(t.Context(), key))
	})

	t.Run("without client certificate", func(t *testing.T) {
		client := newClient(t, &MemcachedTLSConfig{CAFile: caFile})

		var got string

		err := client.Get(t.Context(), key, &got)
		require.ErrorContains(t, err, "certificate required")
	})
}

// ipv4Resolver avoids picking an IPv6 address for "localhost" when the test
// server only listens on IPv4.
type ipv4Resolver struct{}

func (ipv4Resolver) LookupIP(ctx context.Context, _, host string) ([]net.IP, error) {
	return net.DefaultResolver.LookupIP(ctx, "ip4", host)
}
