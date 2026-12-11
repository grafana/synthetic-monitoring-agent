package native_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/grafana/synthetic-monitoring-agent/internal/prober/multihttp/native"
	"github.com/grafana/synthetic-monitoring-agent/internal/testhelper"
	"github.com/grafana/synthetic-monitoring-agent/internal/version"
	sm "github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

// TestRequest checks the request that an entry sends. An earlier entry sets the variables amp
// and path, so each case can also show how a value is inserted.
func TestRequest(t *testing.T) {
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/vars" {
			_, _ = io.WriteString(w, `{"amp":"a&b c","path":"a/b?c=d"}`)
		}
	})

	vars := &sm.MultiHttpEntry{
		Request:   &sm.MultiHttpEntryRequest{Url: srv.URL + "/vars"},
		Variables: []*sm.MultiHttpEntryVariable{{Name: "amp", Expression: "$.amp"}, {Name: "path", Expression: "$.path"}},
	}
	check := checkOf()
	smID := fmt.Sprintf("%d-42", check.GlobalID())
	body := func(contentType, encoding, payload string) *sm.HttpRequestBody {
		return &sm.HttpRequestBody{ContentType: contentType, ContentEncoding: encoding, Payload: []byte(payload)}
	}

	for name, tc := range map[string]struct {
		req   *sm.MultiHttpEntryRequest
		check func(t *testing.T, r recorded)
	}{
		"defaults": {
			req: &sm.MultiHttpEntryRequest{Url: srv.URL + "/p"},
			check: func(t *testing.T, r recorded) {
				require.Equal(t, http.MethodGet, r.method)
				require.Equal(t, []string{version.UserAgent()}, r.header.Values("User-Agent"))
				require.Equal(t, []string{smID}, r.header.Values("X-Sm-Id"))
				require.True(t, r.close, "a connection is never reused")

				for _, h := range []string{"Content-Type", "Content-Encoding", "Accept", "Accept-Encoding", "Cookie"} {
					require.NotContains(t, r.header, h)
				}
			},
		},
		"user headers replace the defaults": {
			req: &sm.MultiHttpEntryRequest{Url: srv.URL + "/p", Headers: []*sm.HttpHeader{
				{Name: "user-agent", Value: "ua/1"},
				{Name: "host", Value: "alt.example"},
				{Name: "X-Var", Value: "two ${amp}"},
				{Name: "X-SM-ID", Value: "user-value"},
				{Name: "X-Dup", Value: "one"},
				{Name: "x-dup", Value: "two ${amp}"},
			}},
			check: func(t *testing.T, r recorded) {
				require.Equal(t, []string{"two a&b c"}, r.header.Values("X-Dup"), "only the last of two headers with the same name is sent")
				require.Equal(t, []string{"ua/1"}, r.header.Values("User-Agent"))
				require.Equal(t, "alt.example", r.host)
				require.Equal(t, []string{"two a&b c"}, r.header.Values("X-Var"))
				require.Equal(t, []string{smID}, r.header.Values("X-Sm-Id"))
			},
		},
		"user headers replace the body headers": {
			req: &sm.MultiHttpEntryRequest{
				Method: sm.HttpMethod_POST, Url: srv.URL + "/p", Body: body("text/plain", "gzip", "raw"),
				Headers: []*sm.HttpHeader{{Name: "content-type", Value: "application/json"}, {Name: "CONTENT-ENCODING", Value: "br"}},
			},
			check: func(t *testing.T, r recorded) {
				require.Equal(t, []string{"application/json"}, r.header.Values("Content-Type"))
				require.Equal(t, []string{"br"}, r.header.Values("Content-Encoding"))
				require.Equal(t, "raw", r.body)
			},
		},
		"body is sent as is": {
			req: &sm.MultiHttpEntryRequest{
				Method: sm.HttpMethod_PUT, Url: srv.URL + "/p",
				Body:    body("application/octet-stream", "gzip", "\xff\x00${amp}${1a}${secrets.word}"),
				Headers: []*sm.HttpHeader{{Name: "Content-Length", Value: "99"}},
			},
			check: func(t *testing.T, r recorded) {
				require.Equal(t, []string{"application/octet-stream"}, r.header.Values("Content-Type"))
				require.Equal(t, []string{"gzip"}, r.header.Values("Content-Encoding"))
				// Not compressed: the payload must already have the encoding it declares.
				require.Equal(t, "\xff\x00a&b c${1a}${secrets.word}", r.body)
				require.Equal(t, int64(len(r.body)), r.contentLength, "the user Content-Length is ignored")
			},
		},
		"query fields": {
			req: &sm.MultiHttpEntryRequest{Url: srv.URL + "/p?a=1&b=%2F", QueryFields: []*sm.QueryField{
				{Name: "x", Value: "${amp}"},
				{Name: "x", Value: ""},
				{Name: "${amp}", Value: "~"},
				{Name: "s", Value: "${secrets.word}"},
			}},
			check: func(t *testing.T, r recorded) {
				require.Equal(t, "a=1&b=%2F&x=a%26b+c&x=&a%26b+c=%7E&s=%24%7Bsecrets.word%7D", r.query)
			},
		},
		"percent escapes in the path are kept": {
			req: &sm.MultiHttpEntryRequest{Url: srv.URL + "/a/%2e%2e/%41%2F é"},
			check: func(t *testing.T, r recorded) {
				require.Equal(t, "/%41%2F%20%C3%A9", r.uri)
			},
		},
		"percent escapes next to a variable are kept": {
			req: &sm.MultiHttpEntryRequest{Url: srv.URL + "/%41%2F é/${path}"},
			check: func(t *testing.T, r recorded) {
				require.Equal(t, "/%41%2F%20%C3%A9/a/b?c=d", r.uri)
			},
		},
		// The expected query is what k6 sends.
		"query of the URL is written again before the fields": {
			req: &sm.MultiHttpEntryRequest{
				Url:         srv.URL + "/p?a=%7e&b=x%20y&c&&=e&d==&g=é h&i=%2b+&j=${x-y}&k=%zz&l=%FF%FF&m=%F0%9F%98&n=%C3%A9%FF",
				QueryFields: []*sm.QueryField{{Name: "f", Value: "1"}},
			},
			check: func(t *testing.T, r recorded) {
				require.Equal(t, "a=%7E&b=x+y&c=&=e&d=%3D&g=%C3%A9+h&i=%2B+&j=%24%7Bx-y%7D&k=%25zz&l=%25FF%25FF&m=%25F0%259F%2598&n=%C3%A9%25FF&f=1", r.query)
			},
		},
		"variable in the URL is not encoded": {
			req: &sm.MultiHttpEntryRequest{Url: srv.URL + "/v/${path}"},
			check: func(t *testing.T, r recorded) {
				require.Equal(t, "/v/a/b", r.path)
				require.Equal(t, "c=d", r.query)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(srv.requests())

			o := probeCheck(t, checkOf(vars, &sm.MultiHttpEntry{Request: tc.req}))
			require.True(t, o.ok, o.logs.msgs())

			reqs := srv.requests()[before:]
			require.Len(t, reqs, 2)
			tc.check(t, reqs[1])
		})
	}
}

// TestRequestWithoutReservedHeaders covers one-off runs, which have no identification header: a
// user X-Sm-Id is still dropped.
func TestRequestWithoutReservedHeaders(t *testing.T) {
	srv := newRecorder(t, nil)

	check := checkOf(&sm.MultiHttpEntry{Request: &sm.MultiHttpEntryRequest{
		Url: srv.URL, Headers: []*sm.HttpHeader{{Name: "x-sm-id", Value: "user-value"}},
	}})

	ctx, cancel := testhelper.Context(context.Background(), t)
	defer cancel()

	p, err := native.NewProber(ctx, check, zerolog.Nop(), http.Header{}, native.Network{})
	require.NoError(t, err)

	o := runProbe(ctx, t, p)
	require.True(t, o.ok, o.logs.msgs())
	require.Len(t, srv.requests(), 1)
	require.NotContains(t, srv.requests()[0].header, "X-Sm-Id")
}

func TestRequestMethods(t *testing.T) {
	srv := newRecorder(t, nil)

	for name, v := range sm.HttpMethod_value {
		t.Run(name, func(t *testing.T) {
			before := len(srv.requests())

			o := probeCheck(t, checkOf(&sm.MultiHttpEntry{Request: &sm.MultiHttpEntryRequest{
				Method: sm.HttpMethod(v), Url: srv.URL + "/m?q=1",
			}}))
			require.True(t, o.ok, o.logs.msgs())

			reqs := srv.requests()[before:]
			require.Len(t, reqs, 1)
			require.Equal(t, name, reqs[0].method)
			require.Equal(t, "/m", reqs[0].path)
			require.Equal(t, "q=1", reqs[0].query)
			require.Len(t, o.with("probe_http_requests_total", map[string]string{"method": name}), 1)
		})
	}
}

// TestEmptyPayload checks the framing of a body with an empty payload, which the scenarios cannot
// check, as they cannot see a missing header: Content-Length 0 for POST, PUT and PATCH, no framing
// for the other methods, never chunked.
func TestEmptyPayload(t *testing.T) {
	srv := newRecorder(t, nil)

	for _, m := range []sm.HttpMethod{sm.HttpMethod_POST, sm.HttpMethod_PUT, sm.HttpMethod_PATCH, sm.HttpMethod_DELETE, sm.HttpMethod_GET} {
		t.Run(m.String(), func(t *testing.T) {
			before := len(srv.requests())

			o := probeCheck(t, checkOf(&sm.MultiHttpEntry{Request: &sm.MultiHttpEntryRequest{
				Method: m, Url: srv.URL, Body: &sm.HttpRequestBody{ContentType: "text/plain"},
			}}))
			require.True(t, o.ok, o.logs.msgs())

			r := srv.requests()[before]
			require.Equal(t, []string{"text/plain"}, r.header.Values("Content-Type"))
			require.Zero(t, r.contentLength, "not chunked")
			require.Empty(t, r.body)

			if m == sm.HttpMethod_DELETE || m == sm.HttpMethod_GET {
				require.NotContains(t, r.header, "Content-Length")
			} else {
				require.Equal(t, []string{"0"}, r.header.Values("Content-Length"))
			}
		})
	}
}

// TestResponseBody covers the body limits and failures that the scenarios cannot compare with
// k6: the cap on the decoded body, the decoder limits and a body that stops coming.
func TestResponseBody(t *testing.T) {
	gz := func(b []byte, times int) []byte {
		for range times {
			var buf bytes.Buffer

			w := gzip.NewWriter(&buf)
			_, _ = w.Write(b)
			require.NoError(t, w.Close())

			b = buf.Bytes()
		}

		return b
	}

	gzips := func(n int) string { return strings.Join(slices.Repeat([]string{"gzip"}, n), ", ") }

	var wide bytes.Buffer // a zstd frame that asks for a 16 MiB window; the encoder needs 9 MiB of input for it

	zw, err := zstd.NewWriter(&wide, zstd.WithWindowSize(16<<20), zstd.WithSingleSegment(false))
	require.NoError(t, err)

	_, _ = zw.Write(make([]byte, 9<<20))
	require.NoError(t, zw.Close())

	for name, tc := range map[string]struct {
		encoding string
		body     []byte
		slow     bool   // only the first byte comes, and the rest never does
		reset    bool   // half the body comes, then the connection is reset
		code     int    // the request error code, 0 for none
		err      string // a part of the request error text
	}{
		"body at the cap":           {body: bytes.Repeat([]byte("x"), 10<<20)},
		"body over the cap":         {body: bytes.Repeat([]byte("x"), 10<<20+1), code: 1000},
		"decoded body over the cap": {encoding: "gzip", body: gz(make([]byte, 10<<20+1), 1), code: 1000},
		"five codings":              {encoding: gzips(5), body: gz([]byte("ok"), 5)},
		"six codings":               {encoding: gzips(6), body: gz([]byte("ok"), 6), code: 1701},
		"zstd window over 8 MiB":    {encoding: "zstd", body: wide.Bytes(), code: 1701},
		"slow body":                 {body: []byte("ok"), slow: true, code: 1050},
		"slow gzip body":            {encoding: "gzip", body: gz([]byte("ok"), 1), slow: true, code: 1050},
		"reset in a gzip body":      {encoding: "gzip", body: gz([]byte("ok"), 1), reset: true, code: 1220, err: "connection reset by peer"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
				if tc.encoding != "" {
					w.Header().Set("Content-Encoding", tc.encoding)
				}

				if tc.reset {
					w.Header().Set("Content-Length", strconv.Itoa(len(tc.body)))
					_, _ = w.Write(tc.body[:len(tc.body)/2])
					w.(http.Flusher).Flush()
					time.Sleep(10 * time.Millisecond) // a reset before the client reads the headers fails the request, not the body

					c, _, err := http.NewResponseController(w).Hijack()
					if err != nil {
						return // the code check below fails
					}

					_ = c.(*net.TCPConn).SetLinger(0) // close sends a reset, not a FIN
					_ = c.Close()

					return
				}

				if !tc.slow || r.URL.Path == "/next" {
					_, _ = w.Write(tc.body)
					return
				}

				_, _ = w.Write(tc.body[:1])
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			})

			ctx, cancel := testhelper.Context(context.Background(), t)
			t.Cleanup(cancel)

			p, err := native.NewProber(ctx, checkOf(get(srv.URL+"/"), get(srv.URL+"/next")), zerolog.Nop(), http.Header{}, native.Network{})
			require.NoError(t, err)

			if tc.slow {
				p.SetRequestTimeout(100 * time.Millisecond) // a 10 MiB body takes longer than this on a busy runner
			}

			o := runProbe(ctx, t, p)
			ev := o.logs.event("Request error")

			if tc.code == 0 {
				require.True(t, o.ok, ev)
				require.Equal(t, []string{"/", "/next"}, srv.paths())

				return
			}

			require.False(t, o.ok)
			require.NotNil(t, ev, o.logs.msgs())
			require.Equal(t, tc.code, ev["code"], ev["error"])
			require.Contains(t, ev["error"], tc.err)

			if tc.reset {
				require.NotContains(t, ev["error"], "decompress", "a broken connection is not a decode failure")
			}

			require.Equal(t, []string{"/"}, srv.paths(), "the run stops at the request error")
		})
	}
}
