package native

import (
	"bytes"
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/go-logfmt/logfmt"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/grafana/synthetic-monitoring-agent/internal/model"
	sm "github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

type lines []string

func (l *lines) Log(kv ...any) error {
	line, err := logfmt.MarshalKeyvals(kv...)
	*l = append(*l, string(line))

	return err
}

// TestLogLimits covers the cut of an event longer than maxEvent and the drop of every event
// once the events of the run pass maxLogs.
func TestLogLimits(t *testing.T) {
	var got lines

	r := run{logger: &got}

	r.log("warning", "'x' has the value '"+strings.Repeat("é", maxEvent)+"'", "source", "console")
	require.Len(t, got, 1)
	require.LessOrEqual(t, len(got[0])+1, maxEvent)
	require.Greater(t, len(got[0])+1, maxEvent-2, "cut at a character boundary, not shorter")
	require.True(t, utf8.ValidString(got[0]))
	require.True(t, strings.HasPrefix(got[0], `level=warning msg="'x' has the value 'éé`), got[0][:50])
	require.True(t, strings.HasSuffix(got[0], `" source=console`), "the other fields stay")

	for range 4 {
		r.log("info", strings.Repeat("a", maxEvent-100))
	}

	require.Len(t, got, 3, "the third event of the loop passes maxLogs")
	require.True(t, r.logsCut)

	r.log("info", "small")
	require.Len(t, got, 3, "no event after the cut")
	require.LessOrEqual(t, r.logged, maxLogs)
}

// TestMetricsLimit covers the line size and the cut of the entry and assertion series,
// the last first, while the run series stay.
func TestMetricsLimit(t *testing.T) {
	require.Equal(t, len(`probe_x{a="1",b="q\"\\\n"} 0.500000`+"\n"), lineSize("probe_x", 0.5, prometheus.Labels{"b": "q\"\\\n", "a": "1"}))
	require.Equal(t, len("probe_x 2.000000\n"), lineSize("probe_x", 2, nil))

	var c collector

	url := strings.Repeat("u", 1000)
	for i := range 200 {
		c.add("probe_http_requests_total", 1, prometheus.Labels{"name": string(rune('a' + i%26)), "url": url, "n": strings.Repeat("x", i)})
	}

	c.add("probe_check_success_rate", 1, prometheus.Labels{"url": url})
	c.add("probe_script_duration_seconds", 1, nil)

	small, first := collector{c[0]}, c[0]
	require.False(t, small.cut(), "a run within the limit keeps its series")
	require.True(t, c.cut())

	total := 0
	for _, s := range c {
		total += s.size
	}

	require.LessOrEqual(t, total, maxMetrics)
	require.Equal(t, "probe_script_duration_seconds", c[len(c)-1].name, "the run series stay")
	require.Equal(t, "probe_http_requests_total", c[len(c)-2].name, "the assertion series went first")
	require.Equal(t, first.size, c[0].size, "the first entry series stay")
}

// TestBudget checks the budget that the entries of all runs share for the bodies they examine:
// half of GOMEMLIMIT, 64 times each body, and a run stops at once when it is full.
func TestBudget(t *testing.T) {
	const mib = 1 << 20

	prev := debug.SetMemoryLimit(math.MaxInt64)

	t.Cleanup(func() { debug.SetMemoryLimit(prev) })

	var ops bytes.Buffer

	r := &run{Prober: &Prober{logger: zerolog.New(&ops)}}

	require.NotNil(t, r.reserve(maxBody), "no GOMEMLIMIT, no budget")

	debug.SetMemoryLimit(128 * mib) // a budget of 64 MiB

	first, second := r.reserve(mib/2), r.reserve(mib/2) // 32 MiB each
	require.NotNil(t, first)
	require.NotNil(t, second)
	require.Nil(t, r.reserve(1))
	require.Contains(t, ops.String(), "multihttp memory budget is full")

	first()
	require.Nil(t, r.reserve(maxBody), "a body above the budget needs all of it")

	first = r.reserve(mib / 2)
	require.NotNil(t, first)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `["`+strings.Repeat("x", 1000)+`"]`)
	}))
	t.Cleanup(srv.Close)

	probe := func(a *sm.MultiHttpEntryAssertion) (bool, lines) {
		entry := &sm.MultiHttpEntry{Request: &sm.MultiHttpEntryRequest{Url: srv.URL}, Assertions: []*sm.MultiHttpEntryAssertion{a}}
		check := model.Check{Check: sm.Check{
			Id: 1, TenantId: 1, Target: "t", Job: "j", Timeout: 5000, Frequency: 60000,
			Settings: sm.CheckSettings{Multihttp: &sm.MultiHttpSettings{Entries: []*sm.MultiHttpEntry{entry}}},
		}}

		p, err := NewProber(context.Background(), check, zerolog.Nop(), http.Header{}, Network{})
		require.NoError(t, err)

		var logs lines

		ok, _ := p.Probe(context.Background(), "t", prometheus.NewRegistry(), &logs, "e")

		return ok, logs
	}
	parse := &sm.MultiHttpEntryAssertion{Type: sm.MultiHttpEntryAssertionType_JSON_PATH_ASSERTION, Expression: "$[0]"}
	text := &sm.MultiHttpEntryAssertion{Type: sm.MultiHttpEntryAssertionType_TEXT, Value: "x"}

	ok, logs := probe(parse)
	require.False(t, ok, "the budget is full")
	require.Contains(t, logs[len(logs)-1], "errorCode=aborted")

	ok, logs = probe(text)
	require.True(t, ok, "an entry that parses no body reserves nothing: %v", logs)

	first()
	second()

	ok, logs = probe(parse)
	require.True(t, ok, logs)
}
