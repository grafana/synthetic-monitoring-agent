package native_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/grafana/synthetic-monitoring-agent/internal/model"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native"
	"github.com/grafana/synthetic-monitoring-agent/internal/testhelper"
	sm "github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

// TestNestingLimits pins the nesting depths at which the JSON and HTML parsers stop, which also
// bound every walk of the parsed tree. k6 v1 and v2 stop at the same depths with the same errors.
func TestNestingLimits(t *testing.T) {
	const maxBody = 10 << 20

	bodies := map[string]string{
		"/json-10000": strings.Repeat("[", 10000) + strings.Repeat("]", 10000),
		"/json-10001": strings.Repeat("[", 10001) + strings.Repeat("]", 10001),
		"/json-open":  strings.Repeat("[", maxBody),
		"/html-509":   strings.Repeat("<div>", 509), // with html and body, 511 open elements
		"/html-513":   strings.Repeat("<div>", 513),
		"/html-open":  strings.Repeat("<div>", maxBody/5),
	}

	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, bodies[r.URL.Path])
	})

	jsonCheck := func(path string) *sm.MultiHttpEntry {
		return get(srv.URL+path, &sm.MultiHttpEntryAssertion{Type: sm.MultiHttpEntryAssertionType_JSON_PATH_ASSERTION, Expression: "$[0]"})
	}
	htmlCheck := func(path string) *sm.MultiHttpEntry {
		e := get(srv.URL + path)
		e.Variables = []*sm.MultiHttpEntryVariable{{Type: sm.MultiHttpEntryVariableType_CSS_SELECTOR, Name: "v", Expression: "div"}}

		return e
	}

	for _, tc := range []struct {
		entry *sm.MultiHttpEntry
		msg   string // the error event; empty when the run passes
		err   string
	}{
		{entry: jsonCheck("/json-10000")},
		{entry: jsonCheck("/json-10001"), msg: "Assertion failed: $[0] exists", err: "the body is not valid JSON: exceeded max depth"},
		{entry: jsonCheck("/json-open"), msg: "Assertion failed: $[0] exists", err: "the body is not valid JSON: exceeded max depth"},
		{entry: htmlCheck("/html-509")},
		{entry: htmlCheck("/html-513"), msg: "Cannot extract variable v", err: "html: open stack of elements exceeds 512 nodes"},
		{entry: htmlCheck("/html-open"), msg: "Cannot extract variable v", err: "html: open stack of elements exceeds 512 nodes"},
	} {
		t.Run(tc.entry.Request.Url[len(srv.URL)+1:], func(t *testing.T) {
			o := probeCheck(t, checkOf(tc.entry))
			require.Equal(t, tc.msg == "", o.ok, o.logs.msgs())

			if tc.msg != "" {
				require.Equal(t, tc.err, o.logs.event(tc.msg)["error"])
			}
		})
	}
}

// TestRunState checks that no variable or cookie of a run reaches another run of the same check,
// in runs one after the other and at the same time. Run it with -race.
func TestRunState(t *testing.T) {
	const parallel = 8

	var (
		mu    sync.Mutex
		n     int
		wait  int           // the /set requests that wait for each other
		ready chan struct{} // closed when they all arrived
	)

	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/set":
			mu.Lock()
			n++
			id, all := n, ready

			if wait--; wait == 0 {
				close(ready)
			}
			mu.Unlock()

			select {
			case <-all:
			case <-r.Context().Done():
			}

			if r.Header.Get("Cookie") != "" {
				w.WriteHeader(http.StatusBadRequest) // a cookie of another run
				return
			}

			http.SetCookie(w, &http.Cookie{Name: "id", Value: fmt.Sprint(id)})
			_, _ = fmt.Fprintf(w, "id=%d", id)
		case "/check":
			if c, err := r.Cookie("id"); err != nil || c.Value != r.URL.Query().Get("id") {
				w.WriteHeader(http.StatusConflict) // a variable or a cookie of another run
			}
		}
	})

	u, err := url.Parse(srv.URL)
	require.NoError(t, err)

	status200 := &sm.MultiHttpEntryAssertion{
		Type: sm.MultiHttpEntryAssertionType_TEXT, Subject: sm.MultiHttpEntryAssertionSubjectVariant_HTTP_STATUS_CODE,
		Condition: sm.MultiHttpEntryAssertionConditionVariant_EQUALS, Value: "200",
	}
	set := get("http://run.test:"+u.Port()+"/set", status200)
	set.Variables = []*sm.MultiHttpEntryVariable{{Type: sm.MultiHttpEntryVariableType_REGEX, Name: "id", Expression: `id=(\d+)`}}
	check := get("http://run.test:"+u.Port()+"/check?id=${id}", status200)

	ctx, cancel := testhelper.Context(context.Background(), t)
	t.Cleanup(cancel)

	p, err := native.NewProber(ctx, checkOf(set, check), zerolog.Nop(), http.Header{}, native.Network{})
	require.NoError(t, err)

	p.SetLookup(func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	})

	runs := func(k int) []bool {
		mu.Lock()
		wait, ready = k, make(chan struct{})
		mu.Unlock()

		oks := make([]bool, k)

		var wg sync.WaitGroup
		for i := range oks {
			wg.Go(func() {
				var logs events

				oks[i], _ = prober.Run(ctx, p, "target", prometheus.NewRegistry(), &logs, "exec")
			})
		}

		wg.Wait()

		return oks
	}

	for range 2 {
		require.Equal(t, []bool{true}, runs(1))
	}

	for _, ok := range runs(parallel) {
		require.True(t, ok)
	}
}

// TestExpressionsStopAtTimeout checks that a selector whose test of each node walks its siblings,
// and a regex that backtracks on every split of a run of a's, stop at the check timeout: on these
// bodies they would take much longer. The error must not quote the body.
func TestExpressionsStopAtTimeout(t *testing.T) {
	bodies := map[string]string{"/p": strings.Repeat("<p>", 200_000), "/a": strings.Repeat("a", 60) + "!"}

	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, bodies[r.URL.Path])
	})

	const slow = `(a+)+$`

	for name, tc := range map[string]struct {
		entry *sm.MultiHttpEntry
		event string
		err   string
	}{
		"css variable": {
			entry: &sm.MultiHttpEntry{
				Request:   &sm.MultiHttpEntryRequest{Url: srv.URL + "/p"},
				Variables: []*sm.MultiHttpEntryVariable{{Type: sm.MultiHttpEntryVariableType_CSS_SELECTOR, Name: "v", Expression: "p:nth-child(2n+1000000)"}},
			},
			event: "Cannot extract variable v", err: "context deadline exceeded",
		},
		"regex variable": {
			entry: &sm.MultiHttpEntry{
				Request:   &sm.MultiHttpEntryRequest{Url: srv.URL + "/a"},
				Variables: []*sm.MultiHttpEntryVariable{{Type: sm.MultiHttpEntryVariableType_REGEX, Name: "v", Expression: slow}},
			},
			event: "Cannot extract variable v", err: "match timeout",
		},
		"regex assertion": {
			entry: get(srv.URL+"/a", &sm.MultiHttpEntryAssertion{Type: sm.MultiHttpEntryAssertionType_REGEX_ASSERTION, Expression: slow}),
			event: "Assertion failed: body matches /" + slow + "/", err: "match timeout",
		},
	} {
		t.Run(name, func(t *testing.T) {
			check := checkOf(tc.entry)
			check.Timeout = 1000

			done := make(chan outcome, 1)

			go func() { done <- probeCheck(t, check) }()

			select {
			case o := <-done:
				require.False(t, o.ok)

				ev := o.logs.event(tc.event)
				require.NotNil(t, ev, o.logs.msgs())
				require.Contains(t, ev["error"], tc.err)
				require.NotContains(t, ev["error"], "aaaa")
				require.Equal(t, "timeout", o.logs.event("script did not execute successfully")["errorCode"])
			case <-time.After(5 * time.Second):
				t.Fatal("the run did not stop at the check timeout")
			}
		})
	}
}

// TestUnboundedSelectors checks that :has(), the descendant combinator and ~ select nothing in
// any form: one test of them can examine the page many times over, so the run could not stop it
// at the check timeout. > and + test one node per step, so they still select.
func TestUnboundedSelectors(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `<div><a href="x">link</a></div><p>para</p>`)
	})

	for sel, want := range map[string]string{
		"a":               "v=link",
		"div:has(a)":      "v=",
		"div:HAS(a)":      "v=",
		`div:h\61s(a)`:    "v=",
		"div:haschild(a)": "v=",
		"a:not(:has(b))":  "v=",
		"div > a":         "v=link",
		"div + p":         "v=para",
		"div a":           "v=",
		"div\ta":          "v=",
		"b, div a":        "v=",
		"a:not(p a)":      "v=",
		"div ~ p":         "v=",
		"div~p":           "v=",
	} {
		t.Run(sel, func(t *testing.T) {
			e := get(srv.URL + "/html")
			e.Variables = []*sm.MultiHttpEntryVariable{{Type: sm.MultiHttpEntryVariableType_CSS_SELECTOR, Name: "v", Expression: sel}}

			before := len(srv.requests())

			o := probeCheck(t, checkOf(e, get(srv.URL+"/next?v=${v}")))
			require.True(t, o.ok, o.logs.msgs())
			require.Equal(t, want, srv.requests()[before+1].query)
		})
	}
}

// TestRunSizeLimits checks the size caps of a run: its variable values together,
// a text built from them, and the texts of one request together, each at most 10 MiB.
func TestRunSizeLimits(t *testing.T) {
	const mib = 1 << 20

	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/6mib" {
			_, _ = io.WriteString(w, strings.Repeat("x", 6*mib))
		} else {
			_, _ = io.WriteString(w, strings.Repeat("x", mib))
		}
	})

	all := func(path, name string) *sm.MultiHttpEntry {
		e := get(srv.URL + path)
		e.Variables = []*sm.MultiHttpEntryVariable{{Type: sm.MultiHttpEntryVariableType_REGEX, Name: name, Expression: `[\s\S]*`}}

		return e
	}
	post := &sm.MultiHttpEntry{Request: &sm.MultiHttpEntryRequest{
		Url: srv.URL + "/sink", Method: sm.HttpMethod_POST,
		Body: &sm.HttpRequestBody{ContentType: "text/plain", Payload: []byte(strings.Repeat("${v}", 11))},
	}}

	headers := get(srv.URL + "/sink")
	for i := range 11 {
		headers.Request.Headers = append(headers.Request.Headers, &sm.HttpHeader{Name: fmt.Sprintf("X-%d", i), Value: "${v}"})
	}

	for name, tc := range map[string]struct {
		check      model.Check
		msg, error string
		paths      []string
	}{
		"variables": {
			check: checkOf(all("/6mib", "a"), all("/6mib", "b")),
			msg:   "Cannot extract variable b", error: "the variables of the run are larger than 10485760 bytes",
			paths: []string{"/6mib", "/6mib"},
		},
		"built text": {
			check: checkOf(all("/1mib", "v"), post),
			msg:   "Request error", error: "the text with its variables is larger than 10485760 bytes",
			paths: []string{"/1mib"},
		},
		"request texts": {
			check: checkOf(all("/1mib", "v"), headers),
			msg:   "Request error", error: "the text with its variables is larger than 10485760 bytes",
			paths: []string{"/1mib"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(srv.paths())

			o := probeCheck(t, tc.check)
			require.False(t, o.ok)
			require.Equal(t, tc.error, o.logs.event(tc.msg)["error"], o.logs.msgs())
			require.Equal(t, "aborted", o.logs.event("script did not execute successfully")["errorCode"])
			require.Equal(t, tc.paths, srv.paths()[before:])
		})
	}
}
