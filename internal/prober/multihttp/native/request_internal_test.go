package native

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestDecodeStopsAtTimeout feeds the decoder an endless run of empty gzip members, which decode to
// nothing, so only the request context can end the read.
func TestDecodeStopsAtTimeout(t *testing.T) {
	var member bytes.Buffer
	require.NoError(t, gzip.NewWriter(&member).Close())

	ctx, cancel := context.WithTimeoutCause(context.Background(), 50*time.Millisecond, errRequestTimeout)
	defer cancel()

	body, release, err := decode(ctx, &cycle{b: member.Bytes()}, []string{"gzip"})
	require.NoError(t, err)

	defer release()

	done := make(chan error, 1)

	go func() {
		_, err := io.ReadAll(body)
		done <- err
	}()

	select {
	case err := <-done:
		require.Equal(t, 1050, errorCode(ctx, err))
	case <-time.After(2 * time.Second):
		t.Fatal("the decoder did not stop at the request timeout")
	}
}

// cycle reads b again and again, and never ends.
type cycle struct {
	b []byte
	i int
}

func (c *cycle) Read(p []byte) (int, error) {
	n := copy(p, c.b[c.i:])
	c.i = (c.i + n) % len(c.b)

	return n, nil
}
