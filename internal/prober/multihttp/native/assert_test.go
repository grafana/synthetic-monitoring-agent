package native_test

import (
	"cmp"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native/jsonpath"
	sm "github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

// TestAssertions evaluates one assertion per case on a fixed response, after an entry that sets
// the variable v to "world". It checks the result and the assertion name in the check label.
func TestAssertions(t *testing.T) {
	const body = `{"s":"Hello world","a":[1,"x",null,false],"ref":"${secrets.k}"}`

	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/vars" {
			_, _ = io.WriteString(w, `{"v":"world","w":"x,"}`)
			return
		}

		w.Header().Add("X-Dup", "one")
		w.Header().Add("X-Dup", "two")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	})

	type (
		typ  = sm.MultiHttpEntryAssertionType
		subj = sm.MultiHttpEntryAssertionSubjectVariant
		cond = sm.MultiHttpEntryAssertionConditionVariant
	)

	const (
		text    = sm.MultiHttpEntryAssertionType_TEXT
		value   = sm.MultiHttpEntryAssertionType_JSON_PATH_VALUE
		exists  = sm.MultiHttpEntryAssertionType_JSON_PATH_ASSERTION
		regex   = sm.MultiHttpEntryAssertionType_REGEX_ASSERTION
		dflt    = sm.MultiHttpEntryAssertionSubjectVariant_DEFAULT_SUBJECT
		bodyS   = sm.MultiHttpEntryAssertionSubjectVariant_RESPONSE_BODY
		headers = sm.MultiHttpEntryAssertionSubjectVariant_RESPONSE_HEADERS
		status  = sm.MultiHttpEntryAssertionSubjectVariant_HTTP_STATUS_CODE
		dcond   = sm.MultiHttpEntryAssertionConditionVariant_DEFAULT_CONDITION
		has     = sm.MultiHttpEntryAssertionConditionVariant_CONTAINS
		hasNot  = sm.MultiHttpEntryAssertionConditionVariant_NOT_CONTAINS
		eq      = sm.MultiHttpEntryAssertionConditionVariant_EQUALS
		starts  = sm.MultiHttpEntryAssertionConditionVariant_STARTS_WITH
		ends    = sm.MultiHttpEntryAssertionConditionVariant_ENDS_WITH
	)

	for _, tc := range []struct {
		typ               typ
		subject           subj
		condition         cond
		expression, value string
		pass              bool
		name              string
	}{
		{text, dflt, dcond, "", "Hello", true, `body contains "Hello"`},
		{text, dflt, has, "", "hello", false, `body contains "hello"`},
		{text, bodyS, has, "", "world", true, `body contains "world"`},
		{text, dflt, hasNot, "", "absent", true, `body does not contain "absent"`},
		{text, dflt, hasNot, "", "Hello", false, `body does not contain "Hello"`},
		{text, dflt, eq, "", body, true, `body equals "` + body + `"`},
		{text, dflt, eq, "", body[1:], false, `body equals "` + body[1:] + `"`},
		{text, dflt, starts, "", `{"s"`, true, `body starts with "{"s""`},
		{text, dflt, ends, "", `"}`, true, `body ends with ""}"`},
		{text, dflt, ends, "", "} ", false, `body ends with "} "`},
		{text, dflt, starts, "", "world", false, `body starts with "world"`},
		{text, dflt, ends, "", "Hello", false, `body ends with "Hello"`},
		{text, dflt, has, "", "${v}", true, `body contains "${v}"`},
		{text, dflt, has, "", "${secrets.k}", true, `body contains "${secrets.k}"`},

		{text, status, eq, "", "200", true, `status code equals "200"`},
		{text, status, eq, "", "20", false, `status code equals "20"`},
		{text, status, has, "", "20", true, `status code contains "20"`},
		{text, status, starts, "", "2", true, `status code starts with "2"`},
		{text, status, ends, "", "00", true, `status code ends with "00"`},
		{text, status, hasNot, "", "4", true, `status code does not contain "4"`},

		// Without a header name, the subject is each header line: the lowercase name, ": ", and
		// the values joined with ", ".
		{text, headers, has, "", "x-dup: one, two", true, `header contains "x-dup: one, two"`},
		{text, headers, eq, "", "x-dup: one, two", true, `header equals "x-dup: one, two"`},
		{text, headers, eq, "", "X-Dup: one, two", false, `header equals "X-Dup: one, two"`},
		{text, headers, starts, "", "content-type: app", true, `header starts with "content-type: app"`},
		{text, headers, hasNot, "", "three", true, `header does not contain "three"`},
		{text, headers, hasNot, "", "one", false, `header does not contain "one"`},
		{text, headers, eq, "X-DUP", "one, two", true, `header equals "one, two"`},
		{text, headers, eq, "x-dup", "One, two", false, `header equals "One, two"`},
		{text, headers, hasNot, "x-missing", "x", false, `header does not contain "x"`},

		{regex, dflt, dcond, `"s":"Hello`, "", true, `body matches /"s":"Hello/`},
		{regex, bodyS, dcond, `^Hello`, "", false, `body matches /^Hello/`},
		{regex, headers, dcond, `^x-dup: one, two$`, "", true, `headers matches /^x-dup: one, two$/`},
		{regex, status, dcond, `^2\d\d$`, "", true, `status matches /^2\d\d$/`},

		{value, dflt, eq, "$.s", "Hello world", true, `$.s equals "Hello world"`},
		{value, dflt, ends, "$.s", "${v}", true, `$.s ends with "${v}"`},
		{value, dflt, eq, "$.a[*]", "x", true, `$.a[*] equals "x"`},
		{value, dflt, hasNot, "$.a[*]", "y", true, `$.a[*] does not contain "y"`},
		{value, dflt, hasNot, "$.a[*]", "x", false, `$.a[*] does not contain "x"`},
		// An array match, as k6 checks it: a literal value must be an element, and a value with a
		// variable is searched in the elements joined with ",".
		{value, dflt, has, "$.a", "x", true, `$.a contains "x"`},
		{value, dflt, has, "$.a", "1", false, `$.a contains "1"`},
		{value, dflt, dcond, "$.a", "1", false, `$.a contains "1"`},
		{value, dflt, has, "$.a", "x,", false, `$.a contains "x,"`},
		{value, dflt, hasNot, "$.a", "1", true, `$.a does not contain "1"`},
		{value, dflt, hasNot, "$.a", "x", false, `$.a does not contain "x"`},
		{value, dflt, has, "$.a", "${w}", true, `$.a contains "${w}"`},
		{value, dflt, hasNot, "$.a", "${w}", false, `$.a does not contain "${w}"`},
		{value, dflt, hasNot, "$.missing", "y", false, `$.missing does not contain "y"`},

		{exists, dflt, dcond, "$.a[2]", "", true, `$.a[2] exists`},
		{exists, dflt, dcond, "$.missing", "", false, `$.missing exists`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := checkOf(
				&sm.MultiHttpEntry{
					Request:   &sm.MultiHttpEntryRequest{Url: srv.URL + "/vars"},
					Variables: []*sm.MultiHttpEntryVariable{{Name: "v", Expression: "$.v"}, {Name: "w", Expression: "$.w"}},
				},
				get(srv.URL+"/a", &sm.MultiHttpEntryAssertion{
					Type: tc.typ, Subject: tc.subject, Condition: tc.condition, Expression: tc.expression, Value: tc.value,
				}),
			)

			o := probeCheck(t, check)
			require.Equal(t, tc.pass, o.ok, o.logs.msgs())

			l := map[string]string{"check": tc.name, "method": "GET", "url": srv.URL + "/a", "scenario": "default"}
			require.Equal(t, []sample{{l, b2f(tc.pass)}}, o.with("probe_check_success_rate", nil))

			failed := o.logs.event("Assertion failed: " + tc.name)
			if tc.pass {
				require.Nil(t, failed)
			} else {
				require.NotNil(t, failed, o.logs.msgs())
				require.Equal(t, "console", failed["source"])
				require.Equal(t, 1, failed["entry"])
			}
		})
	}
}

// TestAssertionErrors covers assertions that cannot be evaluated: they fail, count as a fail and
// give the cause in the event.
func TestAssertionErrors(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/many" {
			_, _ = io.WriteString(w, manyMatches)
			return
		}

		_, _ = io.WriteString(w, "not json")
	})

	for name, tc := range map[string]struct {
		path      string
		assertion *sm.MultiHttpEntryAssertion
		check     string
		err       string
		event     string
	}{
		"path over the match cap": {
			path:      "/many",
			assertion: &sm.MultiHttpEntryAssertion{Type: sm.MultiHttpEntryAssertionType_JSON_PATH_VALUE, Expression: "$[*]", Value: "1"},
			check:     `$[*] contains "1"`,
			err:       "more than 100000 matches",
		},
		"body is not JSON": {
			assertion: &sm.MultiHttpEntryAssertion{Type: sm.MultiHttpEntryAssertionType_JSON_PATH_ASSERTION, Expression: "$.a"},
			check:     "$.a exists",
			err:       "the body is not valid JSON",
		},
		"variable without a value": {
			assertion: &sm.MultiHttpEntryAssertion{Value: "${nope}"},
			check:     `body contains "${nope}"`,
			err:       "variable is not defined: nope",
			event:     "Variable is not defined: nope",
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := cmp.Or(tc.path, "/a")

			o := probeCheck(t, checkOf(get(srv.URL+path, tc.assertion)))
			require.False(t, o.ok)

			failed := o.logs.event("Assertion failed: " + tc.check)
			require.NotNil(t, failed, o.logs.msgs())
			require.Contains(t, failed["error"], tc.err)

			if tc.event != "" {
				ev := o.logs.event(tc.event)
				require.NotNil(t, ev, o.logs.msgs())
				require.Equal(t, 0, ev["entry"])
				require.Equal(t, "console", ev["source"])
			}

			require.Equal(t, []sample{{map[string]string{"check": tc.check, "method": "GET", "url": srv.URL + path, "scenario": "default", "result": "fail"}, 1}},
				o.with("probe_checks_total", map[string]string{"result": "fail"}))
		})
	}
}

// TestHeaderWarnings covers the warning event of a failed header assertion with a header name.
func TestHeaderWarnings(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Add("X-Dup", "one")
		w.Header().Add("X-Dup", "two")
	})

	for name, want := range map[string]string{"X-Missing": "'X-Missing' not present in response", "x-dup": "'x-dup' has the value 'one, two'"} {
		t.Run(name, func(t *testing.T) {
			a := &sm.MultiHttpEntryAssertion{
				Subject: sm.MultiHttpEntryAssertionSubjectVariant_RESPONSE_HEADERS, Condition: sm.MultiHttpEntryAssertionConditionVariant_EQUALS,
				Expression: name, Value: "three",
			}

			o := probeCheck(t, checkOf(get(srv.URL, a)))
			require.False(t, o.ok)
			require.Equal(t, map[string]any{"level": "warning", "msg": want, "source": "console"}, o.logs.event(want), o.logs.msgs())
		})
	}
}

// TestFirstFailedAssertion covers an entry whose first assertion fails: the later assertions of
// the entry are not evaluated, so they have no series and no event.
func TestFirstFailedAssertion(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	})

	o := probeCheck(t, checkOf(get(srv.URL+"/a", &sm.MultiHttpEntryAssertion{Value: "absent"}, &sm.MultiHttpEntryAssertion{Value: "ok"})))
	require.False(t, o.ok)

	var checks, failed []string

	for _, s := range o.series["probe_check_success_rate"] {
		checks = append(checks, s.labels["check"])
	}

	for _, m := range o.logs.msgs() {
		if strings.HasPrefix(m, "Assertion failed: ") {
			failed = append(failed, m)
		}
	}

	require.Equal(t, []string{`body contains "absent"`}, checks)
	require.Len(t, o.series["probe_checks_total"], 2, "the pass and fail series of the first assertion")
	require.Equal(t, []string{`Assertion failed: body contains "absent"`}, failed)
}

// TestBodyNotUTF8 pins one U+FFFD per invalid body byte, also inside a run of invalid bytes or a
// cut sequence, which is what k6 gives.
func TestBodyNotUTF8(t *testing.T) {
	bodies := map[string]string{"/one": "a\xffb", "/run": "a\xff\xfeb", "/cut": "a\xe2\x82b"}
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, bodies[r.URL.Path])
	})

	fffd := string(rune(0xFFFD))

	for path, want := range map[string]string{"/one": "a" + fffd + "b", "/run": "a" + fffd + fffd + "b", "/cut": "a" + fffd + fffd + "b"} {
		t.Run(path, func(t *testing.T) {
			o := probeCheck(t, checkOf(get(srv.URL+path, &sm.MultiHttpEntryAssertion{Condition: sm.MultiHttpEntryAssertionConditionVariant_EQUALS, Value: want})))
			require.True(t, o.ok, o.logs.msgs())
		})
	}
}

// manyMatches is a JSON array with one element more than a path may match.
var manyMatches = "[0" + strings.Repeat(",0", jsonpath.MaxMatches) + "]"

func b2f(b bool) float64 {
	if b {
		return 1
	}

	return 0
}
