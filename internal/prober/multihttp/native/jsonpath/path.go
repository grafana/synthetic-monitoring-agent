package jsonpath

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Path is a compiled JSON path.
type Path []step

type step struct {
	desc bool // ".." recursive descent
	sel  sel
}

type selKind int

const (
	selName selKind = iota
	selIndex
	selWild
	selFilter
)

type sel struct {
	kind selKind
	name string
	n    int  // index
	f    node // nil: a filter form that the dialect does not list, which matches nothing
}

const member = `[A-Za-z_][A-Za-z0-9_$]*`

var (
	identRe  = regexp.MustCompile(`^(?:` + member + `|[0-9]+)`)
	intRe    = regexp.MustCompile(`^-?[0-9]+`)
	quotedRe = regexp.MustCompile(`^(?:'((?:[^'\\]|\\.)*)'|"((?:[^"\\]|\\.)*)")`)
)

// Compile parses a path. It rejects an empty path, the JSON pointer form and other text that is
// not valid in the dialect.
func Compile(src string) (Path, error) {
	if src == "" {
		return nil, errors.New("empty JSON path")
	}

	// "$." + ".a" would be the recursive descent "$..a"; jsonpath 1.0.2 rejects ".a" too.
	if src[0] == '.' {
		return nil, fmt.Errorf("invalid JSON path %q: a path without $ must start with a member name", src)
	}

	s := src
	if s[0] != '$' {
		s = "$." + s
	}

	p := &parser{s: s, i: 1}

	var path Path

	for p.i < len(s) {
		st, err := p.step()
		if err != nil {
			return nil, fmt.Errorf("invalid JSON path %q: %w", src, err)
		}

		path = append(path, st)
	}

	return path, nil
}

type parser struct {
	s string
	i int
}

func (p *parser) rest() string { return p.s[p.i:] }

func (p *parser) step() (step, error) {
	desc := strings.HasPrefix(p.rest(), "..")
	switch {
	case desc || strings.HasPrefix(p.rest(), "."):
		p.i++
		if desc {
			p.i++
		}

		if desc && strings.HasPrefix(p.rest(), "[") {
			s, err := p.bracket()
			return step{desc, s}, err
		}

		if strings.HasPrefix(p.rest(), "*") {
			p.i++
			return step{desc, sel{kind: selWild}}, nil
		}

		m := identRe.FindString(p.rest())
		if m == "" {
			return step{}, fmt.Errorf("member name expected at %d", p.i)
		}

		p.i += len(m)

		return step{desc, sel{kind: selName, name: m}}, nil
	case strings.HasPrefix(p.rest(), "["):
		s, err := p.bracket()
		return step{false, s}, err
	}

	return step{}, fmt.Errorf("unexpected %q at %d", p.s[p.i], p.i)
}

func (p *parser) bracket() (sel, error) {
	p.i++
	p.i += len(p.rest()) - len(strings.TrimLeft(p.rest(), " "))

	s, err := p.sel()
	if err != nil {
		return sel{}, err
	}

	p.i += len(p.rest()) - len(strings.TrimLeft(p.rest(), " "))
	if !strings.HasPrefix(p.rest(), "]") {
		return sel{}, fmt.Errorf("']' expected at %d", p.i)
	}

	p.i++

	return s, nil
}

func (p *parser) sel() (sel, error) {
	r := p.rest()
	if strings.HasPrefix(r, "*") {
		p.i++
		return sel{kind: selWild}, nil
	}

	if strings.HasPrefix(r, "?(") {
		body, err := p.balanced()
		if err != nil {
			return sel{}, err
		}

		return sel{kind: selFilter, f: parseFilter(body)}, nil
	}

	if m := intRe.FindString(r); m != "" {
		p.i += len(m)
		n, err := strconv.Atoi(m)

		return sel{kind: selIndex, n: n}, err
	}

	if m := quotedRe.FindStringSubmatch(r); m != nil {
		p.i += len(m[0])
		return sel{kind: selName, name: m[1] + m[2]}, nil // as in jsonpath 1.0.2, escapes stay in the name
	}

	return sel{}, fmt.Errorf("invalid selector at %d", p.i)
}

// balanced returns the text of a "?(...)" filter, skipping quoted strings.
func (p *parser) balanced() (string, error) {
	start, depth := p.i+2, 1
	for i := start; i < len(p.s); i++ {
		switch c := p.s[i]; c {
		case '\\':
			i++
		case '\'', '"':
			for i++; i < len(p.s) && p.s[i] != c; i++ {
				if p.s[i] == '\\' {
					i++
				}
			}
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				p.i = i + 1
				return p.s[start:i], nil
			}
		}
	}

	return "", errors.New("unterminated filter")
}

// MaxMatches caps the matches of one step: `$..*..*..*` on a 600-byte body gives 4.4M matches
// and 406 MB, while a list of 100k items still works.
const MaxMatches = 100_000

// ErrTooManyMatches is the error of a path with more than MaxMatches matches in one step.
var ErrTooManyMatches = fmt.Errorf("JSON path has more than %d matches", MaxMatches)

// Eval returns all matches in document order. It stops at the ctx deadline and at MaxMatches.
func (path Path) Eval(ctx context.Context, root any) ([]any, error) {
	cur := []any{root}

	for _, st := range path {
		var next []any

		visit := func(n any) (err error) {
			if next, err = st.apply(ctx, n, next); err != nil {
				return err
			}

			if len(next) > MaxMatches {
				return ErrTooManyMatches
			}

			return ctx.Err()
		}
		for _, n := range cur {
			var err error
			if st.desc {
				err = walk(n, visit)
			} else {
				err = visit(n)
			}

			if err != nil {
				return nil, err
			}
		}

		cur = next
	}

	return cur, nil
}

func walk(n any, f func(any) error) error {
	if err := f(n); err != nil {
		return err
	}

	for _, c := range children(n) {
		if err := walk(c, f); err != nil {
			return err
		}
	}

	return nil
}

func children(n any) []any {
	switch n := n.(type) {
	case []any:
		return n
	case *Object:
		vals := make([]any, len(n.Keys))
		for i, k := range n.Keys {
			vals[i] = n.M[k]
		}

		return vals
	}

	return nil
}

func (st step) apply(ctx context.Context, n any, out []any) ([]any, error) {
	if _, isArr := n.([]any); isArr && st.desc && st.sel.kind == selName && st.sel.name == "length" {
		return out, nil // jsonpath 1.0.2 descent looks at keys, and an array has no length key
	}

	return st.sel.apply(ctx, n, out)
}

func (s sel) apply(ctx context.Context, n any, out []any) ([]any, error) {
	arr, isArr := n.([]any)

	switch s.kind {
	case selWild:
		return append(out, children(n)...), nil
	case selName:
		return appendMember(n, s.name, out), nil
	case selIndex:
		if isArr && s.n >= 0 && s.n < len(arr) { // a negative index gives no match, as in jsonpath 1.0.2
			return append(out, arr[s.n]), nil
		}
	case selFilter:
		for _, c := range children(n) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}

			if filterMatch(s.f, c) {
				out = append(out, c)
			}
		}
	}

	return out, nil
}

func appendMember(n any, name string, out []any) []any {
	switch n := n.(type) {
	case *Object:
		if v, ok := n.M[name]; ok {
			return append(out, v)
		}
	case []any:
		if name == "length" {
			return append(out, json.Number(strconv.Itoa(len(n))))
		}

		// Only the canonical index text names an element, as in JS: "-1", "+1" and "01" do not.
		if i, err := strconv.Atoi(name); err == nil && i >= 0 && i < len(n) && strconv.Itoa(i) == name {
			return append(out, n[i])
		}
	}

	return out
}

// JSString is JS String(v): the text that the current probe's string conversions give a value.
func JSString(v any) string {
	switch v := v.(type) {
	case nil:
		return "null"
	case undefined:
		return "undefined"
	case bool:
		return strconv.FormatBool(v)
	case float64:
		return jsFloat(v)
	case *Object:
		return "[object Object]"
	case []any:
		parts := make([]string, len(v))
		for i, e := range v {
			if e != nil { // join gives "" for null
				parts[i] = JSString(e)
			}
		}

		return strings.Join(parts, ",")
	}

	return Text(v) // a string or a number
}

func toNumber(v any) (float64, bool) {
	switch v := v.(type) {
	case float64:
		return v, true
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	case string:
		s := strings.TrimFunc(v, func(r rune) bool { return unicode.IsSpace(r) && r != 0x85 || r == 0xFEFF }) // JS white space
		if s == "" {
			return 0, true
		}

		// shortcut: ParseFloat also reads inf, nan and hex floats, which JS reads as NaN; match JS if a
		// check compares such text with a number.
		f, err := strconv.ParseFloat(s, 64) // a range error gives ±Inf or 0, the JS value

		return f, err == nil || errors.Is(err, strconv.ErrRange)
	case bool:
		if v {
			return 1, true
		}

		return 0, true
	case nil:
		return 0, true
	}

	return 0, false
}
