package native

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// ctx is the request context.
func errorCode(ctx context.Context, err error) int {
	var (
		blocked *blockedError
		de      *decodeError
		oe      *net.OpError
	)

	switch {
	case errors.As(err, &blocked):
		return blocked.code
	case errors.Is(context.Cause(ctx), errRequestTimeout):
		return 1050
	case errors.As(err, &de):
		return 1701
	// k6 returns the resolver error unwrapped, so a DNS timeout falls through to its DNS code.
	case errors.As(err, &oe) && oe.Op == "dial" && oe.Timeout() && !errors.As(err, new(*net.DNSError)):
		return 1211
	case errors.Is(err, http.ErrSchemeMismatch):
		return 1301 // k6 classifies the TLS record header error that the client renames
	}

	return k6ErrorCode(err)
}

// k6ErrorCode is k6's errorCodeForError: the code of the first error in the chain that it knows,
// unwrapped one level at a time, and the HTTP/2 codes by their error text.
// A type switch per level, not errors.As, keeps the k6 order.
func k6ErrorCode(err error) int {
	switch e := err.(type) {
	case *net.DNSError:
		if e.IsNotFound {
			return 1101
		}

		return 1100
	case *net.OpError:
		return opErrorCode(e)
	case x509.UnknownAuthorityError:
		return 1310
	case x509.HostnameError:
		return 1311
	case tls.RecordHeaderError:
		return 1301
	}

	if inner := errors.Unwrap(err); inner != nil {
		return k6ErrorCode(inner)
	}

	return cmp.Or(http2ErrorCode(err.Error()), 1000)
}

// opErrorCode is k6's errorCodeForNetOpError. An error that is not TCP, such as a TLS alert from
// the server, is 1010.
func opErrorCode(e *net.OpError) int {
	if e.Net != "tcp" && e.Net != "tcp6" {
		return 1010
	}

	se, isSyscall := e.Err.(*os.SyscallError)
	if isSyscall {
		switch se.Err {
		case syscall.ECONNRESET:
			return 1220
		case syscall.EPIPE:
			return 1201
		}
	}

	if e.Op != "dial" {
		if _, ok := e.Err.(syscall.Errno); ok {
			return 1202
		}

		return 1200
	}

	if isSyscall {
		if errno, ok := se.Err.(syscall.Errno); ok {
			if errno == syscall.ECONNREFUSED {
				return 1212
			}

			return 1213
		}
	}

	if inner := errors.Unwrap(e); inner != nil {
		if code := k6ErrorCode(inner); code != 1000 {
			return code
		}
	}

	return 1210
}

// http2ErrorCode gives the HTTP/2 GOAWAY (1610), stream (1630) and connection (1650) codes, plus
// 1 + the HTTP/2 error code when that code is known, from the error text, as k6 does; 0 for any
// other text.
func http2ErrorCode(msg string) int {
	var (
		base int
		name string
		ok   bool
	)

	switch {
	case strings.HasPrefix(msg, "stream error: "): // stream error: stream ID <n>; <code>[; <cause>]
		base = 1630
		_, name, ok = strings.Cut(msg, "; ")
		name, _, _ = strings.Cut(name, ";")
	case strings.HasPrefix(msg, "connection error: "):
		base, name, ok = 1650, strings.TrimPrefix(msg, "connection error: "), true
	case strings.HasPrefix(msg, "http2: server sent GOAWAY"):
		base = 1610

		if _, name, ok = strings.Cut(msg, "ErrCode="); ok {
			name, _, ok = strings.Cut(name, ",")
		}
	}

	if !ok {
		return 0
	}

	name = strings.TrimSpace(name)
	if i := slices.Index(http2ErrCodes, name); i >= 0 {
		return base + 1 + i
	}

	// An unknown code is still an HTTP/2 error of that kind.
	if hex, found := strings.CutPrefix(name, "unknown error code 0x"); found {
		if _, err := strconv.ParseUint(hex, 16, 32); err == nil {
			return base
		}
	}

	return 0
}

// http2ErrCodes are the names of the HTTP/2 error codes 0 to 13 (RFC 9113, section 7).
var http2ErrCodes = []string{
	"NO_ERROR", "PROTOCOL_ERROR", "INTERNAL_ERROR", "FLOW_CONTROL_ERROR", "SETTINGS_TIMEOUT", "STREAM_CLOSED", "FRAME_SIZE_ERROR",
	"REFUSED_STREAM", "CANCEL", "COMPRESSION_ERROR", "CONNECT_ERROR", "ENHANCE_YOUR_CALM", "INADEQUATE_SECURITY", "HTTP_1_1_REQUIRED",
}
