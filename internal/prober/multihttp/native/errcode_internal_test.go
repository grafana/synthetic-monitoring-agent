package native

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestErrorCode maps request errors to their codes. The request timeout is 60 s, so a test can
// only reach code 1050 with a context that already has its cause.
func TestErrorCode(t *testing.T) {
	requestTimeout, cancel := context.WithCancelCause(context.Background())
	cancel(errRequestTimeout)

	op := func(name string, err error) error { return &net.OpError{Op: name, Net: "tcp", Err: err} }

	for name, tc := range map[string]struct {
		ctx  context.Context
		err  error
		want int
	}{
		"request timeout":       {ctx: requestTimeout, err: context.Canceled, want: 1050},
		"request timeout wins":  {ctx: requestTimeout, err: op("dial", os.NewSyscallError("connect", syscall.ECONNREFUSED)), want: 1050},
		"host not found":        {err: op("dial", &net.DNSError{Err: "no such host", Name: "a.invalid", IsNotFound: true}), want: 1101},
		"DNS failure":           {err: op("dial", &net.DNSError{Err: "server misbehaving", Name: "a.example"}), want: 1100},
		"DNS timeout":           {err: op("dial", &net.DNSError{Err: "i/o timeout", Name: "a.example", IsTimeout: true}), want: 1100},
		"connection refused":    {err: op("dial", os.NewSyscallError("connect", syscall.ECONNREFUSED)), want: 1212},
		"connection reset":      {err: op("read", os.NewSyscallError("read", syscall.ECONNRESET)), want: 1220},
		"broken pipe":           {err: op("write", os.NewSyscallError("write", syscall.EPIPE)), want: 1201},
		"connection timeout":    {err: op("dial", os.ErrDeadlineExceeded), want: 1211},
		"decode failure":        {err: &decodeError{errors.New("gzip: invalid header")}, want: 1701},
		"other error":           {err: errors.New("unsupported response status: 101 Switching Protocols"), want: 1000},
		"unknown authority":     {err: &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{}}, want: 1310},
		"host name mismatch":    {err: &tls.CertificateVerificationError{Err: x509.HostnameError{Host: "a.example"}}, want: 1311},
		"TLS record header":     {err: tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}, want: 1301},
		"TLS to a plain server": {err: http.ErrSchemeMismatch, want: 1301},
		"TLS alert":             {err: &net.OpError{Op: "remote error", Err: errors.New("tls: bad certificate")}, want: 1010},
		"other TLS failure":     {err: &tls.CertificateVerificationError{Err: x509.CertificateInvalidError{}}, want: 1000},
		"reset while reading":   {err: fmt.Errorf("net/http: HTTP/1.x transport connection broken: %w", op("read", os.NewSyscallError("read", syscall.ECONNRESET))), want: 1220},
		"unknown errno":         {err: op("read", syscall.EIO), want: 1202},
		"other TCP failure":     {err: op("read", errors.New("x")), want: 1200},
		"dial unknown errno":    {err: op("dial", os.NewSyscallError("connect", syscall.ENETUNREACH)), want: 1213},
		"other dial failure":    {err: op("dial", errors.New("x")), want: 1210},
		"h2 stream error":       {err: errors.New("stream error: stream ID 1; INTERNAL_ERROR; received from peer"), want: 1633},
		"h2 stream no cause":    {err: errors.New("stream error: stream ID 3; REFUSED_STREAM"), want: 1638},
		"h2 connection error":   {err: fmt.Errorf("x: %w", errors.New("connection error: PROTOCOL_ERROR")), want: 1652},
		"h2 GOAWAY":             {err: errors.New(`http2: server sent GOAWAY and closed the connection; LastStreamID=1, ErrCode=ENHANCE_YOUR_CALM, debug=""`), want: 1622},
		"h2 unknown code":       {err: errors.New("stream error: stream ID 1; unknown error code 0x1f"), want: 1630},
		"h2 unknown name":       {err: errors.New("connection error: SOMETHING"), want: 1000},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := tc.ctx
			if ctx == nil {
				ctx = context.Background()
			}

			require.Equal(t, tc.want, errorCode(ctx, tc.err))
		})
	}
}
