package native_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/grafana/synthetic-monitoring-agent/internal/model"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native"
	"github.com/grafana/synthetic-monitoring-agent/internal/testhelper"
	"github.com/grafana/synthetic-monitoring-agent/internal/version"
	sm "github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

func TestNewProber(t *testing.T) {
	const url = "http://127.0.0.1/"

	assertion := func(a *sm.MultiHttpEntryAssertion) model.Check { return checkOf(get(url, a)) }
	variable := func(v *sm.MultiHttpEntryVariable) model.Check {
		return checkOf(&sm.MultiHttpEntry{Request: &sm.MultiHttpEntryRequest{Url: url}, Variables: []*sm.MultiHttpEntryVariable{v}})
	}
	typeOf := sm.MultiHttpEntryAssertionConditionVariant_TYPE_OF
	timeout := func(ms int64) model.Check {
		c := checkOf(get(url))
		c.Timeout = ms

		return c
	}

	for name, tc := range map[string]struct {
		check model.Check
		is    error
		err   string // the start of the error text
	}{
		"not a multihttp check": {check: model.Check{}, err: "unsupported check"},
		"no entries":            {check: checkOf(), is: sm.ErrInvalidMultiHttpTargets},
		"entry without request": {check: checkOf(&sm.MultiHttpEntry{}), is: sm.ErrInvalidMultiHttpTargets},
		"no timeout":            {check: timeout(0), is: sm.ErrInvalidCheckTimeout},
		"timeout below 1 s":     {check: timeout(999), is: sm.ErrInvalidCheckTimeout},
		"timeout of 1 s":        {check: timeout(1000)},
		"type of on text": {
			check: assertion(&sm.MultiHttpEntryAssertion{Condition: typeOf, Value: "string"}),
			err:   `assertion "": the condition type of is not supported`,
		},
		"type of on a JSON path value": {
			check: assertion(&sm.MultiHttpEntryAssertion{Type: sm.MultiHttpEntryAssertionType_JSON_PATH_VALUE, Condition: typeOf, Expression: "$.a", Value: "string"}),
			err:   `assertion "$.a": the condition type of is not supported`,
		},
		"invalid regex assertion": {
			check: assertion(&sm.MultiHttpEntryAssertion{Type: sm.MultiHttpEntryAssertionType_REGEX_ASSERTION, Expression: "a("}),
			err:   `assertion "a(": `,
		},
		"invalid JSON path assertion": {
			check: assertion(&sm.MultiHttpEntryAssertion{Type: sm.MultiHttpEntryAssertionType_JSON_PATH_ASSERTION, Expression: "$["}),
			err:   `assertion "$[": `,
		},
		"invalid JSON path value": {
			check: assertion(&sm.MultiHttpEntryAssertion{Type: sm.MultiHttpEntryAssertionType_JSON_PATH_VALUE, Expression: "$[", Value: "x"}),
			err:   `assertion "$[": `,
		},
		// The error names the variable, not its expression.
		"invalid regex variable": {
			check: variable(&sm.MultiHttpEntryVariable{Type: sm.MultiHttpEntryVariableType_REGEX, Name: "v", Expression: "a("}),
			err:   `variable "v": `,
		},
		"invalid JSON path variable": {
			check: variable(&sm.MultiHttpEntryVariable{Name: "v", Expression: "$["}),
			err:   `variable "v": `,
		},
		"invalid CSS selector": {
			check: variable(&sm.MultiHttpEntryVariable{Type: sm.MultiHttpEntryVariableType_CSS_SELECTOR, Name: "v", Expression: "a["}),
		},
		"header name is not compiled": {
			check: assertion(&sm.MultiHttpEntryAssertion{Subject: sm.MultiHttpEntryAssertionSubjectVariant_RESPONSE_HEADERS, Expression: "a(", Value: "x"}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := native.NewProber(context.Background(), tc.check, zerolog.Nop(), http.Header{}, native.Network{})

			switch {
			case tc.is != nil:
				require.ErrorIs(t, err, tc.is)
			case tc.err != "":
				require.Error(t, err)
				require.True(t, strings.HasPrefix(err.Error(), tc.err), err.Error())
			default:
				require.NoError(t, err)
				require.Equal(t, "multihttp", p.Name())
			}
		})
	}
}

// TestInvalidCSSSelector covers a selector that does not compile: it selects nothing, so the
// variable is empty text without an attribute and has no value with one.
func TestInvalidCSSSelector(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<a href="x">link</a>`)
	})

	check := func(attr string) model.Check {
		return checkOf(
			&sm.MultiHttpEntry{
				Request: &sm.MultiHttpEntryRequest{Url: srv.URL + "/html"},
				Variables: []*sm.MultiHttpEntryVariable{
					{Type: sm.MultiHttpEntryVariableType_CSS_SELECTOR, Name: "v", Expression: "a[", Attribute: attr},
				},
			},
			get(srv.URL+"/next?v=${v}"),
		)
	}

	t.Run("without attribute", func(t *testing.T) {
		before := len(srv.requests())

		o := probeCheck(t, check(""))
		require.True(t, o.ok, o.logs.msgs())

		reqs := srv.requests()[before:]
		require.Len(t, reqs, 2)
		require.Equal(t, "v=", reqs[1].query)
	})

	t.Run("with attribute", func(t *testing.T) {
		before := len(srv.requests())

		o := probeCheck(t, check("href"))
		require.False(t, o.ok)
		require.NotNil(t, o.logs.event("Variable is not defined: v"), o.logs.msgs())
		require.Len(t, srv.requests()[before:], 1)
	})
}

// TestJSONPathVariable covers the value of a JSON path variable: the text form of the first
// match, which a later entry that extracts the same name replaces. Header values carry it
// without change, unlike the URL.
func TestJSONPathVariable(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/first":
			_, _ = io.WriteString(w, `{"items":[{"id":{"n":1}},{"id":2}],"s":"one"}`)
		case "/second":
			_, _ = io.WriteString(w, `{"s":"two"}`)
		}
	})

	extract := func(path string, vars ...*sm.MultiHttpEntryVariable) *sm.MultiHttpEntry {
		return &sm.MultiHttpEntry{Request: &sm.MultiHttpEntryRequest{Url: srv.URL + path}, Variables: vars}
	}

	o := probeCheck(t, checkOf(
		extract("/first", &sm.MultiHttpEntryVariable{Name: "id", Expression: "$.items[*].id"}, &sm.MultiHttpEntryVariable{Name: "s", Expression: "$.s"}),
		extract("/second", &sm.MultiHttpEntryVariable{Name: "s", Expression: "$.s"}),
		&sm.MultiHttpEntry{Request: &sm.MultiHttpEntryRequest{Url: srv.URL + "/use", Headers: []*sm.HttpHeader{
			{Name: "X-Id", Value: "${id}"},
			{Name: "X-S", Value: "${s}"},
		}}},
	))
	require.True(t, o.ok, o.logs.msgs())

	reqs := srv.requests()
	require.Len(t, reqs, 3)
	require.Equal(t, `{"n":1}`, reqs[2].header.Get("X-Id"))
	require.Equal(t, "two", reqs[2].header.Get("X-S"))
}

// TestRunStops covers each cause that stops a run: the entry gives its error event, the later
// entries send nothing and log nothing, and the run ends with errorCode=aborted.
func TestRunStops(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/json":
			_, _ = io.WriteString(w, `{"s":"Hello world","nl":"x\ny"}`)
		case "/text":
			_, _ = io.WriteString(w, "not json")
		case "/switch":
			w.WriteHeader(http.StatusSwitchingProtocols)
		case "/many":
			_, _ = io.WriteString(w, manyMatches)
		}
	})

	vars := func(path string) *sm.MultiHttpEntry {
		return &sm.MultiHttpEntry{
			Request:   &sm.MultiHttpEntryRequest{Url: srv.URL + "/json"},
			Variables: []*sm.MultiHttpEntryVariable{{Name: "s", Expression: path}, {Name: "nl", Expression: "$.nl"}},
		}
	}
	request := func(r *sm.MultiHttpEntryRequest) *sm.MultiHttpEntry {
		if r.Url == "" {
			r.Url = srv.URL + "/x"
		}

		return &sm.MultiHttpEntry{Request: r}
	}
	undefined := func(entry int, url string) map[string]any {
		return map[string]any{"entry": entry, "url": url, "source": "console"}
	}

	for name, tc := range map[string]struct {
		entries  []*sm.MultiHttpEntry // the run stops in the last one
		event    string
		fields   map[string]any
		err      string // part of the error field
		paths    []string
		requests int // entries with metrics
	}{
		"undefined variable in the URL": {
			entries: []*sm.MultiHttpEntry{get(srv.URL + "/x/${nope}")},
			event:   "Variable is not defined: nope", fields: undefined(0, srv.URL+"/x/${nope}"),
		},
		"undefined variable in a header": {
			entries: []*sm.MultiHttpEntry{request(&sm.MultiHttpEntryRequest{Headers: []*sm.HttpHeader{{Name: "X-A", Value: "${nope}"}}})},
			event:   "Variable is not defined: nope", fields: undefined(0, srv.URL+"/x"),
		},
		"undefined variable in a query name": {
			entries: []*sm.MultiHttpEntry{request(&sm.MultiHttpEntryRequest{QueryFields: []*sm.QueryField{{Name: "${nope}", Value: "v"}}})},
			event:   "Variable is not defined: nope", fields: undefined(0, srv.URL+"/x"),
		},
		"undefined variable in a query value": {
			entries: []*sm.MultiHttpEntry{request(&sm.MultiHttpEntryRequest{QueryFields: []*sm.QueryField{{Name: "n", Value: "${nope}"}}})},
			event:   "Variable is not defined: nope", fields: undefined(0, srv.URL+"/x"),
		},
		"undefined variable in the body": {
			entries: []*sm.MultiHttpEntry{request(&sm.MultiHttpEntryRequest{
				Method: sm.HttpMethod_POST, Body: &sm.HttpRequestBody{ContentType: "text/plain", Payload: []byte("${nope}")},
			})},
			event: "Variable is not defined: nope", fields: undefined(0, srv.URL+"/x"),
		},
		"variable of the same entry": {
			entries: []*sm.MultiHttpEntry{{
				Request:   &sm.MultiHttpEntryRequest{Url: srv.URL + "/json?s=${s}"},
				Variables: []*sm.MultiHttpEntryVariable{{Name: "s", Expression: "$.s"}},
			}},
			event: "Variable is not defined: s", fields: undefined(0, srv.URL+"/json?s=${s}"),
		},
		"variable that matched nothing": {
			entries: []*sm.MultiHttpEntry{vars("$.s"), vars("$.missing"), get(srv.URL + "/x?s=${s}")},
			event:   "Variable is not defined: s", fields: undefined(2, srv.URL+"/x?s=${s}"),
			paths:    []string{"/json", "/json"},
			requests: 2,
		},
		"invalid URL": {
			entries: []*sm.MultiHttpEntry{get("not a url ${1a}")},
			event:   "Invalid URL: not a url ${1a}", fields: map[string]any{"entry": 0, "url": "not a url ${1a}", "source": "console"},
		},
		"connection refused": {
			entries: []*sm.MultiHttpEntry{get("http://127.0.0.1:1/")},
			event:   "Request error", fields: map[string]any{"entry": 0, "url": "http://127.0.0.1:1/", "class": "request error", "code": 1212},
			requests: 1,
		},
		"header value with a line break": {
			entries: []*sm.MultiHttpEntry{vars("$.s"), request(&sm.MultiHttpEntryRequest{Headers: []*sm.HttpHeader{{Name: "X-A", Value: "${nl}"}}})},
			event:   "Request error", fields: map[string]any{"entry": 1, "url": srv.URL + "/x", "class": "request error", "code": 1000},
			paths:    []string{"/json"},
			requests: 2,
		},
		"switching protocols": {
			entries: []*sm.MultiHttpEntry{get(srv.URL + "/switch")},
			event:   "Request error", fields: map[string]any{"entry": 0, "code": 1000},
			err:      "unsupported response status: 101 Switching Protocols",
			paths:    []string{"/switch"},
			requests: 1,
		},
		"variable over the match cap": {
			entries: []*sm.MultiHttpEntry{{
				Request:   &sm.MultiHttpEntryRequest{Url: srv.URL + "/many"},
				Variables: []*sm.MultiHttpEntryVariable{{Name: "v", Expression: "$[*]"}},
			}},
			event: "Cannot extract variable v", fields: map[string]any{"entry": 0, "url": srv.URL + "/many", "variable": "v"},
			err: "more than 100000 matches", paths: []string{"/many"}, requests: 1,
		},
		"variable on a body that is not JSON": {
			entries: []*sm.MultiHttpEntry{{
				Request:   &sm.MultiHttpEntryRequest{Url: srv.URL + "/text"},
				Variables: []*sm.MultiHttpEntryVariable{{Name: "v", Expression: "$.a"}},
			}},
			event: "Cannot extract variable v", fields: map[string]any{"entry": 0, "url": srv.URL + "/text", "variable": "v"},
			err: "the body is not valid JSON", paths: []string{"/text"}, requests: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(srv.requests())

			o := probeCheck(t, checkOf(append(tc.entries, get(srv.URL+"/never"))...))
			require.False(t, o.ok)

			got := srv.paths()[before:]
			require.True(t, slices.Equal(tc.paths, got), "paths %v", got)
			require.Len(t, o.series["probe_http_requests_total"], tc.requests)
			require.NotContains(t, o.logs.msgs(), "Starting request to "+srv.URL+"/never...")
			require.Equal(t, "aborted", o.logs[len(o.logs)-1]["errorCode"])

			ev := o.logs.event(tc.event)
			require.NotNil(t, ev, o.logs.msgs())

			for k, v := range tc.fields {
				require.Equal(t, v, ev[k], k)
			}

			if tc.err != "" {
				require.Contains(t, ev["error"], tc.err)
			}

			if tc.event == "Request error" {
				failed := o.with("probe_http_requests_total", map[string]string{"name": fmt.Sprint(len(tc.entries) - 1)})
				require.Len(t, failed, 1)
				require.Equal(t, "0", failed[0].labels["status"])
				require.NotContains(t, failed[0].labels, "proto")
			}
		})
	}
}

// TestRunContext covers a run that cannot start its first request: a cancelled run is aborted
// with no run metrics, and a run past its deadline times out with the script duration and the
// byte counts but no iteration duration. Neither records entry metrics.
func TestRunContext(t *testing.T) {
	srv := newRecorder(t, nil)
	p := newProber(context.Background(), t, zerolog.Nop(), checkOf(get(srv.URL+"/a"), get(srv.URL+"/b")))

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	t.Cleanup(cancel)

	for name, tc := range map[string]struct {
		ctx    context.Context
		code   string
		series int // of each run metric
	}{
		"cancelled":       {ctx: cancelled, code: "aborted"},
		"deadline passed": {ctx: expired, code: "timeout", series: 1},
	} {
		t.Run(name, func(t *testing.T) {
			o := runProbe(tc.ctx, t, p)
			require.False(t, o.ok)
			require.Empty(t, srv.requests())
			require.Equal(t, tc.code, o.logs[len(o.logs)-1]["errorCode"])
			require.NotContains(t, o.logs.msgs(), "Starting request to "+srv.URL+"/b...")
			require.NotContains(t, o.series, "probe_http_requests_total")
			require.NotContains(t, o.series, "probe_iteration_duration_seconds")

			for _, m := range []string{"probe_script_duration_seconds", "probe_data_sent_bytes", "probe_data_received_bytes"} {
				require.Len(t, o.series[m], tc.series, m)
			}

			if tc.series == 0 {
				require.Zero(t, o.duration)
			} else {
				require.Equal(t, o.series["probe_script_duration_seconds"][0].value, o.duration)
			}
		})
	}
}

// TestCookiesAndRedirects covers a redirect that is never followed, a cookie that a 3xx sets for
// the next entry, and a cookie store that starts empty in each run.
func TestCookiesAndRedirects(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "c1", Path: "/"})
			http.Redirect(w, r, "/never", http.StatusFound)
		}
	})

	check := checkOf(
		get(srv.URL+"/login", &sm.MultiHttpEntryAssertion{
			Subject: sm.MultiHttpEntryAssertionSubjectVariant_HTTP_STATUS_CODE, Condition: sm.MultiHttpEntryAssertionConditionVariant_EQUALS, Value: "302",
		}),
		get(srv.URL+"/home"),
	)

	ctx, cancel := testhelper.Context(context.Background(), t)
	defer cancel()

	p := newProber(ctx, t, zerolog.Nop(), check)

	for run := range 2 {
		before := len(srv.requests())

		o := runProbe(ctx, t, p)
		require.True(t, o.ok, o.logs.msgs())
		require.Equal(t, []string{"/login", "/home"}, srv.paths()[before:])

		reqs := srv.requests()[before:]
		require.NotContains(t, reqs[0].header, "Cookie", "run %d", run)
		require.Equal(t, "session=c1", reqs[1].header.Get("Cookie"), "run %d", run)
	}
}

func TestLogs(t *testing.T) {
	big := strings.Repeat("é", 1001)
	split := strings.Repeat("a", 999) + "😀b" // the 1000th UTF-16 unit is the first half of a pair
	emoji := strings.Repeat("😀", 600)

	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/big":
			_, _ = io.WriteString(w, big)
		case "/split":
			_, _ = io.WriteString(w, split)
		case "/emoji":
			_, _ = io.WriteString(w, emoji)
		case "/wide":
			_, _ = io.WriteString(w, strings.Repeat("a", 60<<10))
		default:
			_, _ = io.WriteString(w, "abc")
		}
	})

	bodyEvent := func(o outcome, url string) []string {
		var out []string

		for _, m := range o.logs.msgs() {
			if strings.HasPrefix(m, "Response body received from "+url+": ") {
				out = append(out, strings.TrimPrefix(m, "Response body received from "+url+": "))
			}
		}

		return out
	}

	t.Run("version event comes first", func(t *testing.T) {
		o := probeCheck(t, checkOf(get(srv.URL+"/abc")))
		require.True(t, o.ok)
		require.Equal(t, "Check will be run by the native prober", o.logs[0]["msg"])
		require.Equal(t, version.Short(), o.logs[0]["version"])
		require.Empty(t, bodyEvent(o, srv.URL+"/abc"), "the body is logged only with the log responses option")
	})

	t.Run("request and response events", func(t *testing.T) {
		o := probeCheck(t, checkOf(get(srv.URL+"/abc")))
		require.True(t, o.ok)
		require.Equal(t, map[string]any{"level": "info", "msg": "Starting request to " + srv.URL + "/abc...", "source": "console"}, o.logs[1])
		require.Equal(t, map[string]any{"level": "info", "msg": "Response received from " + srv.URL + "/abc, status 200", "source": "console"}, o.logs[2])
	})

	t.Run("content length warning", func(t *testing.T) {
		header := func(v string) *sm.MultiHttpEntry {
			return &sm.MultiHttpEntry{Request: &sm.MultiHttpEntryRequest{
				Method: sm.HttpMethod_POST, Url: srv.URL + "/abc?${v}", Headers: []*sm.HttpHeader{{Name: "content-length", Value: v}},
				Body: &sm.HttpRequestBody{ContentType: "text/plain", Payload: []byte("abc")},
			}}
		}

		o := probeCheck(t, checkOf(
			&sm.MultiHttpEntry{Request: &sm.MultiHttpEntryRequest{Url: srv.URL + "/abc"}, Variables: []*sm.MultiHttpEntryVariable{{Name: "v", Type: sm.MultiHttpEntryVariableType_REGEX, Expression: "(b)"}}},
			header("3"), header("5"),
		))
		require.True(t, o.ok)

		var warnings []map[string]any

		for _, e := range o.logs {
			if e["level"] == "warning" {
				warnings = append(warnings, e)
			}
		}

		require.Equal(t, []map[string]any{{
			"level": "warning",
			"msg":   `The specified Content-Length header "5" in the POST request for ` + srv.URL + `/abc?${v} doesn't match the actual request body length of 3, so it will be ignored!`,
		}}, warnings, "the configured URL, not the final one")
		reqs := srv.requests()[len(srv.requests())-2:]
		require.Equal(t, []int64{3, 3}, []int64{reqs[0].contentLength, reqs[1].contentLength}, "the body length is sent")
	})

	// Each warning quotes the 60 KiB value, so the fifth one passes the cap of the run's events.
	t.Run("events past the cap are dropped with a notice", func(t *testing.T) {
		entries := []*sm.MultiHttpEntry{{
			Request:   &sm.MultiHttpEntryRequest{Url: srv.URL + "/wide"},
			Variables: []*sm.MultiHttpEntryVariable{{Name: "v", Type: sm.MultiHttpEntryVariableType_REGEX, Expression: "(a+)"}},
		}}

		for range 5 {
			entries = append(entries, &sm.MultiHttpEntry{Request: &sm.MultiHttpEntryRequest{
				Method: sm.HttpMethod_POST, Url: srv.URL + "/abc", Headers: []*sm.HttpHeader{{Name: "content-length", Value: "${v}"}},
				Body: &sm.HttpRequestBody{ContentType: "text/plain", Payload: []byte("abc")},
			}})
		}

		o := probeCheck(t, checkOf(entries...))
		require.True(t, o.ok)
		require.Equal(t, map[string]any{"level": "error", "msg": "Log output truncated at 261120 bytes"}, o.logs[len(o.logs)-1])

		warnings := 0

		for _, m := range o.logs.msgs() {
			if strings.HasPrefix(m, "The specified Content-Length header") {
				warnings++
			}
		}

		require.Equal(t, 4, warnings, "the fifth warning is dropped")
	})

	t.Run("body excerpt is cut at 1000 characters", func(t *testing.T) {
		check := checkOf(get(srv.URL + "/big"))
		check.Settings.Multihttp.LogResponses = true

		o := probeCheck(t, check)
		require.True(t, o.ok)
		require.Equal(t, []string{big[:len(big)-len("é")]}, bodyEvent(o, srv.URL+"/big"))
	})

	// k6 cuts at 1000 UTF-16 units too, but logs U+FFFD for a split pair.
	t.Run("body excerpt counts UTF-16 units and does not split a pair", func(t *testing.T) {
		check := checkOf(get(srv.URL+"/split"), get(srv.URL+"/emoji"))
		check.Settings.Multihttp.LogResponses = true

		o := probeCheck(t, check)
		require.True(t, o.ok)
		require.Equal(t, []string{split[:999]}, bodyEvent(o, srv.URL+"/split"))
		require.Equal(t, []string{emoji[:500*len("😀")]}, bodyEvent(o, srv.URL+"/emoji"))
	})
}
