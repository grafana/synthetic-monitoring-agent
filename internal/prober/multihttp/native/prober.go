// Package native runs multihttp checks in Go, without k6.
package native

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/andybalholm/cascadia"
	"github.com/dlclark/regexp2/v2"
	"github.com/go-logfmt/logfmt"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"golang.org/x/net/html"

	"github.com/grafana/synthetic-monitoring-agent/internal/model"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober/interpolation"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober/logger"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native/jsonpath"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native/regex"
	"github.com/grafana/synthetic-monitoring-agent/internal/version"
	sm "github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

var errUnsupportedCheck = errors.New("unsupported check")

// scenario is the value of the scenario label, which dashboards still group by.
const scenario = "default"

// Prober runs a multihttp check. It holds the compiled check and no state of a run.
type Prober struct {
	logger   zerolog.Logger
	settings *sm.MultiHttpSettings
	exprs    [][]expr // per entry: the assertions, then the variables
	reserved http.Header
	timeout  time.Duration
	network  Network
	lookup   lookupFunc // nil: the resolver of the host

	requestTimeout time.Duration // 0: 60 s
}

type expr struct {
	re   *regexp2.Regexp
	path jsonpath.Path
	sel  cascadia.Selector
}

// NewProber validates the check and compiles its expressions. Every run of the check uses network.
func NewProber(_ context.Context, check model.Check, logger zerolog.Logger, reservedHeaders http.Header, network Network) (Prober, error) {
	s := check.Settings.Multihttp
	if s == nil {
		return Prober{}, errUnsupportedCheck
	}

	if err := s.Validate(); err != nil {
		return Prober{}, err
	}

	// The agent validates a scheduled check, but a one-off run relies on the API for it.
	if check.Timeout < 1000 {
		return Prober{}, sm.ErrInvalidCheckTimeout
	}

	p := Prober{
		logger:   logger,
		settings: s,
		reserved: reservedHeaders,
		timeout:  time.Duration(check.Timeout) * time.Millisecond,
		network:  network,
	}

	for _, e := range s.Entries {
		var exprs []expr

		for _, a := range e.Assertions {
			x, err := compileAssertion(a)
			if err != nil {
				return Prober{}, fmt.Errorf("assertion %q: %w", a.Expression, err)
			}

			exprs = append(exprs, x)
		}

		for _, v := range e.Variables {
			x, err := compileVariable(v)
			if err != nil {
				return Prober{}, fmt.Errorf("variable %q: %w", v.Name, err)
			}

			exprs = append(exprs, x)
		}

		p.exprs = append(p.exprs, exprs)
	}

	return p, nil
}

func compileAssertion(a *sm.MultiHttpEntryAssertion) (x expr, err error) {
	if a.Condition == sm.MultiHttpEntryAssertionConditionVariant_TYPE_OF {
		return x, errors.New("the condition type of is not supported")
	}

	switch a.Type {
	case sm.MultiHttpEntryAssertionType_JSON_PATH_VALUE, sm.MultiHttpEntryAssertionType_JSON_PATH_ASSERTION:
		x.path, err = jsonpath.Compile(a.Expression)
	case sm.MultiHttpEntryAssertionType_REGEX_ASSERTION:
		x.re, err = regex.Compile(a.Expression)
	}

	return x, err
}

func compileVariable(v *sm.MultiHttpEntryVariable) (x expr, err error) {
	switch v.Type {
	case sm.MultiHttpEntryVariableType_JSON_PATH:
		x.path, err = jsonpath.Compile(v.Expression)
	case sm.MultiHttpEntryVariableType_REGEX:
		x.re, err = regex.Compile(v.Expression)
	case sm.MultiHttpEntryVariableType_CSS_SELECTOR:
		// As in k6/html, an invalid selector selects nothing: stored checks have them, and failing
		// those checks would only turn a variable that never had a value into a check that stops.
		// :has(), the descendant combinator and ~ select nothing too: one test of them can walk the
		// page once per ancestor or sibling at each step, and the run cannot stop it at the timeout.
		// shortcut: k6 matches them, so native differs on checks that use them; route those checks
		// to k6, or fork cascadia with a work budget, once checks use them.
		// String writes a descendant combinator as three spaces and ~ as " ~ ".
		g, err := cascadia.ParseGroup(v.Expression)
		if s := g.String(); err != nil || strings.Contains(s, ":has") || strings.Contains(s, "   ") || strings.Contains(s, " ~ ") {
			return expr{sel: func(*html.Node) bool { return false }}, nil
		}

		x.sel = g.Match
	}

	return x, err
}

// Name is the check type name, which is also the check_name label.
func (p Prober) Name() string {
	return "multihttp"
}

// Probe does one run of the check.
func (p Prober) Probe(ctx context.Context, _ string, registry *prometheus.Registry, logger logger.Logger, _ string) (bool, float64) {
	start := time.Now()

	// The check timeout limits the run also when the caller gives more time, as ad-hoc runs do.
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	d := newDialer(p.network.BlockedNets, p.lookup)
	d.logger = p.logger
	r := run{Prober: &p, logger: logger, client: newClient(d, p.network.Proxy), vars: map[string]string{}, checks: map[checkKey]*checkCount{}}
	// A request that ends does not stop its dial, which net/http keeps for reuse; this does.
	defer r.client.CloseIdleConnections()

	r.log("info", "Check will be run by the native prober", "version", version.Short())

	ok := r.entries(ctx)

	r.checkMetrics()

	end := round(time.Since(start).Seconds())
	timeout := errors.Is(ctx.Err(), context.DeadlineExceeded)
	sl := prometheus.Labels{"scenario": scenario}

	// As on the public k6 runner, a run stopped at the check timeout has no iteration duration but
	// has a script duration and byte counts; a cancelled run has none of them.
	if ctx.Err() == nil {
		r.metrics.add("probe_iteration_duration_seconds", end, sl)
	}

	duration := 0.0 // the scraper then reports the wall time
	if !errors.Is(ctx.Err(), context.Canceled) {
		duration = end
		r.metrics.add("probe_script_duration_seconds", end, nil)
		r.metrics.add("probe_data_sent_bytes", float64(d.sent.Load()), sl)
		r.metrics.add("probe_data_received_bytes", float64(d.received.Load()), sl)
	}

	// The notices and the run error event come after the cut, as on k6, so they are always written.
	if r.logsCut {
		_ = r.logger.Log("level", "error", "msg", fmt.Sprintf("Log output truncated at %d bytes", maxLogs))
	}

	if r.metrics.cut() {
		_ = r.logger.Log("level", "error", "msg", fmt.Sprintf("Metrics output truncated at %d bytes", maxMetrics))
	}

	if !ok {
		code, text := "aborted", "fatal error occurred while running the script"
		if timeout {
			code, text = "timeout", "the check timed out"
		}

		_ = r.logger.Log("level", "error", "msg", "script did not execute successfully", "error", text, "errorCode", code)
	}

	if err := registry.Register(r.metrics); err != nil {
		p.logger.Error().Err(err).Msg("cannot register collector")
		return false, 0
	}

	return ok, duration
}

// run is the state of one run: nothing in it outlives the run.
type run struct {
	*Prober
	logger  logger.Logger
	client  *http.Client
	vars    map[string]string
	metrics collector
	checks  map[checkKey]*checkCount
	order   []checkKey
	logged  int  // bytes of the events written, in logfmt
	logsCut bool // an event did not fit in maxLogs, so it and every later event were dropped
}

const (
	maxLogs  = 255 << 10 // of the events of a run
	maxEvent = 64 << 10  // of one event
)

// log writes one event. Like the k6 log cut after the last whole line, the first event that does
// not fit in maxLogs and every later one are dropped. A longer event than maxEvent is cut to fit,
// where k6 would fail the run.
func (r *run) log(level, msg string, kv ...any) {
	kv = append([]any{"level", level, "msg", msg}, kv...)

	if n := fit(kv); !r.logsCut && r.logged+n <= maxLogs {
		r.logged += n
		_ = r.logger.Log(kv...)
	} else {
		r.logsCut = true
	}
}

// fit cuts the longest text value of an event until its logfmt line, with the line feed, has at
// most maxEvent bytes, and gives the size of the line.
func fit(kv []any) int {
	for {
		line, _ := logfmt.MarshalKeyvals(kv...)

		n := len(line) + 1
		if n <= maxEvent {
			return n
		}

		i := -1
		for j := 1; j < len(kv); j += 2 {
			if s, ok := kv[j].(string); ok && (i < 0 || len(s) > len(kv[i].(string))) {
				i = j
			}
		}

		if i < 0 || kv[i] == "" {
			return n // only the field names are left, which never happens with the events of a run
		}

		s := kv[i].(string)

		end := max(0, len(s)-(n-maxEvent))
		for end > 0 && !utf8.RuneStart(s[end]) {
			end--
		}

		kv[i] = s[:end]
	}
}

type undefinedVariableError struct{ name string }

func (e *undefinedVariableError) Error() string { return "variable is not defined: " + e.name }

// expand replaces each ${name} reference with its value, in one pass, so an inserted value is
// never scanned again. As on k6, ${secrets.name} is not a variable reference and stays text.
func expand(s string, vars map[string]string) (string, error) {
	names := interpolation.VariableNames(s)
	if len(names) == 0 {
		return s, nil
	}

	pairs := make([]string, 0, 2*len(names))
	size := len(s)

	for _, name := range names {
		v, ok := vars[name]
		if !ok {
			return "", &undefinedVariableError{name}
		}

		ref := "${" + name + "}"
		size += strings.Count(s, ref) * (len(v) - len(ref))
		pairs = append(pairs, ref, v)
	}

	if size > maxText {
		return "", errTextSize
	}

	return strings.NewReplacer(pairs...).Replace(s), nil
}

// entries does the entries in order and reports whether the run can go on. A panic ends the run
// as aborted: the agent runs every check, while a k6 crash stops only its own process.
func (r *run) entries(ctx context.Context) (ok bool) {
	defer func() {
		if v := recover(); v != nil {
			logPanic(r.Prober.logger, v)

			ok = false
		}
	}()

	for i, e := range r.settings.Entries {
		if !r.entry(ctx, i, e) {
			return false
		}
	}

	return true
}

// entry reports whether the run can go on.
func (r *run) entry(ctx context.Context, i int, e *sm.MultiHttpEntry) bool {
	url, method := e.Request.Url, e.Request.Method.String()
	at := []any{"entry", i, "url", url}

	r.log("info", "Starting request to "+url+"...", "source", "console")

	req, err := r.request(ctx, e.Request)
	if err != nil {
		switch uv, ok := errors.AsType[*undefinedVariableError](err); {
		case ok:
			r.log("error", "Variable is not defined: "+uv.name, append(at, "source", "console")...)
		case errors.Is(err, errTextSize):
			r.log("error", "Request error", append(at, "class", "request error", "code", 1000, "error", err.Error())...)
		default:
			r.log("error", "Invalid URL: "+url, append(at, "source", "console")...)
		}

		return false
	}

	res, err := r.send(req)

	if ctx.Err() != nil {
		return false // the run error event tells the timeout or the cancel
	}

	r.entryMetrics(i, method, url, res)

	if err != nil {
		r.log("error", "Request error", append(at, "class", "request error", "code", res.code, "error", err.Error())...)
		return false
	}

	r.log("info", fmt.Sprintf("Response received from %s, status %d", url, res.status), "source", "console")

	if r.settings.LogResponses {
		r.log("info", "Response body received from "+url+": "+excerpt(res.body, 1000), "source", "console")
	}

	// All JSON assertions and variables of an entry examine one parse of the body.
	doc := sync.OnceValues(func() (any, error) {
		v, err := jsonpath.Parse(ctxReader{ctx, strings.NewReader(res.body)})
		if err != nil {
			return nil, fmt.Errorf("the body is not valid JSON: %w", err)
		}

		return v, nil
	})

	exprs := r.exprs[i]

	if parses(e) {
		release := r.reserve(len(res.body))
		if release == nil {
			return false
		}

		defer release()
	}

	for j, a := range e.Assertions {
		name := assertionName(a)
		pass, err := r.assert(ctx, a, exprs[j], &res, doc)
		r.count(checkKey{name, method, url}, pass)

		if !pass {
			if uv, ok := errors.AsType[*undefinedVariableError](err); ok {
				r.log("error", "Variable is not defined: "+uv.name, append(at, "source", "console")...)
			}

			kv := append([]any{"source", "console"}, at...)
			if err != nil {
				kv = append(kv, "error", err.Error())
			}

			r.log("error", "Assertion failed: "+name, kv...)

			return false
		}
	}

	for j, v := range e.Variables {
		val, found, err := r.extract(ctx, v, exprs[len(e.Assertions)+j], res.body, doc)
		if err == nil && found {
			err = r.fits(v.Name, val)
		}

		if err != nil {
			r.log("error", "Cannot extract variable "+v.Name, append(at, "variable", v.Name, "error", err.Error())...)
			return false
		}

		if found {
			r.vars[v.Name] = val
		} else {
			delete(r.vars, v.Name) // a variable without a match has no value
		}
	}

	return true
}

// found is false when the variable has no value.
func (r *run) extract(ctx context.Context, v *sm.MultiHttpEntryVariable, x expr, body string, doc func() (any, error)) (string, bool, error) {
	switch v.Type {
	case sm.MultiHttpEntryVariableType_REGEX:
		m, err := regex.Find(ctx, x.re, body)
		if err != nil || m == nil {
			return "", false, err
		}

		return regex.Value(m), true, nil

	case sm.MultiHttpEntryVariableType_CSS_SELECTOR:
		return cssValue(ctx, body, x.sel, v.Attribute)
	}

	root, err := doc()
	if err != nil {
		return "", false, err
	}

	matches, err := x.path.Eval(ctx, root)
	if err != nil || len(matches) == 0 {
		return "", false, err
	}

	return jsonpath.Text(matches[0]), true, nil
}

// cssValue is the value of a CSS selector variable: the inner HTML of the first match, or its
// attribute. Without a match, an attribute has no value and the inner HTML is empty text.
func cssValue(ctx context.Context, body string, sel cascadia.Selector, attr string) (string, bool, error) {
	doc, err := html.Parse(ctxReader{ctx, strings.NewReader(body)})
	if err != nil {
		return "", false, err
	}

	// A selector can test the siblings or the subtree of each node, so the walk stops at the
	// deadline between nodes.
	n := cascadia.Query(doc, deadline{ctx, sel})
	if err := ctx.Err(); err != nil {
		return "", false, err
	}

	switch {
	case attr == "" && n == nil:
		return "", true, nil
	case attr == "":
		var b strings.Builder
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			_ = html.Render(&b, c)
		}

		return b.String(), true, nil
	case n == nil:
		return "", false, nil
	}

	attr = strings.ToLower(attr) // the parser lowercases attribute names
	for _, a := range n.Attr {
		if a.Namespace == "" && a.Key == attr {
			return a.Val, true, nil
		}
	}

	return "", false, nil
}

// deadline matches every node once ctx is done, which ends a cascadia walk.
type deadline struct {
	ctx context.Context
	m   cascadia.Matcher
}

func (d deadline) Match(n *html.Node) bool { return d.ctx.Err() != nil || d.m.Match(n) }

// ctxReader makes a parser that takes no ctx stop at the check timeout.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}

	return c.r.Read(p[:min(len(p), 4096)])
}

// excerpt is the first n UTF-16 code units of s, as k6 cuts it, without the first half of a split
// surrogate pair.
func excerpt(s string, n int) string {
	for i, r := range s {
		if n -= utf16.RuneLen(r); n < 0 {
			return s[:i]
		}
	}

	return s
}
