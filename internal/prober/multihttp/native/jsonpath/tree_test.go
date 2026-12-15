package jsonpath_test

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"

	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native/jsonpath"
)

// bs is a lone backslash, so that JSON escapes such as \u0001 are built at run time and stay
// escapes in this file.
const bs = `\`

func TestParseRejects(t *testing.T) {
	for _, doc := range []string{``, `  `, `[1,]`, `{"a":1,}`, `[1 2]`, `{"a"}`, `{1:2}`, `[`, `nul`, `"abc`} {
		t.Run(doc, func(t *testing.T) {
			v, err := jsonpath.Parse(strings.NewReader(doc))
			require.Error(t, err)
			require.Nil(t, v)
		})
	}

	for _, doc := range []string{`1 2`, `{}x`, `{"a":1}}`, `[] []`, `01`} {
		t.Run("data after "+doc, func(t *testing.T) {
			v, err := jsonpath.Parse(strings.NewReader(doc))
			require.EqualError(t, err, "invalid JSON: data after the top-level value")
			require.Nil(t, v)
		})
	}
}

func TestParseTrailingSpace(t *testing.T) {
	require.Equal(t, `[1]`, jsonpath.Text(parse(t, " [1] \n\t")))
}

// The body reader stops at the run deadline, so its error must come back as is.
func TestParseReaderError(t *testing.T) {
	stop := errors.New("stop")

	v, err := jsonpath.Parse(io.MultiReader(strings.NewReader(`[1,`), iotest.ErrReader(stop)))
	require.ErrorIs(t, err, stop)
	require.Nil(t, v)
}

func TestParseKeepsSourceForm(t *testing.T) {
	t.Run("number text", func(t *testing.T) {
		require.Equal(t, json.Number("12345678901234567890"), parse(t, `12345678901234567890`))
		require.Equal(t, json.Number("1.50"), parse(t, `1.50`))
	})

	t.Run("member order", func(t *testing.T) {
		o, ok := parse(t, `{"b":1,"2":2,"a":3}`).(*jsonpath.Object)
		require.True(t, ok)
		require.Equal(t, []string{"b", "2", "a"}, o.Keys)
	})

	t.Run("repeated key keeps its first position and its last value", func(t *testing.T) {
		const doc = `{"a":1,"b":2,"a":3}`

		require.Equal(t, `{"a":3,"b":2}`, jsonpath.Text(parse(t, doc)))
		require.Equal(t, `[3,2]`, query(t, `$.*`, doc))
	})
}

func TestTextNumbers(t *testing.T) {
	// Each want is what JS String(n) gives.
	for n, want := range map[string]string{
		"-1e21":                  "-1e+21",
		"1e300":                  "1e+300",
		"1.7976931348623157e308": "1.7976931348623157e+308",
		"999999999999999900000":  "999999999999999900000",
		"1e20":                   "100000000000000000000",
		"9007199254740993":       "9007199254740992",
		"0.000001":               "0.000001",
		"1.2e-6":                 "0.0000012",
		"9.999e-7":               "9.999e-7",
		"-1.5e-7":                "-1.5e-7",
		"123e-20":                "1.23e-18",
		"1e-10":                  "1e-10",
		"5e-324":                 "5e-324",
		"1E2":                    "100",
		"1.50":                   "1.5",
		"0.1":                    "0.1",
	} {
		t.Run(n, func(t *testing.T) {
			require.Equal(t, want, jsonpath.Text(json.Number(n)))
			require.Equal(t, "["+want+"]", jsonpath.Text([]any{json.Number(n)}))
		})
	}
}

func TestTextEscapes(t *testing.T) {
	for _, tc := range []struct {
		name string
		v    any
		want string
	}{
		{"newline", []any{"a\nb"}, `["a\nb"]`},
		{"tab", []any{"a\tb"}, `["a\tb"]`},
		{"carriage return", []any{"a\rb"}, `["a\rb"]`},
		{"backslash", []any{`a\b`}, `["a\\b"]`},
		{"backspace and form feed", []any{"\b\f"}, `["\b\f"]`},
		{"other control character", []any{string(rune(0x01))}, `["` + bs + `u0001"]`},
		{"last control character", []any{string(rune(0x1f))}, `["` + bs + `u001f"]`},
		{"delete is not a control character", []any{string(rune(0x7f))}, `["` + string(rune(0x7f)) + `"]`},
		{"escaped JSON stays escaped", parse(t, `["`+bs+`u0001"]`), `["` + bs + `u0001"]`},
		{"member name", parse(t, `{"a\"b":1,"c\nd":2}`), `{"a\"b":1,"c\nd":2}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, jsonpath.Text(tc.v))
		})
	}
}

// TestTextLineSeparators pins U+2028 and U+2029 as raw characters, as JSON.stringify writes them;
// encoding/json would escape them.
func TestTextLineSeparators(t *testing.T) {
	ls, ps := string(rune(0x2028)), string(rune(0x2029))
	obj := parse(t, `{"k`+ls+`":"a`+ps+`b"}`)

	require.Equal(t, `["a`+ls+`b"]`, jsonpath.Text([]any{"a" + ls + "b"}))
	require.Equal(t, `{"k`+ls+`":"a`+ps+`b"}`, jsonpath.Text(obj))
}
