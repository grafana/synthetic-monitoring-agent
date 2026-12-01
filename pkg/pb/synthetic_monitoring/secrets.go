package synthetic_monitoring

import (
	"bytes"
	"iter"
	"regexp"
	"slices"

	"github.com/Masterminds/semver/v3"
	"github.com/tdewolff/parse/v2"
	"github.com/tdewolff/parse/v2/js"
)

// The API and the agent both need to know whether a check needs a secret
// before it can run, so the answer lives here, in the package they share.

// k6SecretsModule is the module a script loads to read secrets.
const k6SecretsModule = `k6/secrets`

// secretRefRegex matches ${secrets.name}, the way a check points at a secret.
//
// The name is matched loosely on purpose. ${secrets.My_Token} cannot resolve,
// but whoever wrote it wanted a secret, so it still counts as one.
var secretRefRegex = regexp.MustCompile(`\$\{secrets\.([^}]*)\}`)

// ReferencesSecrets reports whether the check points at a secret that has to be
// resolved before it can run.
//
// For protocol checks the answer is exact: a reference is a fixed piece of text
// in a known field. For script checks it is a best guess, because a script can
// build the module name while it runs.
//
// The guess errs towards yes. Saying yes when the answer was no only limits
// which probes may run the check. Saying no when the answer was yes sends the
// unresolved text to the customer's target, so the check fails to log in and
// nothing explains why.
func (c Check) ReferencesSecrets() bool {
	return c.Settings.ReferencesSecrets()
}

// ReferencesSecrets reports whether the check points at a secret. See
// Check.ReferencesSecrets.
func (c AdHocCheck) ReferencesSecrets() bool {
	return c.Settings.ReferencesSecrets()
}

// SecretFields yields each field of the check that points at a secret. See
// CheckSettings.SecretFields.
func (c Check) SecretFields() iter.Seq[SecretField] {
	return c.Settings.SecretFields()
}

// SecretFields yields each field of the check that points at a secret. See
// CheckSettings.SecretFields.
func (c AdHocCheck) SecretFields() iter.Seq[SecretField] {
	return c.Settings.SecretFields()
}

// SecretField names a settings field that can hold a secret reference. The
// values are stable. SecretFieldMinAgentVersions maps each one to the first
// agent version that resolves it.
type SecretField string

// Values name fields in the schema and never carry a list index, because
// whether a probe resolves secrets depends only on the field.
const (
	SecretFieldHttpBearerToken       SecretField = "http.bearerToken"
	SecretFieldHttpBasicAuthUsername SecretField = "http.basicAuth.username"
	SecretFieldHttpBasicAuthPassword SecretField = "http.basicAuth.password"
	SecretFieldHttpTLSCACert         SecretField = "http.tlsConfig.caCert"
	SecretFieldHttpTLSClientCert     SecretField = "http.tlsConfig.clientCert"
	SecretFieldHttpTLSClientKey      SecretField = "http.tlsConfig.clientKey"
	SecretFieldHttpHeaders           SecretField = "http.headers"
	SecretFieldScriptedScript        SecretField = "scripted.script"
	SecretFieldBrowserScript         SecretField = "browser.script"
	SecretFieldTcpQueryResponseSend  SecretField = "tcp.queryResponse.send"
	SecretFieldTcpTLSCACert          SecretField = "tcp.tlsConfig.caCert"
	SecretFieldTcpTLSClientCert      SecretField = "tcp.tlsConfig.clientCert"
	SecretFieldTcpTLSClientKey       SecretField = "tcp.tlsConfig.clientKey"
	SecretFieldGrpcTLSCACert         SecretField = "grpc.tlsConfig.caCert"
	SecretFieldGrpcTLSClientCert     SecretField = "grpc.tlsConfig.clientCert"
	SecretFieldGrpcTLSClientKey      SecretField = "grpc.tlsConfig.clientKey"

	// SecretFieldUnknown is reported for a check type nobody has classified
	// yet. Callers should not match it to any probe.
	SecretFieldUnknown SecretField = "unknown"
)

// SecretFieldMinAgentVersions maps each secret field to the first agent
// version that resolves it. A nil version means any agent can run the check.
// Callers must reject a field with no entry, including SecretFieldUnknown.
//
// The table is temporary. It goes away once agent v1.0 is the oldest supported
// version.
var SecretFieldMinAgentVersions = map[SecretField]*semver.Version{
	SecretFieldHttpBearerToken:       v046,
	SecretFieldHttpBasicAuthPassword: v046,
	SecretFieldHttpTLSCACert:         v046,
	SecretFieldHttpTLSClientCert:     v046,
	SecretFieldHttpTLSClientKey:      v046,
	SecretFieldHttpHeaders:           v072,
	SecretFieldHttpBasicAuthUsername: v072,
	SecretFieldTcpQueryResponseSend:  v072,
	SecretFieldTcpTLSCACert:          v072,
	SecretFieldTcpTLSClientCert:      v072,
	SecretFieldTcpTLSClientKey:       v072,
	SecretFieldGrpcTLSCACert:         v072,
	SecretFieldGrpcTLSClientCert:     v072,
	SecretFieldGrpcTLSClientKey:      v072,

	// k6 resolves these while the script runs, so the agent version doesn't matter.
	SecretFieldScriptedScript: nil,
	SecretFieldBrowserScript:  nil,
}

var (
	v046 = semver.MustParse("v0.46.0")
	v072 = semver.MustParse("v0.72.0")
)

// ReferencesSecrets reports whether these settings point at a secret. See
// Check.ReferencesSecrets.
func (s CheckSettings) ReferencesSecrets() bool {
	for range s.SecretFields() {
		return true
	}

	return false
}

// SecretFields yields each field that points at a secret, once, in a fixed
// order. Use slices.Collect to get a slice.
func (s CheckSettings) SecretFields() iter.Seq[SecretField] {
	return func(yield func(SecretField) bool) {
		checkType, found := s.checkType()
		if !found {
			// Nothing is set, which is what a check being deleted looks like.
			return
		}

		switch checkType {
		case CheckTypeHttp:
			s.Http.secretFields(yield)

		case CheckTypeScripted:
			if scriptReferencesSecrets(s.Scripted.Script) {
				yield(SecretFieldScriptedScript)
			}

		case CheckTypeBrowser:
			if scriptReferencesSecrets(s.Browser.Script) {
				yield(SecretFieldBrowserScript)
			}

		case CheckTypeGrpc:
			s.Grpc.secretFields(yield)

		case CheckTypeTcp:
			s.Tcp.secretFields(yield)

		case CheckTypeDns, CheckTypePing, CheckTypeTraceroute:
			// None of these has a field that takes a secret.

		case CheckTypeMultiHttp:
			// Multihttp has credential fields, but nothing resolves secrets in them yet.

		default:
			yield(SecretFieldUnknown)
		}
	}
}

// secretFields yields each secret field that holds a reference.
func (h *HttpSettings) secretFields(yield func(SecretField) bool) {
	if h == nil {
		return
	}

	if secretRefRegex.MatchString(h.BearerToken) && !yield(SecretFieldHttpBearerToken) {
		return
	}

	if h.BasicAuth != nil && secretRefRegex.MatchString(h.BasicAuth.Username) && !yield(SecretFieldHttpBasicAuthUsername) {
		return
	}

	if h.BasicAuth != nil && secretRefRegex.MatchString(h.BasicAuth.Password) && !yield(SecretFieldHttpBasicAuthPassword) {
		return
	}

	if !h.TlsConfig.secretFields(yield, SecretFieldHttpTLSCACert, SecretFieldHttpTLSClientCert, SecretFieldHttpTLSClientKey) {
		return
	}

	if slices.ContainsFunc(h.Headers, headerValueReferencesSecrets) {
		yield(SecretFieldHttpHeaders)
	}
}

// secretFields yields each secret field that holds a reference. The sent text of every step is
// one field. The expected reply is matched against the server's reply and never resolved.
func (t *TcpSettings) secretFields(yield func(SecretField) bool) {
	if t == nil {
		return
	}

	sends := slices.ContainsFunc(t.QueryResponse, func(qr TCPQueryResponse) bool {
		return secretRefRegex.Match(qr.Send)
	})

	if sends && !yield(SecretFieldTcpQueryResponseSend) {
		return
	}

	t.TlsConfig.secretFields(yield, SecretFieldTcpTLSCACert, SecretFieldTcpTLSClientCert, SecretFieldTcpTLSClientKey)
}

// secretFields yields each secret field that holds a reference.
func (g *GrpcSettings) secretFields(yield func(SecretField) bool) {
	if g == nil {
		return
	}

	g.TlsConfig.secretFields(yield, SecretFieldGrpcTLSCACert, SecretFieldGrpcTLSClientCert, SecretFieldGrpcTLSClientKey)
}

// ReferencesSecrets reports whether the CA cert, client cert or client key points at a secret.
func (t *TLSConfig) ReferencesSecrets() bool {
	return t != nil && (secretRefRegex.Match(t.CACert) || secretRefRegex.Match(t.ClientCert) || secretRefRegex.Match(t.ClientKey))
}

// secretFields yields ca, cert and key, in that order, for each of the CA cert, client cert and
// client key that holds a reference. It reports false when yield asked to stop.
func (t *TLSConfig) secretFields(yield func(SecretField) bool, ca, cert, key SecretField) bool {
	if t == nil {
		return true
	}

	tlsFields := [...]struct {
		field SecretField
		value []byte
	}{
		{ca, t.CACert},
		{cert, t.ClientCert},
		{key, t.ClientKey},
	}

	for _, f := range tlsFields {
		if secretRefRegex.Match(f.value) && !yield(f.field) {
			return false
		}
	}

	return true
}

// headerValueReferencesSecrets reports whether the value of a "Name: value"
// header points at a secret. The name is left out.
func headerValueReferencesSecrets(header string) bool {
	_, value := SplitHeader(header)

	return secretRefRegex.MatchString(value)
}

// scriptReferencesSecrets reports whether the script names the secrets module.
//
// The script is parsed because a module can be loaded in several ways, and
// only the first two below are import statements:
//
//	import secrets from 'k6/secrets'
//	import * as s from 'k6/secrets'
//	const s = await import('k6/secrets')
//	let anything = require('k6/secrets')
//
// A pattern over import statements misses the other two. Parsing finds all
// four and skips a mention inside a comment with no extra rule. It also reads
// a regular expression literal such as /['"]/ correctly. A simpler scan takes
// the quote inside it for the start of a string and misreads everything after
// it.
//
// Parsing cannot see a name built while the script runs, as in
// require('k6' + '/secrets').
func scriptReferencesSecrets(script []byte) bool {
	// The name has to appear somewhere for the module to be loaded, so a script
	// that never mentions it needs no parsing. That is nearly every script.
	if !bytes.Contains(script, []byte(k6SecretsModule)) {
		return false
	}

	ast, err := js.Parse(parse.NewInputBytes(script), js.Options{})
	if err != nil {
		// The script mentions the module but does not parse, so it may still load the module.
		return true
	}

	var v secretsVisitor

	js.Walk(&v, ast)

	return v.found
}

// secretsVisitor walks a parsed script looking for the module name. It can turn
// up in three places: an import statement, a plain string, or a string written
// with backticks.
type secretsVisitor struct {
	found bool
}

func (v *secretsVisitor) Enter(n js.INode) js.IVisitor {
	if v.found {
		return nil
	}

	needle := []byte(k6SecretsModule)

	switch node := n.(type) {
	case *js.ImportStmt:
		v.found = bytes.Contains(node.Module, needle)

	case *js.LiteralExpr:
		v.found = node.TokenType == js.StringToken && bytes.Contains(node.Data, needle)

	case *js.TemplateExpr:
		v.found = bytes.Contains(node.Tail, needle) ||
			slices.ContainsFunc(node.List, func(part js.TemplatePart) bool {
				return bytes.Contains(part.Value, needle)
			})
	}

	if v.found {
		return nil
	}

	return v
}

func (v *secretsVisitor) Exit(js.INode) {}
