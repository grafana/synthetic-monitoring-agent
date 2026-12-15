// Package regex is the regular expression dialect of multihttp checks: regexp2 in ECMAScript
// mode, the engine that k6 falls back to.
package regex

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dlclark/regexp2/v2"
)

// MaxPattern is the longest pattern Compile accepts: the compiled pattern lives as long as
// the check, and its compile time and memory grow with the pattern. Patterns in checks are short.
const MaxPattern = 4096

// ErrPatternLength is the error of a pattern longer than MaxPattern.
var ErrPatternLength = fmt.Errorf("pattern is longer than %d bytes", MaxPattern)

// Compile compiles p as the current probe does: regexp2 in ECMAScript mode, so inline flags,
// atomic groups and the other regexp2 group forms work.
func Compile(p string) (*regexp2.Regexp, error) {
	if len(p) > MaxPattern {
		return nil, ErrPatternLength
	}

	return regexp2.Compile(p, regexp2.ECMAScript)
}

// Find returns the first match of re in s, or nil. The match stops at the ctx deadline.
func Find(ctx context.Context, re *regexp2.Regexp, s string) (*regexp2.Match, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// A copy, because MatchTimeout is a field of the shared compiled pattern.
	c := *re
	if d, ok := ctx.Deadline(); ok {
		c.MatchTimeout = max(time.Until(d), time.Millisecond)
	}

	m, err := c.FindStringMatch(s)
	if err != nil {
		// The only match error is the timeout, and its text quotes the full input, which can be
		// a large body with secret text in it.
		msg, _, _ := strings.Cut(err.Error(), " on input")
		return nil, errors.New(msg)
	}

	return m, nil
}

// Value is the text of capture group 1 when the group is part of the match, also when it is
// empty, and the full match if not.
func Value(m *regexp2.Match) string {
	if g := m.GroupByNumber(1); g != nil && len(g.Captures) > 0 {
		return g.String()
	}

	return m.String()
}
