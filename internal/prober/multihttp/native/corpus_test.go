package native

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"testing"

	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native/jsonpath"
	sm "github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

type corpus struct {
	Regex []struct {
		ID, Pattern, Input string
		Valid              bool
		Value              *string
	}
	JSONPath []struct {
		ID, Path string
		Valid    bool
		Doc      json.RawMessage
		Matches  json.RawMessage
	} `json:"jsonpath"`
	CSS []struct {
		ID, Selector, Attr, HTML string
		Valid                    bool
		Value                    *string
	}
	Textform []struct {
		ID, Text string
		JSON     json.RawMessage
	}
	URL []struct {
		ID, Kind, Input, Output string
	}
}

func show(s *string) string {
	if s == nil {
		return "<no value>"
	}

	return fmt.Sprintf("%q", *s)
}

// variable runs a variable through the production validation, compile and extraction.
func variable(typ sm.MultiHttpEntryVariableType, expression, attr, body string) (*string, error) {
	v := &sm.MultiHttpEntryVariable{Type: typ, Name: "v", Expression: expression, Attribute: attr}
	if err := v.Validate(); err != nil {
		return nil, err
	}

	x, err := compileVariable(v)
	if err != nil {
		return nil, err
	}

	val, found, err := (&run{}).extract(context.Background(), v, x, body, nil)
	if err != nil || !found {
		return nil, err
	}

	return &val, nil
}

//nolint:gocyclo // one loop per corpus section
func TestCorpus(t *testing.T) {
	b, err := os.ReadFile("testdata/corpus.json")
	if err != nil {
		t.Fatal(err)
	}

	var c corpus
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}

	type score struct{ pass, fail int }

	scores := map[string]*score{}
	rec := func(sec, id string, ok bool, want, got string) {
		s := scores[sec]
		if s == nil {
			s = &score{}
			scores[sec] = s
		}

		if ok {
			s.pass++

			return
		}

		s.fail++

		t.Errorf("FAIL %s %s\n     want %s\n     got  %s", sec, id, want, got)
	}

	for _, r := range c.Regex {
		got, err := variable(sm.MultiHttpEntryVariableType_REGEX, r.Pattern, "", r.Input)
		if !r.Valid {
			rec("regex", r.ID, err != nil, "rejected at validation", "accepted, value "+show(got))
			continue
		}

		g := show(got)
		if err != nil {
			g = "error: " + err.Error()
		}

		rec("regex", r.ID, err == nil && reflect.DeepEqual(got, r.Value), show(r.Value), g)
	}

	for _, r := range c.JSONPath {
		v := &sm.MultiHttpEntryVariable{Name: "v", Expression: r.Path}

		var x expr

		err := v.Validate()
		if err == nil {
			x, err = compileVariable(v)
		}

		if !r.Valid {
			rec("jsonpath", r.ID, err != nil, "rejected at validation", "accepted")
			continue
		}

		var got []any

		if err == nil {
			var root any
			if root, err = jsonpath.Parse(bytes.NewReader(r.Doc)); err == nil {
				got, err = x.path.Eval(context.Background(), root)
			}
		}

		if err != nil {
			rec("jsonpath", r.ID, false, string(r.Matches), "error: "+err.Error())
			continue
		}

		// Compare after a JSON round trip, so key order and number text do not matter here.
		gb := []byte(jsonpath.Text(append([]any{}, got...)))

		var gotV, want any

		_ = json.Unmarshal(gb, &gotV)
		_ = json.Unmarshal(r.Matches, &want)
		rec("jsonpath", r.ID, reflect.DeepEqual(gotV, want), string(r.Matches), string(gb))
	}

	for _, r := range c.CSS {
		got, err := variable(sm.MultiHttpEntryVariableType_CSS_SELECTOR, r.Selector, r.Attr, r.HTML)
		if !r.Valid {
			rec("css", r.ID, err != nil, "rejected at validation", "accepted")
			continue
		}

		g := show(got)
		if err != nil {
			g = "error: " + err.Error()
		}

		rec("css", r.ID, err == nil && reflect.DeepEqual(got, r.Value), show(r.Value), g)
	}

	for _, r := range c.Textform {
		var got string

		v, err := jsonpath.Parse(bytes.NewReader(r.JSON))
		if err != nil {
			got = "parse error: " + err.Error()
		} else {
			got = jsonpath.Text(v)
		}

		rec("textform", r.ID, err == nil && got == r.Text, fmt.Sprintf("%q", r.Text), fmt.Sprintf("%q", got))
	}

	for _, r := range c.URL {
		var got string

		switch r.Kind {
		case "form":
			got = formEncode(r.Input)
		case "normalise":
			if u, err := normalizeURL(r.Input); err != nil {
				got = "error: " + err.Error()
			} else {
				got = u.String()
			}
		}

		rec("url", r.ID, got == r.Output, fmt.Sprintf("%q", r.Output), fmt.Sprintf("%q", got))
	}

	for _, sec := range []string{"css", "jsonpath", "regex", "textform", "url"} {
		s := scores[sec]
		t.Logf("SECTION %-9s pass=%d fail=%d", sec, s.pass, s.fail)
	}
}
