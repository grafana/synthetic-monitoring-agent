package native_test

import (
	"bytes"
	"context"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native"
	"github.com/grafana/synthetic-monitoring-agent/internal/testhelper"
)

// TestPanicEndsRun checks that a panic ends the run, not the agent: on the run's goroutine, and
// on the goroutine where net/http dials. The operator log gets the stack but no data of the run.
func TestPanicEndsRun(t *testing.T) {
	const marker = "data-of-the-run"

	srv := newRecorder(t, nil)

	for name, tc := range map[string]struct {
		url     string
		network native.Network
		lookup  func(context.Context, string) ([]netip.Addr, error)
		panic   string // the panic field of the operator log
		event   map[string]any
	}{
		"run": {
			url:     srv.URL,
			network: native.Network{Proxy: func(*http.Request) (*url.URL, error) { panic(marker) }},
			panic:   "string",
			event:   map[string]any{"msg": "script did not execute successfully", "errorCode": "aborted"},
		},
		"dial": {
			url: "http://" + marker + ".test/",
			lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
				var addrs []netip.Addr
				return addrs[:len(host)], nil
			},
			panic: "runtime error: slice bounds out of range [:20] with capacity 0", // a runtime error has no data in it
			event: map[string]any{"msg": "Request error", "code": 1000, "error": "internal error"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := testhelper.Context(context.Background(), t)
			t.Cleanup(cancel)

			var ops bytes.Buffer

			p, err := native.NewProber(ctx, checkOf(get(tc.url)), zerolog.New(&ops), http.Header{}, tc.network)
			require.NoError(t, err)

			if tc.lookup != nil {
				p.SetLookup(tc.lookup)
			}

			o := runProbe(ctx, t, p)
			require.False(t, o.ok)

			got := o.logs.event(tc.event["msg"].(string))
			require.NotNil(t, got, o.logs.msgs())

			for k, v := range tc.event {
				require.Equal(t, v, got[k], k)
			}

			require.Contains(t, ops.String(), `"panic":"`+tc.panic+`"`)
			require.Contains(t, ops.String(), `"message":"multihttp run panicked"`)
			require.Equal(t, 1, strings.Count(ops.String(), "\n"), "one operator log line")
			require.NotContains(t, ops.String(), marker)
		})
	}
}
