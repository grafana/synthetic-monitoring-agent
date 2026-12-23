package native

import (
	"bufio"
	"cmp"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/net/publicsuffix"

	"github.com/grafana/synthetic-monitoring-agent/internal/version"
	sm "github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

// maxBody caps the decoded response body that a run keeps in memory. Its parse takes up
// to parseFactor times as much, which reserve bounds for all runs together.
const maxBody = 10 << 20

// maxCodings caps the decoders of one body, as each holds its window in memory.
const maxCodings = 5

var (
	errInvalidURL     = errors.New("invalid URL")
	errRequestTimeout = errors.New("request timeout")
)

// Every connection, a proxy connection too, goes through d.
func newClient(d *dialer, proxy func(*http.Request) (*url.URL, error)) *http.Client {
	jar, _ := cookiejar.New(&cookiejar.Options{PublicSuffixList: publicsuffix.List}) // never fails

	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true) // h2 only over TLS, because UnencryptedHTTP2 stays off

	return &http.Client{
		Jar: jar,
		Transport: &http.Transport{
			// shortcut: a graceful HTTP/2 GOAWAY can resend a request; add a GetConn guard that stops
			// a second connection for one request before the native prober runs on public probes.
			DialContext:        d.DialContext,
			Proxy:              d.proxy(proxy),
			DisableKeepAlives:  true, // also sends Connection: close on HTTP/1.1, and makes an h2 connection single use
			DisableCompression: true, // no Accept-Encoding of its own; readBody decodes
			Protocols:          &protocols,
			TLSClientConfig: &tls.Config{
				Renegotiation: tls.RenegotiateFreelyAsClient,
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (r *run) request(ctx context.Context, er *sm.MultiHttpEntryRequest) (*http.Request, error) {
	// The texts of a request are capped together too: it can have any number of headers
	// and query fields.
	built := 0
	build := func(s string) (string, error) {
		v, err := expand(s, r.vars)
		if built += len(v); err == nil && built > maxText {
			err = errTextSize
		}

		return v, err
	}

	raw, err := build(er.Url)
	if err != nil {
		return nil, err
	}

	u, err := normalizeURL(raw)
	if err != nil {
		return nil, err
	}

	if len(er.QueryFields) > 0 {
		if u.RawQuery, err = query(u.RawQuery, er.QueryFields, build); err != nil {
			return nil, err
		}
	}

	h := http.Header{"User-Agent": {version.UserAgent()}}

	var body io.Reader

	if b := er.Body; b != nil {
		payload, err := build(string(b.Payload))
		if err != nil {
			return nil, err
		}

		body = strings.NewReader(payload)

		h.Set("Content-Type", b.ContentType)

		if b.ContentEncoding != "" {
			h.Set("Content-Encoding", b.ContentEncoding)
		}
	}

	user, host := http.Header{}, ""

	for _, hd := range er.Headers {
		v, err := build(hd.Value)
		if err != nil {
			return nil, err
		}

		if strings.EqualFold(hd.Name, "Host") {
			host = v // replaces the Host header, not the TLS server name
			continue
		}

		user.Set(hd.Name, v) // the last of two headers with the same name wins, as in k6
	}

	maps.Copy(h, user)
	h.Del("X-Sm-Id") // only the probe sets the identification header
	maps.Copy(h, r.reserved)

	req, err := http.NewRequestWithContext(ctx, er.Method.String(), u.String(), body)
	if err != nil {
		return nil, errInvalidURL
	}

	req.Header = h
	req.Host = cmp.Or(host, req.Host)

	// net/http always sends the real length, so a user value only gets k6's warning.
	if cl := user.Get("Content-Length"); cl != "" {
		if n, err := strconv.ParseInt(cl, 10, 64); err != nil || n != req.ContentLength {
			r.log("warning", fmt.Sprintf("The specified Content-Length header %q in the %s request for %s doesn't match the actual request body length of %d, so it will be ignored!",
				cl, req.Method, er.Url, req.ContentLength))
		}
	}

	return req, nil
}

// query appends fields to the query raw, which it first writes again by the form rules, as k6 does.
func query(raw string, fields []*sm.QueryField, build func(string) (string, error)) (string, error) {
	var q []string

	for _, pair := range strings.Split(raw, "&") {
		if pair != "" {
			name, value, _ := strings.Cut(pair, "=")
			q = append(q, formEncode(formDecode(name))+"="+formEncode(formDecode(value)))
		}
	}

	for _, f := range fields {
		name, err := build(f.Name)
		if err != nil {
			return "", err
		}

		value, err := build(f.Value)
		if err != nil {
			return "", err
		}

		q = append(q, formEncode(name)+"="+formEncode(value))
	}

	return strings.Join(q, "&"), nil
}

type response struct {
	status  int
	proto   string // empty on a request error
	tls     string // tls1.2 or tls1.3, empty without TLS
	version float64
	header  http.Header
	body    string
	phases  phases
	code    int
}

func (r *run) send(req *http.Request) (response, error) {
	var res response

	ctx, cancel := context.WithTimeoutCause(req.Context(), cmp.Or(r.requestTimeout, 60*time.Second), errRequestTimeout)
	defer cancel()

	var tr tracer

	ctx = httptrace.WithClientTrace(ctx, tr.trace())

	resp, err := r.client.Do(req.WithContext(ctx))
	if err == nil {
		res.status, res.proto, res.header = resp.StatusCode, resp.Proto, resp.Header
		res.version = float64(resp.ProtoMajor) + float64(resp.ProtoMinor)/10

		if resp.TLS != nil {
			res.tls = strings.ToLower(strings.ReplaceAll(tls.VersionName(resp.TLS.Version), "TLS ", "tls"))
		}

		var raw []byte

		if resp.StatusCode == http.StatusSwitchingProtocols {
			err = fmt.Errorf("unsupported response status: %s", resp.Status)
		} else {
			raw, err = readBody(ctx, resp)
		}

		resp.Body.Close()

		res.body = string(raw)
		if !utf8.Valid(raw) {
			// One U+FFFD per invalid byte, as k6 gives. shortcut: the rune slice takes 4 bytes per
			// byte for a moment (40 MiB at the body cap), write a loop if memory matters.
			res.body = string([]rune(res.body))
		}
	}

	res.phases = tr.done() // the body end, so transfer includes reading and decoding the body

	if err != nil {
		// A *url.Error quotes the final URL, which can hold variable values.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}

		return response{code: errorCode(ctx, err), phases: res.phases}, err
	}

	if res.status >= 400 {
		res.code = 1000 + res.status
	}

	return res, nil
}

// ctx is the request context.
func readBody(ctx context.Context, resp *http.Response) ([]byte, error) {
	wire := &wireReader{Reader: resp.Body}
	in := bufio.NewReader(wire)
	body := io.Reader(in)

	var err error

	if _, empty := in.Peek(1); empty == nil { // an empty body is never decoded
		var release func()
		if body, release, err = decode(ctx, in, resp.Header.Values("Content-Encoding")); err == nil {
			defer release()
		}
	}

	var raw []byte
	if err == nil {
		raw, err = io.ReadAll(io.LimitReader(body, maxBody+1))
	}

	switch {
	case wire.err != nil:
		return nil, wire.err // the network or the request timeout, not the decoder
	case ctx.Err() != nil:
		return nil, context.Cause(ctx)
	case err != nil:
		return nil, &decodeError{err}
	case len(raw) > maxBody:
		return nil, fmt.Errorf("the response body is larger than %d bytes", maxBody)
	}

	return raw, nil
}

// decode wraps body in one decoder per known content coding, the last coding first.
func decode(ctx context.Context, body io.Reader, headers []string) (_ io.Reader, release func(), _ error) {
	var zstds []*zstd.Decoder

	release = func() {
		for _, d := range zstds {
			d.Close()
		}
	}

	codings, n := strings.Split(strings.Join(headers, ","), ","), 0

	for i := len(codings) - 1; i >= 0; i-- {
		var err error

		// A decoder can loop on input that decodes to nothing, such as empty gzip members, without
		// reading the wire, so its input stops at the end of the request.
		in := ctxReader{ctx, body}

		switch strings.ToLower(strings.TrimSpace(codings[i])) { // RFC 9110: codings ignore case
		case "gzip":
			body, err = gzip.NewReader(in)
		case "deflate":
			body, err = zlib.NewReader(in) // RFC 1950 only, as k6
		case "br":
			body = brotli.NewReader(in)
		case "zstd":
			// RFC 9659 caps the window at 8 MiB for HTTP; concurrency 1 starts no goroutine.
			var d *zstd.Decoder
			if d, err = zstd.NewReader(in, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(8<<20)); err == nil {
				zstds, body = append(zstds, d), d
			}
		default:
			continue // an unknown coding, identity too, leaves the body as it is
		}

		if n++; err == nil && n > maxCodings {
			err = fmt.Errorf("more than %d content codings", maxCodings)
		}

		if err != nil {
			release()
			return nil, nil, err
		}
	}

	return body, release, nil
}

// wireReader keeps the read error of the body on the wire, which tells a network failure from a
// body that cannot be decoded.
type wireReader struct {
	io.Reader
	err error
}

func (w *wireReader) Read(p []byte) (int, error) {
	n, err := w.Reader.Read(p)
	if err != nil && err != io.EOF {
		w.err = err
	}

	return n, err
}

// decodeError is a response body that cannot be decoded, code 1701.
type decodeError struct{ err error }

func (e *decodeError) Error() string { return "error decompressing response body: " + e.err.Error() }
