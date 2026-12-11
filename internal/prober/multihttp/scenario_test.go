package multihttp_test

// Each scenario runs one multihttp check against a fake server through the
// agent's scraper, the same path that publishes real runs. Timings, sent bytes,
// the fake server's ports and the k6 binary's name and version are masked in the
// diff with k6, as they change from run to run or between binaries. See
// testdata/scenarios/README.md for the file format and what a run must give.

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/synthetic-monitoring-agent/internal/k6runner"
	"github.com/grafana/synthetic-monitoring-agent/internal/model"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober/logger"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native"
	"github.com/grafana/synthetic-monitoring-agent/internal/scraper"
	"github.com/grafana/synthetic-monitoring-agent/internal/testhelper"
	sm "github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type scenario struct {
	Description string               `json:"description"`
	Timeout     *int64               `json:"timeout"` // the check timeout in ms; 10000 when absent
	Basic       bool                 `json:"basicMetrics"`
	Settings    sm.MultiHttpSettings `json:"settings"`
	Routes      map[string]reply     `json:"routes"`
	Expect      expectation          `json:"expect"`
	Native      *expectation         `json:"expectNative"` // the native outcome, where it differs from k6 on purpose
}

type reply struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
	Raw     []byte            `json:"base64"` // the body bytes, sent as is in place of body
	Gzip    bool              `json:"gzip"`
	Delay   int64             `json:"delay"` // ms before the reply
	Abort   bool              `json:"abort"` // reset the stream (HTTP/2) or close the connection, with no reply
}

type expectation struct {
	Success  bool              `json:"success"`
	Checks   checkTotals       `json:"checks"`
	Requests []expectedRequest `json:"requests"`
}

type checkTotals struct {
	Pass float64 `json:"pass"`
	Fail float64 `json:"fail"`
}

type expectedRequest struct {
	Route   string            `json:"route"`
	Headers map[string]string `json:"headers"`
	Query   map[string]string `json:"query"`
	Raw     string            `json:"rawQuery"` // the query as sent, compared exactly when set
	Body    string            `json:"body"`
	Proto   string            `json:"proto"` // the protocol as received, compared when set
}

type recordedRequest struct {
	route  string
	header http.Header
	query  url.Values
	raw    string
	body   []byte
	proto  string
	sni    string
	conn   net.Conn
}

type connKey struct{}

type recorder struct {
	mu   sync.Mutex
	reqs []recordedRequest
}

// expectedDiff accepts one difference from the newest k6.
type expectedDiff struct {
	scenario string // a scenario file name, or "*" for every scenario
	impl     string // "native" or a k6 binary name
	field    string // a metric name, "log <msg up to the first colon>", "stream", or "*" for all
	reason   string
}

// expectedDiffs is the only way a difference passes. An entry for one scenario
// fails once its difference is gone, so that fixed gaps leave the list.
var expectedDiffs = slices.Concat([]expectedDiff{
	{
		scenario: "unset-variable-in-request", impl: "native", field: "*",
		reason: "native stops the run before the request, where k6 sends the text undefined",
	},
	{
		scenario: "*", impl: "native", field: "log Assertion failed",
		reason: "native names the assertion as the check result event does and adds entry and url; k6 names the script expression",
	},
	{
		scenario: "*", impl: "native", field: "log GoError",
		reason: "k6 writes a script stack trace event; native writes none",
	},
	{
		scenario: "*", impl: "native", field: "log Request error",
		reason: "native writes a request error event with the code and the error; k6 writes none",
	},
	{
		scenario: "unmatched-variable-in-assertion", impl: "native", field: "log Variable is not defined",
		reason: "native adds the entry and url fields to the variable error event",
	},
	{
		scenario: "*", impl: "native", field: "log Check will be run with resolved k6 version",
		reason: "the event that names the implementation; native writes its own, with no file path",
	},
	{
		scenario: "*", impl: "native", field: "log Check will be run by the native prober",
		reason: "the event that names the implementation; native writes its own, with no file path",
	},
	{
		scenario: "*", impl: "native", field: `log "cli" level configuration overrode scenarios configuration entirely`,
		reason: "a k6 warning on every run, not a check event; native writes none",
	},
	{
		scenario: "json-variable-on-text-reply", impl: "native", field: "log Cannot extract variable state",
		reason: "native writes a variable error event where k6 writes only a stack trace",
	},
	{
		scenario: "no-content-reply", impl: "native", field: "*",
		reason: "k6 reads a 204 body as null, so the body assertion fails and the run stops; native reads empty text",
	},
	{
		scenario: "switching-protocols-reply", impl: "native", field: "*",
		reason: "k6 stops the run with no metrics for a 101; native writes a request error event and the request metrics",
	},
	{
		scenario: "empty-gzip-reply", impl: "native", field: "*",
		reason: "k6 fails the request with code 1701 when it cannot decode the empty body; native does not decode an empty body",
	},
	{
		scenario: "head-gzip-header", impl: "native", field: "*",
		reason: "k6 fails a HEAD request with code 1701 when the reply names a content encoding; native does not decode an empty body",
	},
	{
		scenario: "gzip-uppercase-reply", impl: "native", field: "*",
		reason: "k6 matches content codings with case, so it leaves a GZIP body undecoded; native ignores case (RFC 9110)",
	},
	{
		scenario: "gzip-truncated-reply", impl: "native", field: "probe_http_error_code",
		reason: "k6 gives code 1000 for a gzip body that ends early; native gives 1701 for every body it cannot decode",
	},
	{
		scenario: "json-null-variable", impl: "native", field: "*",
		reason: "k6 fails an assertion value with a JSON null variable as if it had no value; native compares the text null",
	},
	{
		scenario: "json-object-variable", impl: "native", field: "*",
		reason: "k6 sends and compares an array or object variable as its JS text; native uses its JSON text",
	},
	{
		scenario: "jsonpath-scalar-root", impl: "native", field: "*",
		reason: "k6 stops the run on a body whose root is not an object or an array; native evaluates the path on it",
	},
	{
		scenario: "jsonpath-unlisted-filter", impl: "native", field: "*",
		reason: "a filter form that the dialect does not list gives no match on native; k6 selects elements with it",
	},
	{
		scenario: "header-value-oversized", impl: "native", field: "*",
		reason: "k6 stops at a log event longer than 64 KiB and loses the rest of the run; native cuts the event to 64 KiB",
	},
	{
		scenario: "unmatched-variable-in-request", impl: "native", field: "*",
		reason: "k6 sends a regex variable that matched nothing as the text null; native stops the run before the request, as for an unset variable",
	},
	{
		scenario: "header-not-contains-present", impl: "native", field: "*",
		reason: "k6 never fails a header does-not-contain assertion; native fails it when a header line holds the value",
	},
	{
		scenario: "json-number-equals-text", impl: "native", field: "*",
		reason: "k6 fails a JSON number against the same number as text; native compares the text form",
	},
	{
		scenario: "content-length-query-field", impl: "native", field: "log The specified Content-Length header \"5\" in the POST request for {{base}}/submit?ref=r-1 doesn't match the actual request body length of 3, so it will be ignored!",
		reason: "k6's Content-Length warning names the final URL; native names the configured URL, as its other entry events do",
	},
	{
		scenario: "content-length-query-field", impl: "native", field: "log The specified Content-Length header \"5\" in the POST request for {{base}}/submit doesn't match the actual request body length of 3, so it will be ignored!",
		reason: "k6's Content-Length warning names the final URL; native names the configured URL, as its other entry events do",
	},
	{
		scenario: "check-timeout", impl: "native", field: "*",
		reason: "at the check timeout k6 sends no metrics; native sends those of the finished entries and its own error text",
	},
	{
		scenario: "*", impl: "k6-v1", field: "log GoError",
		reason: "k6 v1 names another module path in the stack trace and has no hint field",
	},
	{
		scenario: "*", impl: "k6-v1", field: "log TypeError",
		reason: "k6 v1 names another module path in the stack trace",
	},
	{
		scenario: "*", impl: "k6-v1", field: "log AssertionError",
		reason: "k6 v1 names another module path in the stack trace",
	},
}, k6v1AtTimeout(
	"log ", "log Starting request to {{base}}/fast...", "log Response received from {{base}}/fast, status 200",
	"log Starting request to {{base}}/slow...",
), configuredURL(
	"form-chain-query-body-text", "json-chain-json-equals", "json-chain-query", "json-chain-query-body-exists",
	"json-chain-query-equals", "json-chain-status", "json-login-session", "json-login-session-equals",
	"json-next-url", "regex-echo-chain", "regex-header-chain", "secret-reference-as-text",
	"url-userinfo", "content-length-query-field",
))

// k6v1AtTimeout lists the events k6 v1 loses, or writes without a message, when it is stopped at the check timeout.
func k6v1AtTimeout(fields ...string) []expectedDiff {
	var out []expectedDiff

	for _, f := range fields {
		out = append(out, expectedDiff{
			scenario: "check-timeout", impl: "k6-v1", field: f,
			reason: "stopped at the check timeout, k6 v1 writes a line with no message instead of the request events",
		})
	}

	return out
}

// configuredURL lists the scenarios whose final URL differs from the configured one.
func configuredURL(scenarios ...string) []expectedDiff {
	var out []expectedDiff

	for _, s := range scenarios {
		for _, f := range []string{"probe_checks_total", "probe_check_success_rate", "log check result"} {
			out = append(out, expectedDiff{
				scenario: s, impl: "native", field: f,
				reason: "the url label of the assertion metrics and of the check result event is the configured URL; k6 puts the final URL",
			})
		}
	}

	return out
}

// accepts tells whether an entry names field itself, not through a "*" field.
func accepts(scenario, impl, field string) bool {
	return slices.ContainsFunc(expectedDiffs, func(d expectedDiff) bool {
		return (d.scenario == scenario || d.scenario == "*") && d.impl == impl && d.field == field
	})
}

func listed(scenario, impl, field string) *expectedDiff {
	for i, d := range expectedDiffs {
		if (d.scenario == scenario || d.scenario == "*") && d.impl == impl && (d.field == field || d.field == "*") {
			return &expectedDiffs[i]
		}
	}

	return nil
}

// published is one run's output as the scraper publishes it, normalised.
type published struct {
	success bool
	checks  checkTotals
	lines   []line
	times   []time.Time // of the log events, in order
}

// line is one metric series, metric type or log line; field is what an expectedDiffs entry names.
type line struct {
	field string
	text  string
}

func TestScenarios(t *testing.T) {
	files, err := filepath.Glob("testdata/scenarios/*.json")
	require.NoError(t, err)
	require.NotEmpty(t, files)

	// Every httptest TLS server has the same certificate. On Linux, Go trusts
	// the certificate in SSL_CERT_FILE, so k6 and native both do. The
	// parallel subtests start after this function returns, so they see it.
	tlsServer := httptest.NewTLSServer(nil)
	tlsServer.Close()

	certFile := filepath.Join(t.TempDir(), "cert.pem")
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsServer.Certificate().Raw}), 0o600))
	t.Setenv("SSL_CERT_FILE", certFile)

	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".json")

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			raw, err := os.ReadFile(f)
			require.NoError(t, err)

			var ref *published

			// With no k6 binary on macOS, K6Paths skips only this subtest, so native still runs.
			t.Run("k6", func(t *testing.T) {
				paths := testhelper.K6Paths(t)
				slices.Reverse(paths) // the newest k6 runs first and is the reference

				for _, k6 := range paths {
					impl := filepath.Base(k6)

					t.Run(impl, func(t *testing.T) {
						got := runScenario(t, impl, string(raw), k6Prober(k6))
						if ref == nil {
							ref = &got
							return
						}

						diffPublished(t, name, impl, *ref, got)
					})
				}
			})

			t.Run("native", func(t *testing.T) {
				got := runScenario(t, "native", string(raw), nativeProber)
				if ref != nil {
					diffPublished(t, name, "native", *ref, got)
				}
			})
		})
	}
}

type newProber func(ctx context.Context, t *testing.T, check model.Check) prober.Prober

// blockedNets is the default blocked range of private probes, for k6 and native alike.
var blockedNets = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}

// k6Runners holds one runner per k6 binary, shared by all scenarios, so that each binary runs
// `k6 version` once instead of once per scenario. A runner is safe for concurrent use.
var k6Runners sync.Map

func k6Prober(k6 string) newProber {
	return func(ctx context.Context, t *testing.T, check model.Check) prober.Prober {
		runner, ok := k6Runners.Load(k6)
		if !ok {
			r, err := k6runner.New(k6runner.RunnerOpts{Uri: k6, BlacklistedIP: blockedNets[0].String()})
			require.NoError(t, err)

			runner, _ = k6Runners.LoadOrStore(k6, r)
		}

		p, err := multihttp.NewProber(ctx, check, testhelper.Logger(t), runner.(k6runner.Runner), http.Header{}, &testhelper.NoopSecretStore{})
		require.NoError(t, err)

		return p
	}
}

func nativeProber(ctx context.Context, t *testing.T, check model.Check) prober.Prober {
	p, err := native.NewProber(ctx, check, testhelper.Logger(t), http.Header{}, native.Network{BlockedNets: blockedNets, Proxy: http.ProxyFromEnvironment})
	if err != nil && check.Timeout < 1000 {
		t.Skipf("native rejects the check before any run, as TestNewProber checks: %v", err)
	}

	require.NoError(t, err)

	return p
}

func runScenario(t *testing.T, impl, raw string, build newProber) published {
	if runtime.GOOS == "darwin" && (strings.Contains(raw, "{{tls") || strings.Contains(raw, "{{h2}}")) {
		t.Skip("on macOS, Go ignores SSL_CERT_FILE, so native cannot trust the test certificate")
	}

	var (
		rec         = &recorder{}
		pairs, back []string // placeholder to URL, and each URL and address back to its placeholder
		starts      []func(routes map[string]reply)
	)

	// serve reserves a fake server for a placeholder; it starts once the routes are known.
	serve := func(placeholder string, ln net.Listener, secure bool, cfg *tls.Config) {
		s := &httptest.Server{Listener: ln, TLS: cfg, EnableHTTP2: placeholder == "{{h2}}", Config: &http.Server{
			ConnContext: func(ctx context.Context, c net.Conn) context.Context { return context.WithValue(ctx, connKey{}, c) },
		}}
		t.Cleanup(s.Close)

		url, start := "http://"+ln.Addr().String(), s.Start
		if secure {
			url, start = "https://"+ln.Addr().String(), s.StartTLS
		}

		pairs = append(pairs, placeholder, url)
		back = append(back, url, placeholder, ln.Addr().String(), placeholder)
		starts = append(starts, func(routes map[string]reply) {
			s.Config.Handler = rec.handler(routes)

			start()
		})
	}

	if strings.Contains(raw, "{{base}}") || strings.Contains(raw, "{{https-base}}") {
		ln := listen(t, "127.0.0.1:0")
		serve("{{base}}", ln, false, nil)
		pairs = append(pairs, "{{https-base}}", "https://"+ln.Addr().String()) // a TLS client to a plain server
	}

	if strings.Contains(raw, "{{alt}}") {
		ln, err := net.Listen("tcp", "127.0.0.2:0")
		if err != nil {
			t.Skipf("cannot listen on 127.0.0.2, which {{alt}} needs (on macOS, lo0 has no such alias by default): %v", err)
		}

		serve("{{alt}}", ln, false, nil)
	}

	// Each TLS server but {{tls-unknown}} has the certificate in SSL_CERT_FILE, which names 127.0.0.1.
	for _, v := range []struct {
		placeholder, addr string
		cfg               func(*testing.T) *tls.Config
	}{
		{"{{tls}}", "127.0.0.1:0", nil},
		{"{{h2}}", "127.0.0.1:0", nil},
		{"{{tls-alt}}", "127.0.0.2:0", nil},
		{"{{tls-unknown}}", "127.0.0.1:0", untrusted},
		{"{{tls11}}", "127.0.0.1:0", func(*testing.T) *tls.Config {
			return &tls.Config{MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11}
		}},
	} {
		if strings.Contains(raw, v.placeholder) {
			var cfg *tls.Config
			if v.cfg != nil {
				cfg = v.cfg(t)
			}

			serve(v.placeholder, listen(t, v.addr), true, cfg)
		}
	}

	var sc scenario

	dec := json.NewDecoder(strings.NewReader(strings.NewReplacer(pairs...).Replace(raw)))
	dec.DisallowUnknownFields()
	require.NoError(t, dec.Decode(&sc))
	require.NoError(t, sc.Settings.Validate())

	for _, start := range starts {
		start(sc.Routes)
	}

	got := publish(t, &sc, build, strings.NewReplacer(back...))

	rec.mu.Lock()
	reqs := rec.reqs
	rec.mu.Unlock()

	gotRoutes := make([]string, 0, len(reqs))
	for _, r := range reqs {
		gotRoutes = append(gotRoutes, r.route)
	}

	want := sc.Expect
	if impl == "native" && sc.Native != nil {
		want = *sc.Native
	}

	wantRoutes := make([]string, 0, len(want.Requests))
	for _, r := range want.Requests {
		wantRoutes = append(wantRoutes, r.Route)
	}

	// k6 events can go back in time: k6 v1 gives whole seconds, and its version event has the start time.
	if impl == "native" {
		for i := 1; i < len(got.times); i++ {
			assert.False(t, got.times[i].Before(got.times[i-1]), "event %d is older than the one before it", i)
		}
	}

	assert.Equal(t, want.Success, got.success, "check success")
	assert.Equal(t, want.Checks, got.checks, "probe_checks_total by result")
	require.Equal(t, wantRoutes, gotRoutes, "requests seen by the server, in order")

	conns := map[net.Conn]bool{}

	for i, w := range want.Requests {
		assertRequest(t, i, w, reqs[i])

		// Every host is an IP address, so a Host header never becomes the TLS server name.
		assert.Emptyf(t, reqs[i].sni, "request %d (%s): TLS server name", i, w.Route)
		assert.Falsef(t, conns[reqs[i].conn], "request %d (%s) reuses a connection", i, w.Route)
		conns[reqs[i].conn] = true
	}

	return got
}

// untrusted is a certificate for 127.0.0.1 that no trust store holds.
func untrusted(t *testing.T) *tls.Config {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	require.NoError(t, err)

	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
}

func listen(t *testing.T, addr string) net.Listener {
	ln, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	return ln
}

func (rec *recorder) handler(routes map[string]reply) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		header := r.Header.Clone()
		header.Set("Host", r.Host)

		if len(r.TransferEncoding) > 0 {
			header["Transfer-Encoding"] = r.TransferEncoding // net/http moves it out of the header
		}

		route := r.Method + " " + r.URL.Path

		var sni string
		if r.TLS != nil {
			sni = r.TLS.ServerName
		}

		conn, _ := r.Context().Value(connKey{}).(net.Conn)

		rec.mu.Lock()
		rec.reqs = append(rec.reqs, recordedRequest{
			route: route, header: header, query: r.URL.Query(), raw: r.URL.RawQuery, body: body, proto: r.Proto, sni: sni, conn: conn,
		})
		rec.mu.Unlock()

		rp, ok := routes[route]
		if !ok {
			http.Error(w, "no route", http.StatusNotFound)
			return
		}

		select {
		case <-time.After(time.Duration(rp.Delay) * time.Millisecond):
		case <-r.Context().Done():
			return
		}

		if rp.Abort {
			panic(http.ErrAbortHandler)
		}

		for name, value := range rp.Headers {
			w.Header().Set(name, value)
		}

		out := []byte(rp.Body)
		if rp.Raw != nil {
			out = rp.Raw
		}

		if rp.Gzip {
			var buf bytes.Buffer

			zw := gzip.NewWriter(&buf)
			_, _ = zw.Write(out)
			_ = zw.Close()
			out = buf.Bytes()

			w.Header().Set("Content-Encoding", "gzip")
		}

		w.WriteHeader(cmp.Or(rp.Status, http.StatusOK))
		_, _ = w.Write(out)
	})
}

var (
	// volatile matches the log fields that change from run to run or name the k6 binary under test.
	volatile = regexp.MustCompile(`\b(ts|time|duration_seconds|walltime_seconds|k6version|k6Path)=("[^"]*"|\S*)`)
	// script matches the temporary file a k6 run loads the check script from.
	script = regexp.MustCompile(`file://[^ :]*\.js`)
)

//nolint:gocyclo // test harness: one case per metric it normalises
func publish(t *testing.T, sc *scenario, build newProber, back *strings.Replacer) published {
	timeout := int64(10000)
	if sc.Timeout != nil {
		timeout = *sc.Timeout
	}

	check := model.Check{Check: sm.Check{
		Target:    sc.Settings.Entries[0].Request.Url,
		Job:       "scenario",
		Timeout:   timeout,
		Frequency: 60000, // the scraper gives k6-backed checks their frequency as the deadline
		Settings:  sm.CheckSettings{Multihttp: &sc.Settings},

		BasicMetricsOnly: sc.Basic,
	}}

	ctx, cancel := testhelper.Context(context.Background(), t)
	t.Cleanup(cancel)

	p := &typedProber{Prober: build(ctx, t, check)}

	s, err := scraper.NewWithOpts(ctx, check, scraper.ScraperOpts{
		Probe:         sm.Probe{Name: "scenario"},
		Logger:        testhelper.Logger(t),
		ProbeFactory:  factory{p},
		LabelsLimiter: limits{},
		LabellingMode: labelMode{},
	})
	require.NoError(t, err)

	series, streams, _, usage, err := s.CollectData(ctx, time.Now())
	if series == nil {
		require.NoError(t, err)
	}

	var out published

	for _, ts := range series {
		var (
			name   string
			labels []string
		)

		for _, l := range ts.Labels {
			if l.Name == "__name__" {
				name = l.Value
				continue
			}

			labels = append(labels, l.Name+"="+strconv.Quote(back.Replace(l.Value)))
		}

		for _, sample := range ts.Samples {
			value := strconv.FormatFloat(sample.Value, 'g', -1, 64)

			switch {
			case name == "probe_duration_seconds":
				// The scraper truncates the seconds to whole nanoseconds, so 0.000516 becomes 515999 ns.
				assert.InDelta(t, sample.Value, usage.Seconds(), 2e-9, "the usage record duration is probe_duration_seconds")

				value = "<masked>"
			case name == "probe_success":
				out.success = sample.Value == 1
			case name == "probe_checks_total" && slices.Contains(labels, `result="pass"`):
				out.checks.Pass += sample.Value
			case name == "probe_checks_total" && slices.Contains(labels, `result="fail"`):
				out.checks.Fail += sample.Value
			case strings.Contains(name, "duration_seconds"):
				value = "<masked>"
			case name == "probe_data_received_bytes" && sample.Value > 0:
				value = ">0" // TLS handshakes change size from run to run
			case name == "probe_data_sent_bytes":
				value = "<masked>" // k6 gives 0, the count, or about twice the count on runs of one check
			}

			out.lines = append(out.lines, line{name, name + "{" + strings.Join(labels, ",") + "} " + value})
		}
	}

	slices.SortFunc(out.lines, func(a, b line) int { return strings.Compare(a.text, b.text) })
	out.lines = append(out.lines, p.types...)

	for _, st := range streams {
		out.lines = append(out.lines, line{"stream", "stream " + back.Replace(st.Labels)})

		for _, e := range st.Entries {
			out.times = append(out.times, e.Timestamp)
			text := script.ReplaceAllString(volatile.ReplaceAllString(back.Replace(e.Line), "$1=<masked>"), "<script>")
			out.lines = append(out.lines, line{"log " + logMsg(text), text})
		}
	}

	t.Cleanup(func() {
		if t.Failed() {
			var b strings.Builder
			for _, l := range out.lines {
				b.WriteString(l.text + "\n")
			}

			t.Log("published:\n" + b.String())
		}
	})

	return out
}

var msgField = regexp.MustCompile(`\bmsg=("(?:[^"\\]|\\.)*"|\S*)`)

func logMsg(text string) string {
	m := msgField.FindStringSubmatch(text)
	if m == nil {
		return ""
	}

	msg := m[1]
	if s, err := strconv.Unquote(msg); err == nil {
		msg = s
	}

	msg, _, _ = strings.Cut(msg, "\n") // a k6 stack trace event holds the trace in msg
	msg, _, _ = strings.Cut(msg, ": ") // so that one entry covers an event whatever it names

	return msg
}

// typedProber records each metric family's type, which the published series do not carry.
type typedProber struct {
	prober.Prober
	types []line
}

func (p *typedProber) Probe(ctx context.Context, target string, registry *prometheus.Registry, logger logger.Logger, executionID string) (bool, float64) {
	success, duration := p.Prober.Probe(ctx, target, registry, logger, executionID)

	mfs, _ := registry.Gather() // the scraper gathers again and reports any error
	for _, mf := range mfs {
		p.types = append(p.types, line{mf.GetName(), "type " + mf.GetName() + " " + mf.GetType().String()})
	}

	return success, duration
}

type factory struct{ p prober.Prober }

func (f factory) New(_ context.Context, _ zerolog.Logger, check model.Check) (prober.Prober, string, error) {
	return f.p, check.Target, nil
}

type limits struct{}

func (limits) MetricLabels(context.Context, model.GlobalID) (int, error) {
	return sm.MaxMetricLabels, nil
}
func (limits) LogLabels(context.Context, model.GlobalID) (int, error) { return sm.MaxLogLabels, nil }

type labelMode struct{}

func (labelMode) ForTenant(context.Context, model.GlobalID) (sm.LabelMode, error) {
	return sm.LabelMode_LABEL_MODE_PREFIXED, nil
}

func diffPublished(t *testing.T, name, impl string, want, got published) {
	wantBy, gotBy := byField(want), byField(got)

	if d := listed(name, impl, "*"); d != nil {
		// Fields that differ in every scenario, such as the version event, do not keep the entry.
		for _, m := range []map[string][]string{wantBy, gotBy} {
			maps.DeleteFunc(m, func(f string, _ []string) bool { return accepts("*", impl, f) })
		}

		if d.scenario == name && maps.EqualFunc(wantBy, gotBy, slices.Equal) {
			t.Errorf("the output matches the reference now: remove the expectedDiffs entry %+v", *d)
		}

		return
	}

	fields := slices.Concat(slices.Collect(maps.Keys(wantBy)), slices.Collect(maps.Keys(gotBy)))
	slices.Sort(fields)

	for _, f := range slices.Compact(fields) {
		d := listed(name, impl, f)

		switch {
		case d == nil:
			assert.Equal(t, wantBy[f], gotBy[f], "published %s", f)
		case d.scenario == name && slices.Equal(wantBy[f], gotBy[f]):
			t.Errorf("%s matches the reference now: remove the expectedDiffs entry %+v", f, *d)
		}
	}

	assert.Equal(t, events(name, impl, want), events(name, impl, got), "log events in order")
}

// byField groups the lines by field and sorts each group: k6 writes its check
// result events in a different order from run to run. events compares the
// order of the other log events.
func byField(p published) map[string][]string {
	m := map[string][]string{}
	for _, l := range p.lines {
		m[l.field] = append(m[l.field], l.text)
	}

	for _, lines := range m {
		slices.Sort(lines)
	}

	return m
}

// events lists the log messages no expectedDiffs entry accepts, in order.
func events(name, impl string, p published) []string {
	var out []string

	for _, l := range p.lines {
		if strings.HasPrefix(l.field, "log ") && listed(name, impl, l.field) == nil {
			out = append(out, l.field)
		}
	}

	return out
}

func assertRequest(t *testing.T, i int, want expectedRequest, got recordedRequest) {
	for name, sub := range want.Headers {
		assert.Containsf(t, strings.Join(got.header.Values(name), ", "), sub, "request %d (%s): header %s", i, want.Route, name)
	}

	for name, sub := range want.Query {
		assert.Containsf(t, strings.Join(got.query[name], ","), sub, "request %d (%s): query %s", i, want.Route, name)
	}

	if want.Raw != "" {
		assert.Equalf(t, want.Raw, got.raw, "request %d (%s): raw query", i, want.Route)
	}

	assert.Containsf(t, string(got.body), want.Body, "request %d (%s): body", i, want.Route)

	if want.Proto != "" {
		assert.Equalf(t, want.Proto, got.proto, "request %d (%s): protocol", i, want.Route)
	}
}
