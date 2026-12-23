# Multihttp scenarios

Each file is one multihttp check, the replies of a local fake server, and what a
run must produce. `TestScenarios` in `../../scenario_test.go` runs every file
against the native prober and each k6 binary in `dist/`.

Each file covers one multihttp check shape, set by the code paths a check takes
rather than by what it monitors:

- whether there is one step or several;
- whether a request has a body or query fields;
- which assertion kinds it uses;
- which variable kinds it saves;
- where a saved value is used again: URL, header, query field, body, assertion
  value, or the whole URL;
- whether a step asks for a compressed reply;
- where a run stops: a failed assertion, a saved value that matched nothing, or
  a reply that a variable cannot read.

Shapes that differ only in method, host, step count or values share a file. Each
file was written by hand and adds the request details that matter to its shape,
such as a Host or Content-Type header, a URL with escapes, or a JSONPath without
the leading `$`. Every value is invented, and every request goes to the fake
server.

## Format

- `settings` is the check's multihttp settings as the API encodes them.
  Assertions live under `checks`, enums are numbers (only `method` is a string),
  and body payloads are base64.
- `timeout` is the check timeout in milliseconds, 10000 when absent.
- `basicMetrics` turns on the basic metrics option of the check.
- `routes` maps `METHOD /path` (the decoded path) to a reply: `status`,
  `headers`, `body`, `base64` (body bytes sent as is, such as an encoded body,
  in place of `body`), `gzip`, `delay` in milliseconds, and `abort`, which
  resets the HTTP/2 stream or closes the connection with no reply. A request with no
  route gets a 404.
- `expect` lists the overall result, the assertion pass and fail totals, and the
  requests the server must see, in order. Each request can list header, query
  and body parts it must contain, `rawQuery`, the exact query text as sent, and
  `proto`, the protocol the server received, such as `HTTP/2.0`. Every request
  must come on a new connection and, as every host is an IP address, without a
  TLS server name.
  `Transfer-Encoding` counts as a request header here, although net/http takes
  it out of the header. `expect` describes the newest k6.
- `expectNative` replaces `expect` for the native prober, where native differs
  from k6 on purpose.
- `{{base}}` and `{{alt}}` stand for the fake server and a second address of it,
  `{{tls}}` for it over TLS, and `{{h2}}` over TLS with HTTP/2. The TLS servers
  have a certificate for 127.0.0.1 that the probe trusts, except for these:
  `{{tls-alt}}` listens on 127.0.0.2, which the certificate does not name,
  `{{tls-unknown}}` has a certificate that no trust store holds, and `{{tls11}}`
  offers only TLS 1.0 and 1.1. `{{https-base}}` is the plain server with an
  `https` URL. On macOS the TLS scenarios skip, as Go ignores `SSL_CERT_FILE`,
  and so do the `{{alt}}` ones, as lo0 has no 127.0.0.2 by default.

Unknown keys fail the file, and `settings` must pass validation.

Besides `expect`, each run's published metrics and logs are compared with
those of the newest k6. A difference passes only through an entry in
`expectedDiffs` in `scenario_test.go`. An entry for one scenario fails once its
difference is gone; an entry for every scenario (`*`) does not. An entry for
every field (`*`) waives this comparison, not `expect`.

## Adding and running a scenario

Add a kebab-case `<name>.json` here, then run it on Linux, after `make sm-k6-native`
has put the k6 binaries in `dist/`. On macOS the k6 runs skip, so only native runs:

```sh
go test -run 'TestScenarios/<name>' ./internal/prober/multihttp/
```
