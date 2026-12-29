package native

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native/jsonpath"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native/regex"
	sm "github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

// k6Case is one expression in one role, with the response it is evaluated on. The role is
// "var/<variable type>", "JSON_PATH_ASSERTION", "JSON_PATH_VALUE/<condition>" or
// "REGEX_ASSERTION/<subject>", with the names of checks.proto.
type k6Case struct {
	ID         string      `json:"id"`
	ExprID     string      `json:"expr_id"`
	Kind       string      `json:"kind"`
	Role       string      `json:"role"`
	Expression string      `json:"expression"`
	Attribute  string      `json:"attribute"`
	Body       string      `json:"body"`
	Headers    [][2]string `json:"headers"`
	Status     int         `json:"status"`
	Value      string      `json:"value"`
}

// TestK6Corpus runs each case of testdata/k6corpus/cases.jsonl, one expression in one role with
// a made-up response, and compares every field of its outcome but the error text with want. The
// expressions cover the forms that checks use, with generic or random names. want is what k6
// gives, except in the cases that also hold k6's outcome and the reason native differs.
func TestK6Corpus(t *testing.T) {
	f, err := os.Open(filepath.Join("testdata", "k6corpus", "cases.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	n := 0

	for dec := json.NewDecoder(f); dec.More(); n++ {
		var c struct {
			k6Case
			Want map[string]any `json:"want"`
		}

		if err := dec.Decode(&c); err != nil {
			t.Fatal(err)
		}

		got, err := evalK6Case(c.k6Case)
		if err != nil {
			t.Errorf("case %s: %v", c.ID, err)
			continue
		}

		delete(got, "error")

		if canon(got) != canon(c.Want) {
			t.Errorf("case %s %s %s: got %s, want %s", c.ID, c.Kind, c.Role, canon(got), canon(c.Want))
		}
	}

	if n == 0 {
		t.Fatal("cases.jsonl has no cases")
	}
}

// evalK6Case runs a case through the production validation, compile and evaluation, and gives
// the outcome fields that cases.jsonl records for the role.
//
//nolint:gocyclo // one branch per role
func evalK6Case(c k6Case) (map[string]any, error) {
	typ, sub, _ := strings.Cut(c.Role, "/")

	var (
		a    *sm.MultiHttpEntryAssertion
		v    *sm.MultiHttpEntryVariable
		kind string
	)

	if typ == "var" {
		t := sm.MultiHttpEntryVariableType_value[sub]
		v = &sm.MultiHttpEntryVariable{Type: sm.MultiHttpEntryVariableType(t), Name: "v", Expression: c.Expression, Attribute: c.Attribute}
		kind = map[string]string{"JSON_PATH": "jsonpath", "REGEX": "regex", "CSS_SELECTOR": "css"}[sub]
	} else {
		t, ok := sm.MultiHttpEntryAssertionType_value[typ]
		a = &sm.MultiHttpEntryAssertion{Type: sm.MultiHttpEntryAssertionType(t), Expression: c.Expression}
		subject, okSubject := sm.MultiHttpEntryAssertionSubjectVariant_value[sub]
		cond, okCond := sm.MultiHttpEntryAssertionConditionVariant_value[sub]

		switch {
		case !ok:
		case a.Type == sm.MultiHttpEntryAssertionType_REGEX_ASSERTION && okSubject:
			a.Subject, kind = sm.MultiHttpEntryAssertionSubjectVariant(subject), "regex"
		case a.Type == sm.MultiHttpEntryAssertionType_JSON_PATH_VALUE && okCond && sub != "TYPE_OF":
			a.Condition, a.Value, kind = sm.MultiHttpEntryAssertionConditionVariant(cond), c.Value, "jsonpath"
		case a.Type == sm.MultiHttpEntryAssertionType_JSON_PATH_ASSERTION && sub == "":
			kind = "jsonpath"
		}
	}

	if kind == "" || kind != c.Kind {
		return nil, fmt.Errorf("role %q does not fit kind %q", c.Role, c.Kind)
	}

	var (
		x   expr
		err error
	)

	if v != nil {
		if err = v.Validate(); err == nil {
			x, err = compileVariable(v)
		}
	} else if err = a.Validate(); err == nil {
		x, err = compileAssertion(a)
	}

	if err != nil {
		return map[string]any{"valid": false, "error": err.Error()}, nil
	}

	// Bounds a hostile regex; the error then shows up in the outcome.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	header := http.Header{}
	for _, h := range c.Headers {
		header.Add(h[0], h[1])
	}

	res := &response{status: c.Status, header: header, body: c.Body}
	doc := sync.OnceValues(func() (any, error) { return jsonpath.Parse(strings.NewReader(c.Body)) })
	r := &run{vars: map[string]string{}}
	out := map[string]any{"valid": true}

	if kind == "jsonpath" {
		root, err := doc()

		var matches []any
		if err == nil {
			matches, err = x.path.Eval(ctx, root)
		}

		if err != nil {
			out["threw"], out["error"] = true, err.Error()
			return out, nil
		}

		out["threw"], out["matches"] = false, json.RawMessage(jsonpath.Text(append([]any{}, matches...)))
	}

	if a != nil {
		pass, err := r.assert(ctx, a, x, res, doc)
		out[map[sm.MultiHttpEntryAssertionType]string{
			sm.MultiHttpEntryAssertionType_REGEX_ASSERTION:     "match",
			sm.MultiHttpEntryAssertionType_JSON_PATH_ASSERTION: "exists",
			sm.MultiHttpEntryAssertionType_JSON_PATH_VALUE:     "pass",
		}[a.Type]] = pass

		if err != nil {
			out["error"] = err.Error()
		}

		return out, nil
	}

	val, found, err := r.extract(ctx, v, x, c.Body, doc)
	if err != nil {
		out["error"] = err.Error()
	}

	var value any
	if found {
		value = val
	}

	out["found"] = found

	switch kind {
	case "jsonpath":
		out["text"] = value
	case "regex":
		out["value"], out["m0"], out["m1"] = value, nil, nil

		if m, _ := regex.Find(ctx, x.re, c.Body); m != nil {
			out["m0"] = m.String()
			if g := m.GroupByNumber(1); g != nil && len(g.Captures) > 0 {
				out["m1"] = g.String()
			}
		}
	default:
		out["value"] = value
	}

	return out, nil
}

// canon is the JSON text of v with object keys sorted, so key order never makes a diff and the
// order of matches always does.
func canon(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "<" + err.Error() + ">"
	}

	var x any
	if err := json.Unmarshal(b, &x); err != nil {
		return "<" + err.Error() + ">"
	}

	if b, err = json.Marshal(x); err != nil {
		return "<" + err.Error() + ">"
	}

	return string(b)
}
