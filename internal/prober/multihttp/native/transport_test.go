package native_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http/httpproxy"

	"github.com/grafana/synthetic-monitoring-agent/internal/model"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native"
	"github.com/grafana/synthetic-monitoring-agent/internal/testhelper"
	sm "github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

// probeWith does one run of check with network, and resolves every host name to 127.0.0.1.
func probeWith(t *testing.T, check model.Check, network native.Network) outcome {
	t.Helper()

	ctx, cancel := testhelper.Context(context.Background(), t)
	t.Cleanup(cancel)

	p, err := native.NewProber(ctx, check, zerolog.Nop(), http.Header{}, network)
	require.NoError(t, err)

	p.SetLookup(func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	})

	return runProbe(ctx, t, p)
}

func (o outcome) value(name string) float64 {
	return o.series[name][0].value
}

type countingListener struct {
	net.Listener
	read, written atomic.Int64
}

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	return &serverConn{c, l}, err
}

type serverConn struct {
	net.Conn
	l *countingListener
}

func (c *serverConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.l.read.Add(int64(n))

	return n, err
}

func (c *serverConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.l.written.Add(int64(n))

	return n, err
}

func TestByteCounts(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 10000)))
	}))
	ln := &countingListener{Listener: srv.Listener}
	srv.Listener = ln
	srv.Start()

	post := get(srv.URL + "/b")
	post.Request.Method = sm.HttpMethod_POST
	post.Request.Body = &sm.HttpRequestBody{ContentType: "text/plain", Payload: []byte("a body")}

	o := probeCheck(t, checkOf(get(srv.URL+"/a"), post))
	require.True(t, o.ok, o.logs.msgs())

	srv.Close() // waits until the server wrote and read everything

	// Both connections, headers and bodies: what the server saw, to the byte.
	require.Equal(t, float64(ln.read.Load()), o.value("probe_data_sent_bytes"))
	require.Equal(t, float64(ln.written.Load()), o.value("probe_data_received_bytes"))
	require.Greater(t, o.value("probe_data_received_bytes"), 20000.0)
}

func TestByteCountsTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)

	// The certificate is not trusted, so the run fails after the handshake, whose bytes count.
	o := probeCheck(t, checkOf(get(srv.URL)))
	require.False(t, o.ok)
	require.Greater(t, o.value("probe_data_sent_bytes"), 100.0)
	require.Greater(t, o.value("probe_data_received_bytes"), 500.0) // the server certificate
}

func TestBlockedDestination(t *testing.T) {
	srv := newRecorder(t, nil)

	o := probeWith(t, checkOf(get(srv.URL)), native.Network{BlockedNets: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}})
	require.False(t, o.ok)
	require.Empty(t, srv.requests())

	ev := o.logs.event("Request error")
	require.Equal(t, 1110, ev["code"])
	require.Equal(t, "IP (127.0.0.1) is in a blacklisted range (127.0.0.0/8)", ev["error"])
	require.Equal(t, 0.0, o.value("probe_data_sent_bytes"))
}

// TestStalledHandshake checks that a TLS handshake the server never answers ends with the run.
func TestStalledHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	check := checkOf(get("https://" + ln.Addr().String()))
	check.Timeout = 1000

	require.False(t, probeCheck(t, check).ok)

	c, err := ln.Accept() // the kernel accepted the connection; the client hello waits in it
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })

	// A connection that outlived the run would hit the deadline instead of EOF.
	require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = io.Copy(io.Discard, c)
	require.NoError(t, err)
}

// proxy is a fake forward proxy: it answers each request itself and records it.
type proxy struct {
	*httptest.Server

	mu   sync.Mutex
	seen []string
}

func newProxy(t *testing.T) *proxy {
	p := &proxy{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.seen = append(p.seen, r.Method+" "+r.RequestURI)
		p.mu.Unlock()

		if r.Method == http.MethodConnect {
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	t.Cleanup(p.Close)

	return p
}

func (p *proxy) requests() []string {
	p.mu.Lock()
	defer p.mu.Unlock()

	return append([]string(nil), p.seen...)
}

// fromEnv is the proxy function that http.ProxyFromEnvironment would make of these variables.
func fromEnv(c httpproxy.Config) func(*http.Request) (*url.URL, error) {
	f := c.ProxyFunc()
	return func(r *http.Request) (*url.URL, error) { return f(r.URL) }
}

func TestProxy(t *testing.T) {
	direct := newRecorder(t, nil)
	_, port, _ := net.SplitHostPort(direct.Listener.Addr().String())

	t.Run("http and https", func(t *testing.T) {
		px := newProxy(t)
		o := probeWith(t, checkOf(get("http://a.example/x?q=1"), get("https://b.example/y")),
			native.Network{Proxy: fromEnv(httpproxy.Config{HTTPProxy: px.URL, HTTPSProxy: px.URL})})

		// The https entry opens a tunnel, which the fake proxy refuses.
		require.False(t, o.ok)
		require.Equal(t, []string{"GET http://a.example/x?q=1", "CONNECT b.example:443"}, px.requests())
		require.Greater(t, o.value("probe_data_sent_bytes"), 0.0)
		require.Greater(t, o.value("probe_data_received_bytes"), 0.0)
	})

	t.Run("no proxy", func(t *testing.T) {
		px := newProxy(t)
		before := len(direct.requests())

		o := probeWith(t, checkOf(get("http://direct.example:"+port+"/d")),
			native.Network{Proxy: fromEnv(httpproxy.Config{HTTPProxy: px.URL, NoProxy: "direct.example"})})
		require.True(t, o.ok, o.logs.msgs())
		require.Empty(t, px.requests())
		require.Len(t, direct.requests(), before+1)
	})

	// The proxy dials the target, so the target is checked before the request goes to the proxy.
	t.Run("blocked target", func(t *testing.T) {
		for name, tc := range map[string]struct {
			entry *sm.MultiHttpEntry
			code  int
		}{
			"IP in the URL":     {get("http://10.1.2.3/"), 1110},
			"IP in Host header": {&sm.MultiHttpEntry{Request: &sm.MultiHttpEntryRequest{Url: "http://a.example/", Headers: []*sm.HttpHeader{{Name: "Host", Value: "10.1.2.3"}}}}, 1110},
			"http name":         {get("http://a.cluster.local/"), 1111},
			"https name":        {get("https://a.cluster.local/"), 1111},
		} {
			t.Run(name, func(t *testing.T) {
				px := newProxy(t)
				o := probeWith(t, checkOf(tc.entry), native.Network{
					BlockedNets: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
					Proxy:       fromEnv(httpproxy.Config{HTTPProxy: px.URL, HTTPSProxy: px.URL}),
				})

				require.False(t, o.ok)
				require.Empty(t, px.requests())
				require.Equal(t, tc.code, o.logs.event("Request error")["code"], o.logs.msgs())
			})
		}
	})

	t.Run("blocked proxy address", func(t *testing.T) {
		px := newProxy(t)
		o := probeWith(t, checkOf(get("http://a.example/")), native.Network{
			BlockedNets: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
			Proxy:       fromEnv(httpproxy.Config{HTTPProxy: px.URL}),
		})

		require.False(t, o.ok)
		require.Empty(t, px.requests())
		require.Equal(t, 1110, o.logs.event("Request error")["code"])
		require.Equal(t, "proxyconnect tcp: IP (127.0.0.1) is in a blacklisted range (127.0.0.0/8)", o.logs.event("Request error")["error"])
	})
}

func TestCookieRules(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/set" {
			for _, c := range []string{
				"host=1; Path=/",
				"dom=1; Domain=example.com; Path=/",
				"sub=1; Path=/sub",
				"sec=1; Secure; Path=/",
				"old=1; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT",
			} {
				w.Header().Add("Set-Cookie", c)
			}
		}
	})
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	at := func(host, path string) *sm.MultiHttpEntry { return get("http://" + host + ":" + port + path) }

	o := probeWith(t, checkOf(
		at("a.example.com", "/set"),
		at("a.example.com", "/"),
		at("a.example.com", "/sub"),
		at("b.example.com", "/"),
		at("example.net", "/"),
	), native.Network{})
	require.True(t, o.ok, o.logs.msgs())

	var got []string
	for _, r := range srv.requests() {
		got = append(got, r.host+r.path+" "+r.header.Get("Cookie"))
	}

	require.Equal(t, []string{
		"a.example.com:" + port + "/set ",
		"a.example.com:" + port + "/ host=1; dom=1",           // no Secure cookie over http, no expired cookie
		"a.example.com:" + port + "/sub sub=1; host=1; dom=1", // the longer path first
		"b.example.com:" + port + "/ dom=1",                   // a host cookie stays on its host
		"example.net:" + port + "/ ",
	}, got)
}
