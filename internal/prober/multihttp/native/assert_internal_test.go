package native

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	sm "github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

// TestMatchJSONStopsAtCancel checks the context between matches: with recursive descent, the text
// of each ancestor holds its whole subtree.
func TestMatchJSONStopsAtCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := matchJSON(ctx, sm.MultiHttpEntryAssertionConditionVariant_EQUALS, []any{"a"}, "a", false)
	require.ErrorIs(t, err, context.Canceled)
}
