package cache

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
)

// MemcachedTLSConfig enables TLS for connections to memcached servers.
type MemcachedTLSConfig struct {
	// CAFile is a PEM bundle used to verify the server. Empty means the system roots.
	CAFile string
	// CertFile is a PEM client certificate, for servers that require client certificates.
	// It is re-read for every new connection, so it can be replaced without a restart.
	CertFile string
	// KeyFile is the PEM private key for CertFile.
	KeyFile string
	// ServerName is the name verified against the server certificate. Empty means the
	// host shared by all configured servers.
	ServerName string
}

func (c MemcachedTLSConfig) tlsConfig(servers []string) (*tls.Config, error) {
	serverName, err := c.serverName(servers)
	if err != nil {
		return nil, err
	}

	cfg := &tls.Config{
		MinVersion: tls.VersionTLS13,
		ServerName: serverName,
	}

	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("reading CA file: %w", err)
		}

		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificates found in CA file %q", c.CAFile)
		}

		cfg.RootCAs = pool
	}

	switch {
	case c.CertFile != "" && c.KeyFile == "":
		return nil, errors.New("client certificate file set without a key file")
	case c.CertFile == "" && c.KeyFile != "":
		return nil, errors.New("client key file set without a cert file")
	case c.CertFile != "":
		// Loading once here surfaces a bad path or mismatched pair at startup
		// rather than on the first cache operation.
		if _, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile); err != nil {
			return nil, fmt.Errorf("loading client certificate: %w", err)
		}

		certFile, keyFile := c.CertFile, c.KeyFile
		cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			cert, err := tls.LoadX509KeyPair(certFile, keyFile)
			if err != nil {
				return nil, fmt.Errorf("loading client certificate: %w", err)
			}

			return &cert, nil
		}
	}

	return cfg, nil
}

// serverName picks the name to verify. It cannot be derived from the dial
// address because the client connects to resolved IP addresses.
func (c MemcachedTLSConfig) serverName(servers []string) (string, error) {
	if c.ServerName != "" {
		return c.ServerName, nil
	}

	var name string

	for i, server := range servers {
		host, _, err := net.SplitHostPort(server)
		if err != nil {
			return "", fmt.Errorf("invalid server address %q: %w", server, err)
		}

		host = strings.TrimSuffix(host, ".")

		switch {
		case i == 0:
			name = host
		case !strings.EqualFold(host, name):
			return "", fmt.Errorf("servers %v have different hosts, an explicit TLS server name is required", servers)
		}
	}

	if name == "" {
		return "", errors.New("cannot derive a TLS server name: no server host configured")
	}

	return name, nil
}
