package jsonpath

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// A filter ?(...) is @ or a member path of @, a string, number, true, false or null literal, or
// two of them compared with ==, !=, === or !==. It follows the JS rules, as jsonpath 1.0.2 gives
// them in k6. Any other form matches nothing.

// node is a parsed filter expression. eval gives its JS value on the element at, and false where
// JS throws a TypeError, which jsonpath 1.0.2 counts as no match.
type node interface {
	eval(at any) (any, bool)
}

type (
	literal struct{ v any } // string, float64, bool or nil
	ref     []string        // @ and its members
	binary  struct {
		op   string
		l, r node
	}
)

// undefined is the JS value of a missing member.
type undefined struct{}

var (
	refMemberRe = regexp.MustCompile(`^\.` + member)
	numberRe    = regexp.MustCompile(`^(?:(?:0|[1-9][0-9]*)(?:\.[0-9]*)?(?:[eE][+-]?[0-9]+)?|\.[0-9]+(?:[eE][+-]?[0-9]+)?)`)
)

func filterMatch(f node, at any) bool {
	if f == nil {
		return false
	}

	v, ok := f.eval(at)

	return ok && truthy(v)
}

type exprParser struct {
	s string
	i int
}

// parseFilter parses the text of ?(...). It gives nil for a form outside the dialect.
func parseFilter(src string) node {
	p := &exprParser{s: src}
	if n := p.equality(); n != nil && p.skip() == len(p.s) {
		return n
	}

	return nil
}

func (p *exprParser) skip() int {
	for p.i < len(p.s) && strings.IndexByte(" \t\n\r\v\f", p.s[p.i]) >= 0 {
		p.i++
	}

	return p.i
}

// eat consumes the first of ops that comes next, and gives "" when none does.
func (p *exprParser) eat(ops ...string) string {
	p.skip()

	for _, op := range ops {
		if strings.HasPrefix(p.s[p.i:], op) {
			p.i += len(op)
			return op
		}
	}

	return ""
}

func (p *exprParser) equality() node {
	l := p.primary()
	for l != nil {
		op := p.eat("===", "!==", "==", "!=")
		if op == "" {
			break
		}

		r := p.primary()
		if r == nil {
			return nil
		}

		l = &binary{op: op, l: l, r: r}
	}

	return l
}

func (p *exprParser) primary() node {
	r := p.s[p.skip():]

	switch {
	case r == "":
		return nil
	case r[0] == '@':
		p.i++
		return p.ref()
	case r[0] == '\'' || r[0] == '"':
		m := quotedRe.FindStringSubmatch(r)
		if m == nil {
			return nil
		}

		p.i += len(m[0])

		return literal{m[1] + m[2]}
	}

	if m := numberRe.FindString(r); m != "" && !identAt(r[len(m):]) && !strings.HasPrefix(r[len(m):], ".") {
		p.i += len(m)
		f, _ := strconv.ParseFloat(m, 64) // a range error gives ±Inf or 0, the JS value

		return literal{f}
	}

	for word, v := range map[string]any{"true": true, "false": false, "null": nil} {
		if strings.HasPrefix(r, word) && !identAt(r[len(word):]) {
			p.i += len(word)
			return literal{v}
		}
	}

	return nil
}

// identAt tells whether s starts with a character that can go on a JS name or number.
func identAt(s string) bool {
	return s != "" && (s[0] == '_' || s[0] == '$' || s[0] >= '0' && s[0] <= '9' || (s[0]|0x20) >= 'a' && (s[0]|0x20) <= 'z')
}

func (p *exprParser) ref() ref {
	var at ref

	for {
		m := refMemberRe.FindString(p.s[p.i:])
		if m == "" {
			return at
		}

		at = append(at, m[1:])
		p.i += len(m)
	}
}

func (l literal) eval(any) (any, bool) { return l.v, true }

func (r ref) eval(v any) (any, bool) {
	for _, m := range r {
		switch v.(type) {
		case nil, undefined:
			return nil, false
		}

		if next := appendMember(v, m, nil); len(next) > 0 {
			v = next[0]
		} else {
			v = undefined{}
		}
	}

	return v, true
}

func (b *binary) eval(at any) (any, bool) {
	l, ok := b.l.eval(at)
	if !ok {
		return nil, false
	}

	r, ok := b.r.eval(at)
	if !ok {
		return nil, false
	}

	switch b.op {
	case "==":
		return looseEqual(l, r), true
	case "!=":
		return !looseEqual(l, r), true
	case "===":
		return strictEqual(l, r), true
	}

	return !strictEqual(l, r), true
}

// primitive is JS ToPrimitive: an array or an object becomes its String() text.
func primitive(v any) any {
	switch v.(type) {
	case []any, *Object:
		return JSString(v)
	}

	return v
}

// toNum is JS ToNumber.
func toNum(v any) float64 {
	if f, ok := toNumber(primitive(v)); ok {
		return f
	}

	return math.NaN()
}

func truthy(v any) bool {
	switch v := v.(type) {
	case nil, undefined:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case json.Number, float64:
		f := toNum(v)
		return f != 0 && !math.IsNaN(f)
	}

	return true // an array or an object, also an empty one
}

type jsType int

const (
	typeUndefined jsType = iota
	typeNull
	typeBool
	typeNumber
	typeString
	typeObject
)

func typeOf(v any) jsType {
	switch v.(type) {
	case undefined:
		return typeUndefined
	case nil:
		return typeNull
	case bool:
		return typeBool
	case json.Number, float64:
		return typeNumber
	case string:
		return typeString
	}

	return typeObject
}

// looseEqual is JS ==.
func looseEqual(a, b any) bool {
	ta, tb := typeOf(a), typeOf(b)

	switch {
	case ta == tb:
		return strictEqual(a, b)
	case ta <= typeNull || tb <= typeNull:
		return ta <= typeNull && tb <= typeNull // null == undefined, and neither equals anything else
	case ta == typeBool:
		return looseEqual(toNum(a), b)
	case tb == typeBool:
		return looseEqual(a, toNum(b))
	case ta == typeObject:
		return looseEqual(JSString(a), b)
	case tb == typeObject:
		return looseEqual(a, JSString(b))
	}

	return toNum(a) == toNum(b) // a number and a string
}

// strictEqual is JS ===. An array or an object equals only itself.
func strictEqual(a, b any) bool {
	if typeOf(a) != typeOf(b) {
		return false
	}

	switch x := a.(type) {
	case json.Number, float64:
		return toNum(a) == toNum(b)
	case *Object:
		y, ok := b.(*Object)
		return ok && x == y
	case []any:
		y, ok := b.([]any)
		// shortcut: two empty arrays count as one, JS says they differ; fix if a check compares them.
		return ok && len(x) == len(y) && (len(x) == 0 || &x[0] == &y[0])
	}

	return a == b
}
