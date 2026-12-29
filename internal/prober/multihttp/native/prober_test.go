package native_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/grafana/synthetic-monitoring-agent/internal/model"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native"
	"github.com/grafana/synthetic-monitoring-agent/internal/testhelper"
	sm "github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

type events []map[string]any

func (e *events) Log(kv ...any) error {
	m := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i].(string)] = kv[i+1]
	}

	*e = append(*e, m)

	return nil
}

func (e events) msgs() []string {
	var out []string
	for _, m := range e {
		out = append(out, m["msg"].(string))
	}

	return out
}

// TestThreeEntryCheck runs a login, list and page check: all three variable types, all four
// assertion types and the cookie jar.
func TestThreeEntryCheck(t *testing.T) {
	var itemsHits int

	mux := http.NewServeMux()
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"user":"u1"}` || r.Header.Get("Content-Type") != "application/json" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		http.SetCookie(w, &http.Cookie{Name: "session", Value: "c00k1e", Path: "/"})
		_, _ = io.WriteString(w, `{"token":"tok-123","user":{"id":7}}`)
	})
	mux.HandleFunc("GET /items", func(w http.ResponseWriter, r *http.Request) {
		itemsHits++

		c, err := r.Cookie("session")
		if err != nil || c.Value != "c00k1e" || r.Header.Get("Authorization") != "Bearer tok-123" ||
			r.URL.Query().Get("q") != "tok-123" ||
			r.Header.Get("X-Sm-Id") == "" || r.Header.Get("X-Sm-Id") == "user-value" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		w.Header().Set("X-Mode", "test")
		_, _ = io.WriteString(w, `{"items":[{"id":1,"name":"one"},{"id":2,"name":"two"}]}`)
	})
	mux.HandleFunc("GET /page", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("item") != "one" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}

		_, _ = io.WriteString(w, `<html><body><h1>Welcome</h1><form><input name="csrf" value="x&amp;y"></form></body></html>`)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	status := func(cond sm.MultiHttpEntryAssertionConditionVariant, v string) *sm.MultiHttpEntryAssertion {
		return &sm.MultiHttpEntryAssertion{Subject: sm.MultiHttpEntryAssertionSubjectVariant_HTTP_STATUS_CODE, Condition: cond, Value: v}
	}

	check := model.Check{Check: sm.Check{
		Id: 1, TenantId: 1, Target: srv.URL, Job: "job", Timeout: 5000, Frequency: 60000,
		Settings: sm.CheckSettings{Multihttp: &sm.MultiHttpSettings{
			LogResponses: true,
			Entries: []*sm.MultiHttpEntry{
				{
					Request: &sm.MultiHttpEntryRequest{
						Method: sm.HttpMethod_POST, Url: srv.URL + "/login",
						Body: &sm.HttpRequestBody{ContentType: "application/json", Payload: []byte(`{"user":"u1"}`)},
					},
					Assertions: []*sm.MultiHttpEntryAssertion{status(sm.MultiHttpEntryAssertionConditionVariant_EQUALS, "200")},
					Variables:  []*sm.MultiHttpEntryVariable{{Name: "token", Expression: "$.token"}},
				},
				{
					Request: &sm.MultiHttpEntryRequest{
						Url: srv.URL + "/items",
						Headers: []*sm.HttpHeader{
							{Name: "Authorization", Value: "Bearer ${token}"},
							{Name: "x-sm-id", Value: "user-value"},
						},
						QueryFields: []*sm.QueryField{{Name: "q", Value: "${token}"}},
					},
					Assertions: []*sm.MultiHttpEntryAssertion{
						{Type: sm.MultiHttpEntryAssertionType_JSON_PATH_VALUE, Expression: "$.items[?(@.id==2)].name", Condition: sm.MultiHttpEntryAssertionConditionVariant_EQUALS, Value: "two"},
						{Type: sm.MultiHttpEntryAssertionType_JSON_PATH_ASSERTION, Expression: "$.items[0].id"},
						{Type: sm.MultiHttpEntryAssertionType_REGEX_ASSERTION, Expression: `(?<="id":)2`},
						{Subject: sm.MultiHttpEntryAssertionSubjectVariant_RESPONSE_HEADERS, Expression: "x-mode", Condition: sm.MultiHttpEntryAssertionConditionVariant_EQUALS, Value: "test"},
					},
					Variables: []*sm.MultiHttpEntryVariable{{Type: sm.MultiHttpEntryVariableType_REGEX, Name: "name", Expression: `"name":"(\w+)"`}},
				},
				{
					Request: &sm.MultiHttpEntryRequest{Url: srv.URL + "/page?item=${name}"},
					Assertions: []*sm.MultiHttpEntryAssertion{
						{Subject: sm.MultiHttpEntryAssertionSubjectVariant_RESPONSE_BODY, Value: "Welcome"},
					},
					Variables: []*sm.MultiHttpEntryVariable{{Type: sm.MultiHttpEntryVariableType_CSS_SELECTOR, Name: "csrf", Expression: "input[name=csrf]", Attribute: "value"}},
				},
			},
		}},
	}}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)

	p := newProber(ctx, t, zerolog.New(zerolog.NewTestWriter(t)), check)

	run := func() (bool, events, map[string]int) {
		var logs events

		registry := prometheus.NewRegistry()
		ok, _ := prober.Run(ctx, p, check.Target, registry, &logs, "exec-1")

		mfs, err := registry.Gather()
		require.NoError(t, err)

		series := map[string]int{}
		for _, mf := range mfs {
			series[mf.GetName()] = len(mf.GetMetric())
		}

		return ok, logs, series
	}

	ok, logs, series := run()
	require.True(t, ok, logs.msgs())
	require.Equal(t, 3, series["probe_http_requests_total"])
	require.Equal(t, 6, series["probe_check_success_rate"])
	require.Equal(t, 12, series["probe_checks_total"])
	require.Equal(t, 1, series["probe_script_duration_seconds"])
	require.Contains(t, logs.msgs(), "Response received from "+srv.URL+"/page?item=${name}, status 200")
	require.NotContains(t, logs.msgs(), "script did not execute successfully")

	// A failed assertion stops the run before the later entries.
	check.Settings.Multihttp.Entries[0].Assertions[0].Value = "201"
	p = newProber(ctx, t, zerolog.Nop(), check)

	itemsHits = 0
	ok, logs, series = run()
	require.False(t, ok)
	require.Zero(t, itemsHits)
	require.Equal(t, 1, series["probe_http_requests_total"])
	require.Contains(t, logs.msgs(), `Assertion failed: status code equals "201"`)
	require.Equal(t, "aborted", logs[len(logs)-1]["errorCode"])
}

// TestRunErrors covers the run error codes: a request error aborts the run, and a run past the
// check timeout ends with errorCode=timeout, with a script duration and without an iteration
// duration.
func TestRunErrors(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	t.Cleanup(slow.Close)

	run := func(url string) (events, map[string][]*dto.Metric) {
		check := model.Check{Check: sm.Check{
			Id: 1, TenantId: 1, Target: url, Job: "job", Timeout: 1000, Frequency: 60000,
			Settings: sm.CheckSettings{Multihttp: &sm.MultiHttpSettings{
				Entries: []*sm.MultiHttpEntry{{Request: &sm.MultiHttpEntryRequest{Url: url}}},
			}},
		}}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		p := newProber(ctx, t, zerolog.Nop(), check)

		var logs events

		registry := prometheus.NewRegistry()
		ok, _ := prober.Run(ctx, p, url, registry, &logs, "exec-1")
		require.False(t, ok)

		mfs, err := registry.Gather()
		require.NoError(t, err)

		series := map[string][]*dto.Metric{}
		for _, mf := range mfs {
			series[mf.GetName()] = mf.GetMetric()
		}

		return logs, series
	}

	logs, series := run("http://127.0.0.1:1/")
	require.Equal(t, "aborted", logs[len(logs)-1]["errorCode"])
	require.Len(t, series["probe_http_error_code"], 1)

	m := series["probe_http_error_code"][0]
	labels := map[string]string{}

	for _, l := range m.GetLabel() {
		labels[l.GetName()] = l.GetValue()
	}

	require.Equal(t, 1212.0, m.GetGauge().GetValue())
	require.Equal(t, "0", labels["status"])

	logs, series = run(slow.URL)
	require.Equal(t, "timeout", logs[len(logs)-1]["errorCode"])
	require.NotContains(t, series, "probe_iteration_duration_seconds")

	for _, m := range []string{"probe_script_duration_seconds", "probe_data_sent_bytes", "probe_data_received_bytes"} {
		require.Contains(t, series, m)
	}
}

// newProber builds the prober with the reserved header the prober factory adds for probe 42.
func newProber(ctx context.Context, t *testing.T, logger zerolog.Logger, check model.Check) prober.Prober {
	t.Helper()

	reserved := http.Header{}
	reserved.Add("x-sm-id", fmt.Sprintf("%d-42", check.GlobalID()))

	p, err := native.NewProber(ctx, check, logger, reserved, native.Network{})
	require.NoError(t, err)

	return p
}

func (e events) event(msg string) map[string]any {
	for _, m := range e {
		if m["msg"] == msg {
			return m
		}
	}

	return nil
}

// checkOf is a multihttp check with the given entries and a timeout that a test never reaches.
func checkOf(entries ...*sm.MultiHttpEntry) model.Check {
	return model.Check{Check: sm.Check{
		Id: 1, TenantId: 1, Target: "target", Job: "job", Timeout: 5000, Frequency: 60000,
		Settings: sm.CheckSettings{Multihttp: &sm.MultiHttpSettings{Entries: entries}},
	}}
}

func get(url string, assertions ...*sm.MultiHttpEntryAssertion) *sm.MultiHttpEntry {
	return &sm.MultiHttpEntry{Request: &sm.MultiHttpEntryRequest{Url: url}, Assertions: assertions}
}

type sample struct {
	labels map[string]string
	value  float64
}

type outcome struct {
	ok       bool
	duration float64
	logs     events
	series   map[string][]sample
}

func runProbe(ctx context.Context, t *testing.T, p prober.Prober) outcome {
	t.Helper()

	var o outcome

	registry := prometheus.NewRegistry()
	o.ok, o.duration = prober.Run(ctx, p, "target", registry, &o.logs, "exec-1")

	mfs, err := registry.Gather()
	require.NoError(t, err)

	o.series = map[string][]sample{}

	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			l := map[string]string{}
			for _, lp := range m.GetLabel() {
				l[lp.GetName()] = lp.GetValue()
			}

			o.series[mf.GetName()] = append(o.series[mf.GetName()], sample{l, m.GetGauge().GetValue()})
		}
	}

	return o
}

func probeCheck(t *testing.T, check model.Check) outcome {
	t.Helper()

	ctx, cancel := testhelper.Context(context.Background(), t)
	t.Cleanup(cancel)

	return runProbe(ctx, t, newProber(ctx, t, zerolog.Nop(), check))
}

// with gives the samples of name whose labels include all of match.
func (o outcome) with(name string, match map[string]string) []sample {
	var out []sample

	for _, s := range o.series[name] {
		if func() bool {
			for k, v := range match {
				if s.labels[k] != v {
					return false
				}
			}

			return true
		}() {
			out = append(out, s)
		}
	}

	return out
}

type recorded struct {
	method, path, query, host string
	uri                       string // the request target as sent
	header                    http.Header
	body                      string
	contentLength             int64
	close                     bool
}

// recorder is a test server that records each request and then lets h answer it.
type recorder struct {
	*httptest.Server

	mu   sync.Mutex
	reqs []recorded
}

func newRecorder(t *testing.T, h http.HandlerFunc) *recorder {
	t.Helper()

	rec := &recorder{}
	rec.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		rec.mu.Lock()
		rec.reqs = append(rec.reqs, recorded{
			method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, host: r.Host, uri: r.RequestURI, header: r.Header.Clone(),
			body: string(body), contentLength: r.ContentLength, close: r.Close,
		})
		rec.mu.Unlock()

		if h != nil {
			h(w, r)
		}
	}))
	t.Cleanup(rec.Close)

	return rec
}

func (rec *recorder) requests() []recorded {
	rec.mu.Lock()
	defer rec.mu.Unlock()

	return slices.Clone(rec.reqs)
}

func (rec *recorder) paths() []string {
	var out []string
	for _, r := range rec.requests() {
		out = append(out, r.path)
	}

	return out
}
