package native

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/grafana/synthetic-monitoring-agent/internal/prober/interpolation"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native/jsonpath"
	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native/regex"
	sm "github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

var verbs = map[sm.MultiHttpEntryAssertionConditionVariant]string{
	sm.MultiHttpEntryAssertionConditionVariant_DEFAULT_CONDITION: "contains",
	sm.MultiHttpEntryAssertionConditionVariant_NOT_CONTAINS:      "does not contain",
	sm.MultiHttpEntryAssertionConditionVariant_EQUALS:            "equals",
	sm.MultiHttpEntryAssertionConditionVariant_STARTS_WITH:       "starts with",
	sm.MultiHttpEntryAssertionConditionVariant_ENDS_WITH:         "ends with",
	sm.MultiHttpEntryAssertionConditionVariant_CONTAINS:          "contains",
}

// assertionName shows the value as the user wrote it, never a variable value.
func assertionName(a *sm.MultiHttpEntryAssertion) string {
	verb := verbs[a.Condition]

	switch a.Type {
	case sm.MultiHttpEntryAssertionType_JSON_PATH_VALUE:
		return fmt.Sprintf(`%s %s "%s"`, a.Expression, verb, a.Value)
	case sm.MultiHttpEntryAssertionType_JSON_PATH_ASSERTION:
		return a.Expression + " exists"
	case sm.MultiHttpEntryAssertionType_REGEX_ASSERTION:
		subject := map[sm.MultiHttpEntryAssertionSubjectVariant]string{
			sm.MultiHttpEntryAssertionSubjectVariant_RESPONSE_HEADERS: "headers",
			sm.MultiHttpEntryAssertionSubjectVariant_HTTP_STATUS_CODE: "status",
		}[a.Subject]

		return fmt.Sprintf("%s matches /%s/", cmp.Or(subject, "body"), a.Expression)
	}

	subject := map[sm.MultiHttpEntryAssertionSubjectVariant]string{
		sm.MultiHttpEntryAssertionSubjectVariant_RESPONSE_HEADERS: "header",
		sm.MultiHttpEntryAssertionSubjectVariant_HTTP_STATUS_CODE: "status code",
	}[a.Subject]

	return fmt.Sprintf(`%s %s "%s"`, cmp.Or(subject, "body"), verb, a.Value)
}

// err gives the cause when the assertion could not be evaluated.
func (r *run) assert(ctx context.Context, a *sm.MultiHttpEntryAssertion, x expr, res *response, doc func() (any, error)) (bool, error) {
	var subjects []string

	switch a.Subject {
	case sm.MultiHttpEntryAssertionSubjectVariant_HTTP_STATUS_CODE:
		subjects = []string{strconv.Itoa(res.status)}
	case sm.MultiHttpEntryAssertionSubjectVariant_RESPONSE_HEADERS:
		for k, v := range res.header {
			subjects = append(subjects, strings.ToLower(k)+": "+strings.Join(v, ", "))
		}
	default:
		subjects = []string{res.body}
	}

	value, err := expand(a.Value, r.vars)
	if err != nil {
		return false, err
	}

	switch a.Type {
	case sm.MultiHttpEntryAssertionType_TEXT:
		if a.Subject == sm.MultiHttpEntryAssertionSubjectVariant_RESPONSE_HEADERS && a.Expression != "" {
			v := res.header.Values(a.Expression)
			if v == nil {
				r.log("warning", "'"+a.Expression+"' not present in response", "source", "console")
				return false, nil
			}

			joined := strings.Join(v, ", ") // k6 gives one value per header name
			if !matchAny(a.Condition, []string{joined}, value) {
				r.log("warning", "'"+a.Expression+"' has the value '"+joined+"'", "source", "console")
				return false, nil
			}

			return true, nil
		}

		return matchAny(a.Condition, subjects, value), nil

	case sm.MultiHttpEntryAssertionType_REGEX_ASSERTION:
		for _, s := range subjects {
			if m, err := regex.Find(ctx, x.re, s); err != nil || m != nil {
				return err == nil, err
			}
		}

		return false, nil
	}

	root, err := doc()
	if err != nil {
		return false, err
	}

	matches, err := x.path.Eval(ctx, root)
	if err != nil || len(matches) == 0 {
		return false, err
	}

	if a.Type == sm.MultiHttpEntryAssertionType_JSON_PATH_ASSERTION {
		return true, nil
	}

	return matchJSON(ctx, a.Condition, matches, value, len(interpolation.VariableNames(a.Value)) > 0)
}

func matchJSON(ctx context.Context, c sm.MultiHttpEntryAssertionConditionVariant, matches []any, value string, byVariable bool) (bool, error) {
	// One match text at a time: with recursive descent each ancestor's text holds its whole subtree.
	notContains := c == sm.MultiHttpEntryAssertionConditionVariant_NOT_CONTAINS
	contains := notContains || c == sm.MultiHttpEntryAssertionConditionVariant_CONTAINS ||
		c == sm.MultiHttpEntryAssertionConditionVariant_DEFAULT_CONDITION

	for _, m := range matches {
		if err := ctx.Err(); err != nil {
			return false, err
		}

		if arr, ok := m.([]any); ok && contains {
			if arrayContains(arr, value, byVariable) {
				return !notContains, nil
			}

			continue
		}

		if matchAny(c, []string{jsonpath.Text(m)}, value) != notContains {
			return !notContains, nil
		}
	}

	return notContains, nil
}

// arrayContains is the contains test that k6 gives an array: a literal value is an element to
// find, and a value with a variable is searched in the String() text, the elements joined with ",".
func arrayContains(arr []any, value string, byVariable bool) bool {
	if byVariable {
		return strings.Contains(jsonpath.JSString(arr), value)
	}

	return slices.ContainsFunc(arr, func(e any) bool { s, ok := e.(string); return ok && s == value })
}

// matchAny applies a condition to a list of subjects: "does not contain" passes when no subject
// contains the value, the other conditions when at least one subject meets them.
func matchAny(c sm.MultiHttpEntryAssertionConditionVariant, subjects []string, value string) bool {
	if c == sm.MultiHttpEntryAssertionConditionVariant_NOT_CONTAINS {
		for _, s := range subjects {
			if strings.Contains(s, value) {
				return false
			}
		}

		return true
	}

	for _, s := range subjects {
		switch c {
		case sm.MultiHttpEntryAssertionConditionVariant_EQUALS:
			if s == value {
				return true
			}
		case sm.MultiHttpEntryAssertionConditionVariant_STARTS_WITH:
			if strings.HasPrefix(s, value) {
				return true
			}
		case sm.MultiHttpEntryAssertionConditionVariant_ENDS_WITH:
			if strings.HasSuffix(s, value) {
				return true
			}
		default: // contains
			if strings.Contains(s, value) {
				return true
			}
		}
	}

	return false
}
