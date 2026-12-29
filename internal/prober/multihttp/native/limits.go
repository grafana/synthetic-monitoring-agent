package native

import (
	"fmt"
	"math"
	"runtime/debug"
	"slices"
	"sync"

	sm "github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

// maxText caps the variable values of a run together, and each text built from them:
// references can repeat a value, and every value stays until the run ends.
const maxText = 10 << 20

// parseFactor is how many times its size a parsed body takes at most: 55 to 64 measured for HTML,
// 40 to 60 for JSON.
const parseFactor = 64

var (
	errVariablesSize = fmt.Errorf("the variables of the run are larger than %d bytes", maxText)
	errTextSize      = fmt.Errorf("the text with its variables is larger than %d bytes", maxText)
)

func (r *run) fits(name, val string) error {
	n := len(val)

	for k, v := range r.vars {
		if k != name {
			n += len(v)
		}
	}

	if n > maxText {
		return errVariablesSize
	}

	return nil
}

func parses(e *sm.MultiHttpEntry) bool {
	return slices.ContainsFunc(e.Assertions, func(a *sm.MultiHttpEntryAssertion) bool {
		return a.Type == sm.MultiHttpEntryAssertionType_JSON_PATH_VALUE || a.Type == sm.MultiHttpEntryAssertionType_JSON_PATH_ASSERTION
	}) || slices.ContainsFunc(e.Variables, func(v *sm.MultiHttpEntryVariable) bool {
		return v.Type == sm.MultiHttpEntryVariableType_JSON_PATH || v.Type == sm.MultiHttpEntryVariableType_CSS_SELECTOR
	})
}

// reserved is what the entries of all runs hold of the budget.
var reserved struct {
	sync.Mutex
	n int64
}

// reserve takes parseFactor times the size of the body an entry parses from the budget that all runs
// share: half of GOMEMLIMIT, or no limit when it is not set. A body that needs more than the
// budget takes all of it. It gives nil, and the run stops, when the budget has no room.
func (r *run) reserve(body int) (release func()) {
	limit := debug.SetMemoryLimit(-1) // -1 only reads it
	if limit == math.MaxInt64 {
		return func() {}
	}

	budget := limit / 2
	n := min(parseFactor*int64(body), budget)

	reserved.Lock()
	defer reserved.Unlock()

	if reserved.n+n > budget {
		r.Prober.logger.Warn().Int("body_bytes", body).Int64("budget_bytes", budget).
			Msg("multihttp memory budget is full, the run stops")

		return nil
	}

	reserved.n += n

	return func() {
		reserved.Lock()
		reserved.n -= n
		reserved.Unlock()
	}
}
