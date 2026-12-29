// Package jsonpath is the JSON path dialect of multihttp checks: an ordered JSON tree and its
// evaluator.
package jsonpath

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

// Object is a JSON object that keeps its members in source order, for the text form and for the
// order of matches.
type Object struct {
	Keys []string
	M    map[string]any
}

// Parse decodes a JSON body. Numbers stay json.Number and objects keep source order.
func Parse(r io.Reader) (any, error) {
	d := json.NewDecoder(r)
	d.UseNumber()

	v, err := value(d, 0)
	if err != nil {
		return nil, err
	}

	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("invalid JSON: data after the top-level value")
	}

	return v, nil
}

// maxDepth is the nesting limit of JSON.parse in k6. Token has it only with json v2, the default
// from Go 1.27, and value recurses once per level.
const maxDepth = 10000

func value(d *json.Decoder, depth int) (any, error) {
	t, err := d.Token()
	if err != nil {
		return nil, err
	}

	if (t == json.Delim('{') || t == json.Delim('[')) && depth >= maxDepth {
		return nil, errors.New("exceeded max depth")
	}

	switch t {
	case json.Delim('{'):
		o := &Object{M: map[string]any{}}

		for d.More() {
			k, err := d.Token()
			if err != nil {
				return nil, err
			}

			v, err := value(d, depth+1)
			if err != nil {
				return nil, err
			}
			// Like JSON.parse: a repeated key keeps its first position and its last value.
			if _, dup := o.M[k.(string)]; !dup {
				o.Keys = append(o.Keys, k.(string))
			}

			o.M[k.(string)] = v
		}

		_, err = d.Token()

		return o, err
	case json.Delim('['):
		a := []any{}

		for d.More() {
			v, err := value(d, depth+1)
			if err != nil {
				return nil, err
			}

			a = append(a, v)
		}

		_, err = d.Token()

		return a, err
	}

	return t, nil
}

// Text is the text form of a value: a string as is, a number as JS prints it, anything else as
// compact JSON.
func Text(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case json.Number:
		return jsNumber(v)
	}

	var b bytes.Buffer
	writeJSON(&b, v)

	return b.String()
}

func writeJSON(b *bytes.Buffer, v any) {
	switch v := v.(type) {
	case *Object:
		b.WriteByte('{')

		for i, k := range v.Keys {
			if i > 0 {
				b.WriteByte(',')
			}

			writeJSON(b, k)
			b.WriteByte(':')
			writeJSON(b, v.M[k])
		}

		b.WriteByte('}')
	case []any:
		b.WriteByte('[')

		for i, e := range v {
			if i > 0 {
				b.WriteByte(',')
			}

			writeJSON(b, e)
		}

		b.WriteByte(']')
	case string:
		writeString(b, v)
	case json.Number:
		b.WriteString(jsNumber(v))
	case bool:
		b.WriteString(strconv.FormatBool(v))
	default: // nil
		b.WriteString("null")
	}
}

// writeString quotes s as JSON.stringify does. encoding/json cannot: it always escapes U+2028
// and U+2029.
func writeString(b *bytes.Buffer, s string) {
	b.WriteByte('"')

	for _, r := range s {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r) // invalid UTF-8 is already U+FFFD here
			}
		}
	}

	b.WriteByte('"')
}

// jsNumber formats like JS String(number), which the current k6 script uses
// when it interpolates a number (1.0 -> 1, 1e21 -> 1e+21, -0 -> 0).
func jsNumber(n json.Number) string {
	f, err := n.Float64()
	if err != nil {
		return n.String() // shortcut: out-of-range numbers keep source text where JS gives Infinity; follow JS when a check needs it
	}

	return jsFloat(f)
}

// jsFloat is JS String(f).
func jsFloat(f float64) string {
	if f == 0 {
		return "0"
	}

	if a := math.Abs(f); a >= 1e21 || a < 1e-6 {
		mant, exp, _ := strings.Cut(strconv.FormatFloat(f, 'e', -1, 64), "e")
		return mant + "e" + exp[:1] + strings.TrimLeft(exp[1:], "0")
	}

	return strconv.FormatFloat(f, 'f', -1, 64)
}
