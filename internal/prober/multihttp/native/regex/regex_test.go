package regex_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dlclark/regexp2/v2"
	"github.com/stretchr/testify/require"

	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native/regex"
)

// TestCompileRejects keeps the patterns that k6 rejects too.
func TestCompileRejects(t *testing.T) {
	for name, pattern := range map[string]string{
		"open group at end":     `a(?`,
		"possessive quantifier": `\d++`,
		"python named group":    `(?P<n>a)`,
		"trailing backslash":    `a\`,
	} {
		t.Run(name, func(t *testing.T) {
			re, err := regex.Compile(pattern)
			require.Error(t, err)
			require.Nil(t, re)
		})
	}
}

// TestPatternLength checks the length cap, here with the nested groups that cost the most.
func TestPatternLength(t *testing.T) {
	nested := func(n int) string { return strings.Repeat("(", n) + strings.Repeat(")", n) }

	_, err := regex.Compile(nested(regex.MaxPattern / 2))
	require.NoError(t, err)

	_, err = regex.Compile(nested(regex.MaxPattern/2 + 1))
	require.ErrorIs(t, err, regex.ErrPatternLength)
}

func TestCompileAccepts(t *testing.T) {
	for name, tc := range map[string]struct{ pattern, input, want string }{
		"name with $ and _":       {`(?<$n_1>a)(?<_m>b)`, "ab", "ab"},
		"named backreference":     {`(?<n>a)\k<n>`, "aa", "aa"},
		"short property is text":  {`\PL`, "xPLy", "PL"},
		"short property in class": {`[\pL]+`, "xpLy", "pL"},
		"trailing p escape":       {`a\p`, "ap", "ap"},
		"group syntax in class":   {`[(?i)]+`, "x(?i)y", "(?i)"},
		"escaped ] in class":      {`[\](?i)]+`, "x](?i)y", "](?i)"},
		"escaped parenthesis":     {`\(?i\)`, "i)", "i)"},
		"escaped backslash":       {`\\p{L}`, `\p{L}`, `\p{L}`},
		"escaped backslash class": {`[\\p{L}]+`, `x\p{L}y`, `\p{L}`},
	} {
		t.Run(name, func(t *testing.T) {
			re, err := regex.Compile(tc.pattern)
			require.NoError(t, err)

			m, err := regex.Find(context.Background(), re, tc.input)
			require.NoError(t, err)
			require.NotNil(t, m)
			require.Equal(t, tc.want, m.String())
		})
	}
}

func TestFind(t *testing.T) {
	re, err := regex.Compile(`\d+`)
	require.NoError(t, err)

	t.Run("no match", func(t *testing.T) {
		m, err := regex.Find(context.Background(), re, "abc")
		require.NoError(t, err)
		require.Nil(t, m)
	})

	t.Run("deadline in the future", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()

		m, err := regex.Find(ctx, re, "a42")
		require.NoError(t, err)
		require.NotNil(t, m)
		require.Equal(t, "42", m.String())
		require.Equal(t, regexp2.DefaultMatchTimeout, re.MatchTimeout, "the shared pattern keeps its timeout")
	})

	t.Run("cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		m, err := regex.Find(ctx, re, "a1")
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, m)
	})

	t.Run("expired", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()

		m, err := regex.Find(ctx, re, "a1")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Nil(t, m)
	})
}

// lateContext has a past deadline but is not done yet, as when the deadline passes between the
// ctx check and the match. It lets the match start and time out without a wall-clock race.
type lateContext struct{ context.Context }

func (lateContext) Deadline() (time.Time, bool) { return time.Now().Add(-time.Hour), true }

func TestFindTimeoutHidesInput(t *testing.T) {
	re, err := regex.Compile(`(a+)+$`)
	require.NoError(t, err)

	// The backtracking takes far longer than the floor timeout, so the match always times out.
	input := "s3cr3t " + strings.Repeat("a", 40) + "!"

	m, err := regex.Find(lateContext{context.Background()}, re, input)
	require.ErrorContains(t, err, "match timeout")
	require.NotContains(t, err.Error(), "s3cr3t")
	require.NotContains(t, err.Error(), "aaaa")
	require.NotContains(t, err.Error(), "on input")
	require.Nil(t, m)
	require.Equal(t, regexp2.DefaultMatchTimeout, re.MatchTimeout, "the shared pattern keeps its timeout")
}

func TestValue(t *testing.T) {
	for name, tc := range map[string]struct{ pattern, input, want string }{
		"group 1 in a lookahead":    {`a(?=(b))`, "ab", "b"},
		"group 1 reset by a repeat": {`(?:(a)|b)+`, "ab", "ab"},
	} {
		t.Run(name, func(t *testing.T) {
			re, err := regex.Compile(tc.pattern)
			require.NoError(t, err)

			m, err := regex.Find(context.Background(), re, tc.input)
			require.NoError(t, err)
			require.NotNil(t, m)
			require.Equal(t, tc.want, regex.Value(m))
		})
	}
}

// TestCompileK6Forms pins the forms that k6 accepts beyond JS syntax, with the results k6 gives.
func TestCompileK6Forms(t *testing.T) {
	for _, tc := range []struct{ name, pattern, input, want string }{
		{"p brace is text", `\p{L}`, "xp{L}", "p{L}"},
		{"P brace is text", `\P{L}`, "P{L}", "P{L}"},
		{"p brace in a class", `[\p{L}]+`, "x{L}", "{L}"},
		{"p quantifier", `\p{2}`, "pp", "pp"},
		{"open p brace", `a\p{`, "ap{", "ap{"},
		{"escaped backslash keeps p", `\\p`, `\p`, `\p`},
		{"escaped backslash before p brace", `\\\p{L}`, `\p{L}`, `\p{L}`},
		{"inline i", `(?i)abc`, "xABC", "ABC"},
		{"scoped i", `(?i:a)b`, "Ab", "Ab"},
		{"i off inside i", `(?i)(?-i:a)b`, "aB", "aB"},
		{"inline m", `(?m)^a`, "b\na", "a"},
		{"inline s", `(?s)a.b`, "a\nb", "a\nb"},
		{"inline x", `(?x) a b`, "ab", "ab"},
		{"atomic group", `(?>a+)b`, "aab", "aab"},
		{"comment group", `a(?#note)b`, "ab", "ab"},
		{"quoted name group", `(?'n'a)`, "a", "a"},
		{"non-ASCII group name", `(?<é>a)`, "a", "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			re, err := regex.Compile(tc.pattern)
			require.NoError(t, err)

			m, err := regex.Find(context.Background(), re, tc.input)
			require.NoError(t, err)
			require.NotNil(t, m, "%s on %q", tc.pattern, tc.input)
			require.Equal(t, tc.want, m.String())
		})
	}

	re, err := regex.Compile(`\p{L}`)
	require.NoError(t, err)

	m, err := regex.Find(context.Background(), re, "x")
	require.NoError(t, err)
	require.Nil(t, m, `\p{L} is not a letter class`)

	re, err = regex.Compile(`(?i:a)b`)
	require.NoError(t, err)

	m, err = regex.Find(context.Background(), re, "AB")
	require.NoError(t, err)
	require.Nil(t, m, "the i flag stays inside its group")
}
