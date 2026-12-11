package native_test

import (
	"io"
	"maps"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	sm "github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

// TestMetrics checks the series of a run whose entries get a 200 twice from the same URL, a 404,
// a 302 and then a request error, which stops the run.
func TestMetrics(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing":
			w.WriteHeader(http.StatusNotFound)
		case "/moved":
			http.Redirect(w, r, "/never", http.StatusFound)
		default:
			_, _ = io.WriteString(w, `{"v":"x"}`)
		}
	})

	status200 := &sm.MultiHttpEntryAssertion{
		Subject: sm.MultiHttpEntryAssertionSubjectVariant_HTTP_STATUS_CODE, Condition: sm.MultiHttpEntryAssertionConditionVariant_EQUALS, Value: "200",
	}
	check := checkOf(
		&sm.MultiHttpEntry{
			Request:    &sm.MultiHttpEntryRequest{Url: srv.URL + "/ok"},
			Assertions: []*sm.MultiHttpEntryAssertion{status200},
			Variables:  []*sm.MultiHttpEntryVariable{{Name: "v", Expression: "$.v"}},
		},
		get(srv.URL+"/ok"),
		&sm.MultiHttpEntry{Request: &sm.MultiHttpEntryRequest{Method: sm.HttpMethod_POST, Url: srv.URL + "/missing?v=${v}"}},
		get(srv.URL+"/moved"),
		get("http://127.0.0.1:1/", status200), // never evaluated, so it has no series
	)

	o := probeCheck(t, check)
	require.False(t, o.ok)
	require.Equal(t, []string{"/ok", "/ok", "/missing", "/moved"}, srv.paths(), "a 4xx does not stop the run and a 3xx is not followed")
	require.Equal(t, "aborted", o.logs[len(o.logs)-1]["errorCode"])

	labels := func(name, method, url, status string) map[string]string {
		l := map[string]string{"name": name, "method": method, "url": url, "status": status, "scenario": "default"}
		if status != "0" {
			l["proto"] = "HTTP/1.1"
		}

		return l
	}

	for _, e := range []struct {
		labels                           map[string]string
		failed, expected, code, httpCode float64
	}{
		{labels("0", "GET", srv.URL+"/ok", "200"), 0, 1, 0, 200},
		{labels("1", "GET", srv.URL+"/ok", "200"), 0, 1, 0, 200},
		{labels("2", "POST", srv.URL+"/missing?v=${v}", "404"), 1, 0, 1404, 404},
		{labels("3", "GET", srv.URL+"/moved", "302"), 0, 1, 0, 302},
		{labels("4", "GET", "http://127.0.0.1:1/", "0"), 1, 0, 1212, 0},
	} {
		t.Run("entry "+e.labels["name"], func(t *testing.T) {
			entry := map[string]string{"name": e.labels["name"]}

			for name, want := range map[string]float64{
				"probe_http_requests_total":        1,
				"probe_http_requests_failed":       e.failed,
				"probe_http_requests_failed_total": e.failed,
				"probe_http_ssl":                   0,
				"probe_http_got_expected_response": e.expected,
				"probe_http_error_code":            e.code,
				"probe_http_status_code":           e.httpCode,
				"probe_http_info":                  1,
			} {
				require.Equal(t, []sample{{e.labels, want}}, o.with(name, entry), name)
			}

			total := o.with("probe_http_total_duration_seconds", entry)
			require.Len(t, total, 1)
			require.Equal(t, e.labels, total[0].labels)

			// The duration starts when the request gets a connection, so a refused one has none.
			if e.httpCode == 0 {
				require.Zero(t, total[0].value)
			} else {
				require.Greater(t, total[0].value, 0.0)
			}

			// No version without a response protocol.
			if _, ok := e.labels["proto"]; ok {
				require.Equal(t, []sample{{e.labels, 1.1}}, o.with("probe_http_version", entry))
			} else {
				require.Empty(t, o.with("probe_http_version", entry))
			}
		})
	}

	t.Run("assertions", func(t *testing.T) {
		l := map[string]string{"check": `status code equals "200"`, "method": "GET", "url": srv.URL + "/ok", "scenario": "default"}
		require.Equal(t, []sample{{l, 1}}, o.series["probe_check_success_rate"])
		require.ElementsMatch(t, []sample{{plus(l, "result", "pass"), 1}, {plus(l, "result", "fail"), 0}}, o.series["probe_checks_total"])

		ev := o.logs.event("check result")
		require.NotNil(t, ev, o.logs.msgs())
		require.Equal(t, map[string]any{
			"level": "info", "msg": "check result", "check": l["check"], "method": "GET", "url": l["url"], "scenario": "default",
			"value": 1.0, "count": 1, "metric": "checks_total", "output": "sm",
		}, ev)
	})

	t.Run("run", func(t *testing.T) {
		require.Greater(t, o.duration, 0.0)

		script := o.series["probe_script_duration_seconds"]
		require.Len(t, script, 1)
		require.Empty(t, script[0].labels)
		require.Equal(t, o.duration, script[0].value)

		for name, samples := range o.series {
			for _, s := range samples {
				r, _ := strconv.ParseFloat(strconv.FormatFloat(s.value, 'f', 6, 64), 64)
				require.Equal(t, r, s.value, "%s has six decimals at most, as on k6", name)
			}
		}

		// Only the presence and the labels: TestByteCounts checks the byte counts.
		for _, name := range []string{"probe_iteration_duration_seconds", "probe_data_sent_bytes", "probe_data_received_bytes"} {
			require.Len(t, o.series[name], 1, name)
			require.Equal(t, map[string]string{"scenario": "default"}, o.series[name][0].labels, name)
		}
	})
}

// TestPhases covers the time phases of a request. The server waits before the reply
// and in the middle of the body, so processing and transfer each take about that wait.
func TestPhases(t *testing.T) {
	const wait = 50 * time.Millisecond

	srv := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(wait)

		_, _ = io.WriteString(w, "first ")
		w.(http.Flusher).Flush()
		time.Sleep(wait)

		_, _ = io.WriteString(w, "last")
	})

	o := probeCheck(t, checkOf(get(srv.URL+"/a"), get("http://127.0.0.1:1/")))
	require.False(t, o.ok)
	require.Len(t, o.series["probe_http_duration_seconds"], 14, "7 phases for each entry, a request error too")

	phase := func(entry, name string) float64 {
		s := o.with("probe_http_duration_seconds", map[string]string{"name": entry, "phase": name})
		require.Len(t, s, 1, name)

		return s[0].value
	}

	total := o.with("probe_http_total_duration_seconds", map[string]string{"name": "0"})
	require.Len(t, total, 1)
	require.InDelta(t, phase("0", "sending")+phase("0", "processing")+phase("0", "transfer"), total[0].value, 3e-6,
		"the total is the sum of three phases, up to the rounding of each value")
	require.GreaterOrEqual(t, phase("0", "processing"), wait.Seconds(), "from the end of the request to the first byte")
	require.GreaterOrEqual(t, phase("0", "transfer"), wait.Seconds()/2, "from the first byte to the end of the body")
	require.Greater(t, phase("0", "connect"), 0.0)
	require.GreaterOrEqual(t, phase("0", "blocked"), phase("0", "connect"), "blocked includes connect")
	require.Zero(t, phase("0", "resolve"))
	require.Zero(t, phase("0", "tls"), "no TLS for http")

	for _, name := range []string{"resolve", "blocked", "connect", "tls", "sending", "processing", "transfer"} {
		require.Zero(t, phase("1", name), "a refused connection has no phase %s", name)
	}
}

func plus(l map[string]string, k, v string) map[string]string {
	out := maps.Clone(l)
	out[k] = v

	return out
}
