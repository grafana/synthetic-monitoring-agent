package native

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// maxMetrics is the size limit of the metrics of a run, in the text form of series.size.
const maxMetrics = 100 << 10

// collector holds the metrics of one run, like the k6runner collector.
type collector []series

type series struct {
	prometheus.Metric
	name string
	size int
}

// Describe sends nothing, which makes the collector unchecked: one metric has different label
// sets in different entries, for example without proto after a request error.
func (collector) Describe(chan<- *prometheus.Desc) {}

func (c collector) Collect(ch chan<- prometheus.Metric) {
	for _, s := range c {
		ch <- s.Metric
	}
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)

func (c *collector) add(name string, v float64, labels prometheus.Labels) {
	// The help text is empty, as in the k6 output.
	m, err := prometheus.NewConstMetric(prometheus.NewDesc(name, "", nil, labels), prometheus.GaugeValue, round(v))
	if err != nil {
		return // a label value that is not valid UTF-8 drops the series
	}

	*c = append(*c, series{m, name, lineSize(name, v, labels)})
}

// lineSize is the size of the line that k6 writes for a series: the name, the labels in
// name order, and the value with six decimals.
func lineSize(name string, v float64, labels prometheus.Labels) int {
	pairs := make([]string, 0, len(labels))
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		pairs = append(pairs, k+`="`+labelEscaper.Replace(labels[k])+`"`)
	}

	line := name
	if len(pairs) > 0 {
		line += "{" + strings.Join(pairs, ",") + "}"
	}

	return len(line) + len(" "+strconv.FormatFloat(v, 'f', 6, 64)+"\n")
}

// cut removes entry and assertion series, the last first, until the metrics fit in maxMetrics,
// and reports whether it removed any.
func (c *collector) cut() bool {
	total := 0
	for _, s := range *c {
		total += s.size
	}

	n := len(*c)

	for i := len(*c) - 1; i >= 0 && total > maxMetrics; i-- {
		if s := (*c)[i]; strings.HasPrefix(s.name, "probe_http_") || strings.HasPrefix(s.name, "probe_check") {
			total -= s.size
			*c = slices.Delete(*c, i, i+1)
		}
	}

	return len(*c) < n
}

// round gives v with six decimals, as k6 does when it prints each value with %f.
func round(v float64) float64 {
	r, _ := strconv.ParseFloat(strconv.FormatFloat(v, 'f', 6, 64), 64)

	return r
}

func b2f(b bool) float64 {
	if b {
		return 1
	}

	return 0
}

// entryMetrics adds the series of an entry that sent a request.
func (r *run) entryMetrics(i int, method, url string, res response) {
	// shortcut: the url label is not cut at 2048 bytes, cut it when long URLs reach the label limit.
	l := prometheus.Labels{"method": method, "name": strconv.Itoa(i), "url": url, "status": strconv.Itoa(res.status), "scenario": scenario}
	if res.proto != "" {
		l["proto"] = res.proto
	}

	if res.tls != "" {
		l["tls_version"] = res.tls
	}

	expected := b2f(res.status >= 200 && res.status < 400)

	r.metrics.add("probe_http_requests_total", 1, l)
	r.metrics.add("probe_http_requests_failed", 1-expected, l)
	r.metrics.add("probe_http_requests_failed_total", 1-expected, l)
	r.metrics.add("probe_http_ssl", b2f(res.tls != ""), l)
	r.metrics.add("probe_http_got_expected_response", expected, l)
	r.metrics.add("probe_http_error_code", float64(res.code), l)
	r.metrics.add("probe_http_status_code", float64(res.status), l)
	r.metrics.add("probe_http_total_duration_seconds", res.phases.total().Seconds(), l)

	// A fixed order, so the metrics cut drops the same series in each run.
	for _, p := range []struct {
		name string
		d    time.Duration
	}{
		{"resolve", 0}, {"blocked", res.phases.blocked}, {"connect", res.phases.connect}, {"tls", res.phases.tls},
		{"sending", res.phases.sending}, {"processing", res.phases.processing}, {"transfer", res.phases.transfer},
	} {
		pl := maps.Clone(l)
		pl["phase"] = p.name
		r.metrics.add("probe_http_duration_seconds", p.d.Seconds(), pl)
	}

	if res.proto != "" {
		r.metrics.add("probe_http_version", res.version, l)
	}

	info := maps.Clone(l)
	if res.tls != "" {
		info["tls_version"] = strings.TrimPrefix(res.tls, "tls")
	}

	r.metrics.add("probe_http_info", 1, info)
}

type checkKey struct{ name, method, url string }

type checkCount struct{ pass, fail int }

// shortcut: assertions with the same name, method and URL share one series, as k6 checks do;
// add an entry label if each assertion must have its own series.
func (r *run) count(k checkKey, pass bool) {
	c := r.checks[k]
	if c == nil {
		c = &checkCount{}
		r.checks[k] = c
		r.order = append(r.order, k)
	}

	if pass {
		c.pass++
	} else {
		c.fail++
	}
}

// checkMetrics adds the assertion series and their "check result" events, at the end of the run.
func (r *run) checkMetrics() {
	for _, k := range r.order {
		c := r.checks[k]
		rate := float64(c.pass) / float64(c.pass+c.fail)
		l := prometheus.Labels{"check": k.name, "method": k.method, "url": k.url, "scenario": scenario}

		r.metrics.add("probe_check_success_rate", rate, l)

		for result, n := range map[string]int{"pass": c.pass, "fail": c.fail} {
			rl := maps.Clone(l)
			rl["result"] = result
			r.metrics.add("probe_checks_total", float64(n), rl)
		}

		r.log("info", "check result", "check", k.name, "count", c.pass+c.fail, "method", k.method, "metric", "checks_total",
			"output", "sm", "scenario", scenario, "url", k.url, "value", rate) // k6's field order
	}
}
