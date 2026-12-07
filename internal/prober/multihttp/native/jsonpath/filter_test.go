package jsonpath_test

import (
	"context"
	"testing"

	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native/jsonpath"
)

// The cases in this file hold the matches that jsonpath 1.0.2 gives in k6 v1 and v2 for each
// path, except where a comment says that native differs.

const items = `{"items":[{"id":1,"name":"one"},{"id":2,"name":"two"},{"id":3,"name":"three"}]}`

func TestEvalFilterValueOnly(t *testing.T) {
	const (
		values  = `[0,"",null,false,[],{},1,"a",true,"0"," "]`
		members = `[{"id":0},{},{"id":null},{"id":"x"},{"id":[]}]`
	)

	runEval(t, []evalCase{
		{"element", `$[?(@)]`, values, `[[],{},1,"a",true,"0"," "]`},
		{"member", `$.items[?(@.id)].id`, items, `[1,2,3]`},
		{"member values", `$[?(@.id)]`, members, `[{"id":"x"},{"id":[]}]`},
	})
}

func TestEvalFilterLiterals(t *testing.T) {
	const (
		flags = `[{"f":true},{"f":1},{"f":"1"},{"f":"true"},{"f":false},{"f":0},{"f":null},{}]`
		nulls = `[{"i":0,"id":0},{"i":1},{"i":2,"id":null},{"i":3,"id":"null"},{"i":4,"id":false}]`
		nums  = `[{"v":8},{"v":10},{"v":16},{"v":0.5},{"v":5}]`
	)

	runEval(t, []evalCase{
		{"true", `$.items[?(true)].id`, items, `[1,2,3]`},
		{"false", `$.items[?(false)].id`, items, `[]`},
		{"null", `$.items[?(null)].id`, items, `[]`},
		{"loose true", `$[?(@.f==true)]`, flags, `[{"f":true},{"f":1},{"f":"1"}]`},
		{"strict true", `$[?(@.f===true)]`, flags, `[{"f":true}]`},
		{"loose false", `$[?(@.f==false)]`, flags, `[{"f":false},{"f":0}]`},
		{"not true", `$[?(@.f!=true)]`, flags, `[{"f":"true"},{"f":false},{"f":0},{"f":null},{}]`},
		{"== null", `$[?(@.id==null)].i`, nulls, `[1,2]`},
		{"=== null", `$[?(@.id===null)].i`, nulls, `[2]`},
		{"!= null", `$[?(@.id!=null)].i`, nulls, `[0,3,4]`},
		{"!== null", `$[?(@.id!==null)].i`, nulls, `[0,1,3,4]`},
		{"null on the left", `$[?(null==@.id)].i`, nulls, `[1,2]`},
		{"leading dot", `$[?(@.v==.5)]`, nums, `[{"v":0.5}]`},
		{"trailing dot", `$[?(@.v==5.)]`, nums, `[{"v":5}]`},
		{"undefined is not a literal", `$[?(@.v==undefined)]`, `[{"v":1},{}]`, `[]`},
		{"Infinity is not a literal", `$[?(@.a==Infinity)]`, `[{"a":"Infinity"}]`, `[]`},
		// k6 throws on 08; native gives no match.
		{"08", `$[?(@.v==08)]`, nums, `[]`},
	})
}

func TestEvalFilterTwoPaths(t *testing.T) {
	const doc = `[{"i":0,"a":1,"b":1},{"i":1,"a":1,"b":"1"},{"i":2},{"i":3,"a":1},{"i":4,"a":null},` +
		`{"i":5,"a":null,"b":null},{"i":6,"a":[1],"b":[1]},{"i":7,"a":{},"b":{}}]`

	runEval(t, []evalCase{
		{"==", `$[?(@.a==@.b)].i`, doc, `[0,1,2,4,5]`},
		{"===", `$[?(@.a===@.b)].i`, doc, `[0,2,5]`},
		{"!=", `$[?(@.a!=@.b)].i`, doc, `[3,6,7]`},
		{"!==", `$[?(@.a!==@.b)].i`, doc, `[1,3,4,6,7]`},
		{"itself", `$[?(@.a==@.a)].i`, doc, `[0,1,2,3,4,5,6,7]`},
		{"itself strict", `$[?(@.a===@.a)].i`, doc, `[0,1,2,3,4,5,6,7]`},
		{"object and its text", `$[?(@.a==@.b)].i`, `[{"i":0,"a":{"x":1},"b":"[object Object]"}]`, `[0]`},
		{"boolean and text", `$[?(@.a==@.b)].i`, `[{"i":0,"a":true,"b":"1"},{"i":1,"a":false,"b":""},{"i":2,"a":true,"b":"true"}]`, `[0,1]`},
		{"null is not zero", `$[?(@.a==@.b)].i`, `[{"i":0,"a":null,"b":0},{"i":1,"a":null,"b":false}]`, `[]`},
		{"member of a number is undefined", `$[?(@.a.b!=1)].i`, `[{"i":0,"a":5}]`, `[0]`},
	})
}

// TestEvalFilterUnlisted holds forms outside the dialect, which give no match. k6 runs most of
// them, and throws on the ones the comments name.
func TestEvalFilterUnlisted(t *testing.T) {
	runEval(t, []evalCase{
		{"conditional", `$.items[?(@.id==1?true:false)]`, items, `[]`},
		{"bitwise and", `$.items[?(@.id&1)]`, items, `[]`},
		{"bitwise or", `$.items[?(@.id|0)]`, items, `[]`},
		{"bitwise xor", `$.items[?(@.id^1)]`, items, `[]`},
		{"bitwise not", `$.items[?(~@.id)]`, items, `[]`},
		{"shift", `$.items[?(@.id<<1==4)]`, items, `[]`},
		{"string index", `$.items[?(@.name[0]=='t')]`, items, `[]`},
		{"semicolon", `$.items[?(@.id==1;true)]`, items, `[]`},
		{"power, k6 throws", `$.items[?(@.id**2==4)]`, items, `[]`},
		{"match value", `$[?(@.n.match(/x/)==null)]`, `[{"n":"x"},{"n":"y"}]`, `[]`},
		{"member of a literal", `$[?('abc'.length==3)]`, `[{"i":0}]`, `[]`},
		{"member of a group", `$[?((@.a).b==1)]`, `[{"a":{"b":1}}]`, `[]`},
		{"decrement", `$[?(--@.a==1)]`, `[{"a":2}]`, `[]`},
		{"minus minus, k6 throws", `$[?(@.a--1==3)]`, `[{"a":2}]`, `[]`},
		{"empty pattern, k6 throws", `$[?(@.a.match(//))]`, `[{"a":"x"}]`, `[]`},
	})
}

// FuzzFilter checks that no filter text panics, at compile or on a document with every kind of
// value.
func FuzzFilter(f *testing.F) {
	for _, s := range []string{
		`@.id>1 && @.id<3`, `!(@.a||@.b)==2`, `@.n.match(/b/gy)`, `/^.$/u.test(@.n)`, `-@.a+'x'%2`,
		`((@.a))`, `@.a.b.c===null`, `010+0x1f-.5e3`, `'\101\x41'=="A"`, `@.a / /x/.test(@)`,
	} {
		f.Add(s)
	}

	root := parse(f, `[{"a":1,"b":"x","n":"ba","c":[1,{}],"d":null,"e":true},null,"s",2,[[]]]`)

	f.Fuzz(func(t *testing.T, s string) {
		p, err := jsonpath.Compile(`$[?(` + s + `)]`)
		if err != nil {
			return
		}

		_, _ = p.Eval(context.Background(), root)
	})
}
