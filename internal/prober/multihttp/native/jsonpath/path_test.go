package jsonpath_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native/jsonpath"
)

type evalCase struct {
	name, path, doc, want string
}

// query returns the text form of all matches, so one comparison checks both the match order and
// the number text.
func query(t *testing.T, path, doc string) string {
	t.Helper()

	p, err := jsonpath.Compile(path)
	require.NoError(t, err)

	got, err := p.Eval(context.Background(), parse(t, doc))
	require.NoError(t, err)

	return jsonpath.Text(got)
}

func parse(t testing.TB, doc string) any {
	t.Helper()

	root, err := jsonpath.Parse(strings.NewReader(doc))
	require.NoError(t, err)

	return root
}

func runEval(t *testing.T, cases []evalCase) {
	t.Helper()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, query(t, tc.path, tc.doc), tc.path)
		})
	}
}

func TestCompileRejects(t *testing.T) {
	// Callers show these errors as is, so the exact text matters only where the package writes
	// all of it; for the rest the error must name the path.
	exact := map[string]string{
		``:    `empty JSON path`,
		`.a`:  `invalid JSON path ".a": a path without $ must start with a member name`,
		`..a`: `invalid JSON path "..a": a path without $ must start with a member name`,
	}

	for src, want := range exact {
		t.Run(src, func(t *testing.T) {
			p, err := jsonpath.Compile(src)
			require.EqualError(t, err, want)
			require.Nil(t, p)
		})
	}

	for _, tc := range []struct{ name, src, contains string }{
		{"empty bracket", `$[]`, ""},
		{"unclosed bracket", `$[0`, ""},
		{"unclosed bracket after filter", `$[?(@.a==1)`, ""},
		{"unterminated quote in filter", `$[?(@.a=='x)]`, "unterminated filter"},
		{"union", `$[0,1]`, "']' expected"},
		{"union of names", `$['a','b']`, "']' expected"},
		{"computed index", `$[(@.length-1)]`, ""},
		{"slice", `$[0:2]`, "']' expected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := jsonpath.Compile(tc.src)
			require.ErrorContains(t, err, fmt.Sprintf("invalid JSON path %q", tc.src))
			require.ErrorContains(t, err, tc.contains)
			require.Nil(t, p)
		})
	}
}

func TestEvalBrackets(t *testing.T) {
	runEval(t, []evalCase{
		{"comma inside a quoted name", `$['a,b']`, `{"a,b":1,"a":2}`, `[1]`},
		{"bracket inside a quoted name", `$['a]b']`, `{"a]b":1}`, `[1]`},
		{"underscore dot member", `$._a`, `{"_a":1}`, `[1]`},
		{"quoted index names an element", `$.arr['1']`, `{"arr":["x","y"]}`, `["y"]`},
		{"quoted -1 is not an index", `$['-1']`, `[1,2]`, `[]`},
		{"quoted +1 is not an index", `$['+1']`, `[1,2]`, `[]`},
		{"quoted 01 is not an index", `$['01']`, `[1,2]`, `[]`},
		{"quoted length of an array", `$.arr['length']`, `{"arr":["x","y"]}`, `[2]`},
		{"wildcard on an empty object", `$.*`, `{}`, `[]`},
		{"wildcard on an empty array", `$[*]`, `[]`, `[]`},
	})
}

func TestEvalDescentOrder(t *testing.T) {
	runEval(t, []evalCase{
		// The members of a value come before the members of its members.
		{"wildcard", `$..*`, `{"a":{"b":1},"c":2}`, `[{"b":1},2,1]`},
		{"index", `$..[0]`, `[[1,2],[3]]`, `[[1,2],1,3]`},
		{"quoted name", `$..['a']`, `{"a":1,"b":{"a":2}}`, `[1,2]`},
		{"wildcard bracket", `$..[*]`, `[[1],2]`, `[[1],2,1]`},
		{
			"filter",
			`$..[?(@.v==1)]`,
			`{"x":[{"v":1,"id":"x0"}],"y":{"v":1,"id":"y"}}`,
			`[{"v":1,"id":"y"},{"v":1,"id":"x0"}]`,
		},
		{"below a member", `$.a..b`, `{"a":{"b":1,"c":{"b":2}},"b":3}`, `[1,2]`},
	})
}

func TestEvalFilterLooseCompare(t *testing.T) {
	runEval(t, []evalCase{
		{"number is not equal to text", `$[?(@.v=='abc')]`, `[{"v":1}]`, `[]`},
		{"number differs from text", `$[?(@.v!='abc')]`, `[{"v":1}]`, `[{"v":1}]`},
		{"text with spaces equals a number", `$[?(@.v==2)]`, `[{"v":" 2 "}]`, `[{"v":" 2 "}]`},
		{"empty text equals zero", `$[?(@.v=="")]`, `[{"v":0},{"v":""},{"v":" "},{"v":1}]`, `[{"v":0},{"v":""}]`},
		{"two strings never convert", `$[?(@.v=='2')]`, `[{"v":"2.0"},{"v":2.0}]`, `[{"v":2}]`},
		{"text that is not a number", `$[?(@.v==0)]`, `[{"v":"abc"}]`, `[]`},
		{"exponent literal", `$[?(@.v==1e3)]`, `[{"v":1000},{"v":1}]`, `[{"v":1000}]`},
		{"spaces inside the filter", `$[?( @.v == 1 )]`, `[{"v":1},{"v":2}]`, `[{"v":1}]`},
		{"nested member", `$[?(@.a.b==1)]`, `[{"a":{"b":1}},{"a":{"b":2}}]`, `[{"a":{"b":1}}]`},
		{"length of an array member", `$[?(@.a.length==2)]`, `[{"a":[1,2]},{"a":[1]}]`, `[{"a":[1,2]}]`},
		{"quoted parenthesis", `$[?(@.n==')')]`, `[{"n":")"},{"n":"c"}]`, `[{"n":")"}]`},
		{"quoted bracket", `$[?(@.n=='a]')]`, `[{"n":"a]"},{"n":"a"}]`, `[{"n":"a]"}]`},
		{"single quote in double quotes", `$[?(@.n=="it's")]`, `[{"n":"it's"}]`, `[{"n":"it's"}]`},
		{
			"object members in source order",
			`$.o[?(@.v!=0)]`,
			`{"o":{"z":{"v":2},"a":{"v":3},"m":{"v":0}}}`,
			`[{"v":2},{"v":3}]`,
		},
		{"scalar root", `$[?(@.v==1)]`, `1`, `[]`},
	})
}

func TestEvalFilterStrictCompare(t *testing.T) {
	const doc = `[{"v":2,"k":"a"},{"v":"2","k":"b"},{"v":2.0,"k":"c"}]`

	runEval(t, []evalCase{
		{"number", `$[?(@.v===2)]`, doc, `[{"v":2,"k":"a"},{"v":2,"k":"c"}]`},
		{"not number", `$[?(@.v!==2)]`, doc, `[{"v":"2","k":"b"}]`},
		{"text", `$[?(@.v==='2')]`, doc, `[{"v":"2","k":"b"}]`},
		{"not text", `$[?(@.v!=='2')]`, doc, `[{"v":2,"k":"a"},{"v":2,"k":"c"}]`},
		{"text with spaces is not a number", `$[?(@.v===2)]`, `[{"v":" 2 "}]`, `[]`},
		{
			"other values never equal a literal",
			`$[?(@.v===1)]`,
			`[{"v":true},{"v":null},{"v":{}},{"v":[1]}]`,
			`[]`,
		},
		{
			"other values always differ from a literal",
			`$[?(@.v!==1)]`,
			`[{"v":true},{"v":null},{"v":{}},{"v":[1]}]`,
			`[{"v":true},{"v":null},{"v":{}},{"v":[1]}]`,
		},
		{"boolean is not its text", `$[?(@.v==='true')]`, `[{"v":true}]`, `[]`},
		{"text keeps case", `$[?(@.n==='One')]`, `[{"n":"one"},{"n":"One"}]`, `[{"n":"One"}]`},
	})
}

func TestEvalFilterMissingMember(t *testing.T) {
	// A missing member is undefined in JS: only the not-equal operators are true for it. Every
	// element has a scalar a, because a member of undefined throws in JS.
	const (
		doc       = `[{"a":5},1,"x"]`
		scalarDoc = `[{"a":5},{"a":"s"}]`
	)

	for _, tc := range []struct {
		op    string
		match bool
	}{
		{"==", false},
		{"===", false},
		{"!=", true},
		{"!==", true},
	} {
		t.Run(tc.op, func(t *testing.T) {
			want, wantScalar := `[]`, `[]`
			if tc.match {
				want, wantScalar = doc, scalarDoc
			}

			require.Equal(t, want, query(t, `$[?(@.zz`+tc.op+`1)]`, doc))
			require.Equal(t, wantScalar, query(t, `$[?(@.a.b`+tc.op+`1)]`, scalarDoc), "member of a scalar")
		})
	}
}

func TestEvalMaxMatches(t *testing.T) {
	half := make([]any, jsonpath.MaxMatches/2+1)

	rows := make([]any, jsonpath.MaxMatches)
	for i := range rows {
		rows[i] = []any{i}
	}

	// 150 nested arrays: each descent multiplies the matches, to about 550k without the cap.
	var nested any = []any{}
	for range 149 {
		nested = []any{nested}
	}

	for _, tc := range []struct {
		name    string
		path    string
		root    any
		wantLen int
	}{
		{"at the cap", `$[*]`, make([]any, jsonpath.MaxMatches), jsonpath.MaxMatches},
		{"over the cap", `$[*]`, make([]any, jsonpath.MaxMatches+1), -1},
		{"the cap counts the matches of all nodes in one step", `$[*][*]`, []any{half, half}, -1},
		{"the cap counts the whole descent", `$..*`, []any{make([]any, jsonpath.MaxMatches)}, -1},
		{"the cap does not add up the steps", `$[*][0]`, rows, jsonpath.MaxMatches},
		{"the cap stops descents that multiply", `$..*..*..*`, nested, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := jsonpath.Compile(tc.path)
			require.NoError(t, err)

			got, err := p.Eval(context.Background(), tc.root)
			if tc.wantLen < 0 {
				require.ErrorIs(t, err, jsonpath.ErrTooManyMatches)
				require.Nil(t, got)

				return
			}

			require.NoError(t, err)
			require.Len(t, got, tc.wantLen)
		})
	}
}

func TestEvalContext(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	expired, cancelExpired := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancelExpired()

	root := parse(t, `[{"v":"x"},{"v":"y"}]`)

	for _, path := range []string{
		`$[0]`,
		`$.missing`,
		`$..v`,
		`$[?(@.v=='x')]`,
	} {
		p, err := jsonpath.Compile(path)
		require.NoError(t, err)

		t.Run(path+" cancelled", func(t *testing.T) {
			got, err := p.Eval(cancelled, root)
			require.ErrorIs(t, err, context.Canceled)
			require.Nil(t, got)
		})

		t.Run(path+" past deadline", func(t *testing.T) {
			got, err := p.Eval(expired, root)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.Nil(t, got)
		})
	}
}

// The cases below follow what k6 gives today for the same path and document.

func TestEvalFilterStringToNumber(t *testing.T) {
	doc := `[{"v":"inf"},{"v":"Infinity"},{"v":"INFINITY"},{"v":"-Infinity"},{"v":"0x1p4"},{"v":"0x10"},{"v":"-0x10"},` +
		`{"v":"0b111"},{"v":"0o7"},{"v":"1e400"},{"v":" 12 "},{"v":"1_0"},{"v":".5e1"},{"v":"6."},{"v":"+6"},` +
		`{"v":" "},{"v":""},{"v":"\t7\n"},{"v":"NaN"},{"v":"1e-400"}]`

	runEval(t, []evalCase{
		{"text read as a number", `$[?(@.v==6)]`, doc, `[{"v":"6."},{"v":"+6"}]`},
		{"NaN is not equal to 0", `$[?(@.v==0)]`, `[{"v":"NaN"}]`, `[]`},
		{"NaN is unequal to 0", `$[?(@.v!=0)]`, `[{"v":"NaN"}]`, `[{"v":"NaN"}]`},
	})
}

func TestEvalFilterMemberOfNull(t *testing.T) {
	runEval(t, []evalCase{
		{"null element", `$[?(@.zz!=1)]`, `[null,{"a":1}]`, `[{"a":1}]`},
		{"member of missing or null", `$[?(@.a.b!=1)]`, `[{"b":1},{"a":null},{"a":5},{"a":"str"}]`, `[{"a":5},{"a":"str"}]`},
		{"equal through null", `$[?(@.a.b==1)]`, `[{"a":{"b":1}},{"a":null}]`, `[{"a":{"b":1}}]`},
	})
}

func TestEvalBracketEscapes(t *testing.T) {
	runEval(t, []evalCase{
		{"backslash n", `$['a\nb']`, `{"a\\nb":1,"anb":2,"a\nb":3}`, `[1]`},
		{"escaped single quote", `$['a\'b']`, `{"a\\'b":1,"a'b":2}`, `[1]`},
		{"escaped double quote", `$["a\"b"]`, `{"a\\\"b":1,"a\"b":2}`, `[1]`},
	})
}

func TestEvalDescentLength(t *testing.T) {
	runEval(t, []evalCase{
		{"array has no length key", `$..length`, `[[1,2]]`, `[]`},
		{"object key named length", `$..length`, `{"length":5,"a":[1]}`, `[5]`},
	})
}

func TestEvalFilterLooseTypes(t *testing.T) {
	doc := `[{"i":0,"v":true},{"i":1,"v":false},{"i":2,"v":null},{"i":3,"v":[1]},{"i":4,"v":[1,2]},{"i":5,"v":[]},{"i":6,"v":{}},{"i":7,"v":""},{"i":8,"v":"1"},{"i":9,"v":" "},{"i":10,"v":"abc"},{"i":11,"v":0},{"i":12,"v":1},{"i":13,"v":"true"},{"i":14,"v":[null]},{"i":15,"v":["a"]}]`

	runEval(t, []evalCase{
		{`$[?(@.v==1)]`, `$[?(@.v==1)].i`, doc, `[0,3,8,12]`},
		{`$[?(@.v==0)]`, `$[?(@.v==0)].i`, doc, `[1,5,7,9,11,14]`},
		{`$[?(@.v=='true')]`, `$[?(@.v=='true')].i`, doc, `[13]`},
		{`$[?(@.v=='1')]`, `$[?(@.v=='1')].i`, doc, `[0,3,8,12]`},
		{`$[?(@.v=='')]`, `$[?(@.v=='')].i`, doc, `[1,5,7,11,14]`},
		{`$[?(@.v=='abc')]`, `$[?(@.v=='abc')].i`, doc, `[10]`},
		{`$[?(@.v=='[object Object]')]`, `$[?(@.v=='[object Object]')].i`, doc, `[6]`},
		{`$[?(@.v=='a')]`, `$[?(@.v=='a')].i`, doc, `[15]`},
		{`$[?(@.v!=1)]`, `$[?(@.v!=1)].i`, doc, `[1,2,4,5,6,7,9,10,11,13,14,15]`},
		{`$[?(@.v!=0)]`, `$[?(@.v!=0)].i`, doc, `[0,2,3,4,6,8,10,12,13,15]`},
		{`$[?(@.v!='true')]`, `$[?(@.v!='true')].i`, doc, `[0,1,2,3,4,5,6,7,8,9,10,11,12,14,15]`},
		{`$[?(@.v!='1')]`, `$[?(@.v!='1')].i`, doc, `[1,2,4,5,6,7,9,10,11,13,14,15]`},
		{`$[?(@.v!='')]`, `$[?(@.v!='')].i`, doc, `[0,2,3,4,6,8,9,10,12,13,15]`},
		{`$[?(@.v!='abc')]`, `$[?(@.v!='abc')].i`, doc, `[0,1,2,3,4,5,6,7,8,9,11,12,13,14,15]`},
		{`$[?(@.v!='[object Object]')]`, `$[?(@.v!='[object Object]')].i`, doc, `[0,1,2,3,4,5,7,8,9,10,11,12,13,14,15]`},
		{`$[?(@.v!='a')]`, `$[?(@.v!='a')].i`, doc, `[0,1,2,3,4,5,6,7,8,9,10,11,12,13,14]`},
		{`$[?(@.v===1)]`, `$[?(@.v===1)].i`, doc, `[12]`},
		{`$[?(@.v===0)]`, `$[?(@.v===0)].i`, doc, `[11]`},
		{`$[?(@.v==='true')]`, `$[?(@.v==='true')].i`, doc, `[13]`},
		{`$[?(@.v==='1')]`, `$[?(@.v==='1')].i`, doc, `[8]`},
		{`$[?(@.v==='')]`, `$[?(@.v==='')].i`, doc, `[7]`},
		{`$[?(@.v==='abc')]`, `$[?(@.v==='abc')].i`, doc, `[10]`},
		{`$[?(@.v==='[object Object]')]`, `$[?(@.v==='[object Object]')].i`, doc, `[]`},
		{`$[?(@.v==='a')]`, `$[?(@.v==='a')].i`, doc, `[]`},
		{`$[?(@.v!==1)]`, `$[?(@.v!==1)].i`, doc, `[0,1,2,3,4,5,6,7,8,9,10,11,13,14,15]`},
		{`$[?(@.v!==0)]`, `$[?(@.v!==0)].i`, doc, `[0,1,2,3,4,5,6,7,8,9,10,12,13,14,15]`},
		{`$[?(@.v!=='true')]`, `$[?(@.v!=='true')].i`, doc, `[0,1,2,3,4,5,6,7,8,9,10,11,12,14,15]`},
		{`$[?(@.v!=='1')]`, `$[?(@.v!=='1')].i`, doc, `[0,1,2,3,4,5,6,7,9,10,11,12,13,14,15]`},
		{`$[?(@.v!=='')]`, `$[?(@.v!=='')].i`, doc, `[0,1,2,3,4,5,6,8,9,10,11,12,13,14,15]`},
		{`$[?(@.v!=='abc')]`, `$[?(@.v!=='abc')].i`, doc, `[0,1,2,3,4,5,6,7,8,9,11,12,13,14,15]`},
		{`$[?(@.v!=='[object Object]')]`, `$[?(@.v!=='[object Object]')].i`, doc, `[0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15]`},
		{`$[?(@.v!=='a')]`, `$[?(@.v!=='a')].i`, doc, `[0,1,2,3,4,5,6,7,8,9,10,11,12,13,14,15]`},
	})
}

// TestEvalFilterBareAt holds the matches that jsonpath 1.0.2 gives in k6 for a bare @, the
// element itself.
func TestEvalFilterBareAt(t *testing.T) {
	runEval(t, []evalCase{
		{`$[?(@=='a')]`, `$[?(@=='a')]`, `["a","b",1,2,"2",true,null,[1],{"k":1},"abc",""]`, `["a"]`},
		{`$[?(@ == 'a')]`, `$[?(@ == 'a')]`, `["a","b",1,2,"2",true,null,[1],{"k":1},"abc",""]`, `["a"]`},
		{`$[?(@==2)]`, `$[?(@==2)]`, `["a","b",1,2,"2",true,null,[1],{"k":1},"abc",""]`, `[2,"2"]`},
		{`$[?(@!=2)]`, `$[?(@!=2)]`, `["a","b",1,2,"2",true,null,[1],{"k":1},"abc",""]`, `["a","b",1,true,null,[1],{"k":1},"abc",""]`},
		{`$[?(@==='2')]`, `$[?(@==='2')]`, `["a","b",1,2,"2",true,null,[1],{"k":1},"abc",""]`, `["2"]`},
		{`$[?(@!==2)]`, `$[?(@!==2)]`, `["a","b",1,2,"2",true,null,[1],{"k":1},"abc",""]`, `["a","b",1,"2",true,null,[1],{"k":1},"abc",""]`},
		{`$[?(@=='a')] on an object`, `$[?(@=='a')]`, `{"x":"a","y":"b","z":2}`, `["a"]`},
		{`$..[?(@=='a')] under descent`, `$..[?(@=='a')]`, `{"p":["a",{"q":"a"}]}`, `["a","a"]`},
		{`$[?(@=='a')] keeps case`, `$[?(@=='a')]`, `["a","A"]`, `["a"]`},
	})
}
