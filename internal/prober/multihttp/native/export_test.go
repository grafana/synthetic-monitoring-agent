package native

import (
	"context"
	"net/netip"
	"time"
)

// SetLookup makes the runs of p resolve host names with lookup instead of the host resolver.
func (p *Prober) SetLookup(lookup func(ctx context.Context, host string) ([]netip.Addr, error)) {
	p.lookup = lookup
}

// SetRequestTimeout makes the runs of p time out each request after d instead of 60 s.
func (p *Prober) SetRequestTimeout(d time.Duration) {
	p.requestTimeout = d
}
