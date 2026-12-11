package native

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func addrs(s ...string) []netip.Addr {
	var out []netip.Addr
	for _, a := range s {
		out = append(out, netip.MustParseAddr(a))
	}

	return out
}

func TestPick(t *testing.T) {
	seen := map[netip.Addr]int{}
	for range 200 {
		seen[pick(addrs("::1", "127.0.0.1", "::ffff:127.0.0.2", "2001:db8::1"))]++
	}

	// IPv4 only, unmapped, and both addresses come up.
	require.ElementsMatch(t, addrs("127.0.0.1", "127.0.0.2"), keys(seen))

	require.Equal(t, netip.MustParseAddr("::1"), pick(addrs("::1")))
}

func keys(m map[netip.Addr]int) []netip.Addr {
	var out []netip.Addr
	for k := range m {
		out = append(out, k)
	}

	return out
}

func TestResolve(t *testing.T) {
	blocked := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fe80::/10"), netip.MustParsePrefix("::ffff:172.16.0.0/108")}

	for name, tc := range map[string]struct {
		host     string
		resolves []netip.Addr
		want     string
		code     int
		err      string
	}{
		"IPv4 literal":              {host: "11.0.0.1", want: "11.0.0.1"},
		"name":                      {host: "a.example", resolves: addrs("::1", "11.0.0.1"), want: "11.0.0.1"},
		"blocked literal":           {host: "10.1.2.3", code: 1110, err: "IP (10.1.2.3) is in a blacklisted range (10.0.0.0/8)"},
		"blocked mapped":            {host: "::ffff:10.1.2.3", code: 1110, err: "IP (10.1.2.3) is in a blacklisted range (10.0.0.0/8)"},
		"blocked by a mapped range": {host: "172.16.0.1", code: 1110, err: "IP (172.16.0.1) is in a blacklisted range (::ffff:172.16.0.0/108)"},
		"blocked zoned":             {host: "fe80::1%eth0", code: 1110, err: "IP (fe80::1) is in a blacklisted range (fe80::/10)"},
		"blocked after DNS":         {host: "a.example", resolves: addrs("10.1.2.3"), code: 1110, err: "IP (10.1.2.3) is in a blacklisted range (10.0.0.0/8)"},
		"blocked mapped by DNS":     {host: "a.example", resolves: addrs("::ffff:10.1.2.3"), code: 1110, err: "IP (10.1.2.3) is in a blacklisted range (10.0.0.0/8)"},
		"cluster.local":             {host: "a.cluster.local", code: 1111, err: "hostname (a.cluster.local) is in a blocked pattern (*.cluster.local)"},
		"cluster.local, deep":       {host: "A.b.Cluster.LOCAL", code: 1111, err: "hostname (A.b.Cluster.LOCAL) is in a blocked pattern (*.cluster.local)"},
		"cluster.local itself":      {host: "cluster.local", resolves: addrs("11.0.0.1"), want: "11.0.0.1"},
		"suffix of a label":         {host: "evilcluster.local", resolves: addrs("11.0.0.1"), want: "11.0.0.1"},
		"no address":                {host: "a.example", code: 1101, err: "dial tcp: lookup a.example: no such host"},
	} {
		t.Run(name, func(t *testing.T) {
			var lookups []string

			d := newDialer(blocked, func(_ context.Context, host string) ([]netip.Addr, error) {
				lookups = append(lookups, host)
				return tc.resolves, nil
			})

			ip, err := d.resolve(context.Background(), "tcp", tc.host)
			if tc.err != "" {
				require.EqualError(t, err, tc.err)
				require.Equal(t, tc.code, errorCode(context.Background(), err))

				if tc.code == 1111 {
					require.Empty(t, lookups, "a blocked name is never resolved")
				}

				return
			}

			require.NoError(t, err)
			require.Equal(t, tc.want, ip.String())
		})
	}
}

// TestTLSServerName sends https to two names, directly and through a CONNECT tunnel, each with a
// Host header that names the other one. The certificate names *.example.com, not b.example.
// TestTLSPhase covers the tls phase of a request whose handshake completes: it lies within
// blocked, next to connect.
func TestTLSPhase(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)

	c := newClient(newDialer(nil, nil), nil)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	c.Transport.(*http.Transport).TLSClientConfig.RootCAs = roots

	req, err := http.NewRequest(http.MethodGet, srv.URL, nil)
	require.NoError(t, err)

	res, err := (&run{Prober: &Prober{}, client: c}).send(req)
	require.NoError(t, err)
	require.NotEmpty(t, res.tls)
	require.Positive(t, res.phases.tls)
	require.GreaterOrEqual(t, res.phases.blocked, res.phases.connect+res.phases.tls)
}

func TestTLSServerName(t *testing.T) {
	var tunnels atomic.Int32

	names := make(chan string, 1)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.TLS = &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
		names <- h.ServerName
		return nil, nil
	}}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())

	// The proxy tunnels every CONNECT to srv.
	px := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tunnels.Add(1)

		up, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer up.Close()

		c, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			return
		}
		defer c.Close()

		_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(up, c) }()

		_, _ = io.Copy(c, up)
	}))
	t.Cleanup(px.Close)

	pxURL, err := url.Parse(px.URL)
	require.NoError(t, err)

	for name, proxy := range map[string]func(*http.Request) (*url.URL, error){"direct": nil, "tunnel": http.ProxyURL(pxURL)} {
		t.Run(name, func(t *testing.T) {
			c := newClient(newDialer(nil, func(context.Context, string) ([]netip.Addr, error) { return addrs("127.0.0.1"), nil }), proxy)
			roots := x509.NewCertPool()
			roots.AddCert(srv.Certificate())
			c.Transport.(*http.Transport).TLSClientConfig.RootCAs = roots

			for host, other := range map[string]string{"a.example.com": "b.example", "b.example": "a.example.com"} {
				req, err := http.NewRequest(http.MethodGet, "https://"+host+":"+port+"/", nil)
				require.NoError(t, err)

				req.Host = other
				resp, err := c.Do(req)

				require.Equal(t, host, <-names)

				if host == "a.example.com" {
					require.NoError(t, err)
					require.NoError(t, resp.Body.Close())
				} else {
					var wrong x509.HostnameError
					require.ErrorAs(t, err, &wrong)
				}
			}
		})
	}

	require.Equal(t, int32(2), tunnels.Load())
}

type writeConn struct {
	net.Conn
	write func([]byte) (int, error)
}

func (c writeConn) Write(p []byte) (int, error) { return c.write(p) }

func TestSentBytesCountedFirst(t *testing.T) {
	d := newDialer(nil, nil)

	var during int64

	c := &countingConn{Conn: writeConn{write: func([]byte) (int, error) {
		during = d.sent.Load()
		return 2, errors.New("short write")
	}}, d: d}

	_, _ = c.Write([]byte("abcd"))

	require.Equal(t, int64(4), during, "counted while the write runs")
	require.Equal(t, int64(2), d.sent.Load(), "what was not sent is taken back")
}
