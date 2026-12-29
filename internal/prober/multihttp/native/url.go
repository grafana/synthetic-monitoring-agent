package native

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/idna"
)

// formEncode is the application/x-www-form-urlencoded byte serializer of the WHATWG URL
// Standard: only ASCII alphanumerics and *-._ stay, a space becomes +.
func formEncode(s string) string {
	var b strings.Builder

	for _, c := range []byte(s) {
		switch {
		case c == ' ':
			b.WriteByte('+')
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '*', c == '-', c == '.', c == '_':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}

	return b.String()
}

var escapeRuns = [...]*regexp.Regexp{
	regexp.MustCompile(`(%[0-9A-Fa-f]{2}){1}`),
	regexp.MustCompile(`(%[0-9A-Fa-f]{2}){2}`),
	regexp.MustCompile(`(%[0-9A-Fa-f]{2}){3}`),
	regexp.MustCompile(`(%[0-9A-Fa-f]{2}){4}`),
}

// formDecode decodes a name or a value of a query as the URLSearchParams of k6 (core-js) does: +
// is a space, and an escape that is not part of valid UTF-8 stays as text, so %zz and %FF are
// kept. It decodes runs of 4 escapes first, then of 3, 2 and 1.
func formDecode(s string) string {
	s = strings.ReplaceAll(s, "+", " ")

	if d, err := url.PathUnescape(s); err == nil && utf8.ValidString(d) {
		return d
	}

	for i := len(escapeRuns) - 1; i >= 0; i-- {
		s = escapeRuns[i].ReplaceAllStringFunc(s, func(run string) string {
			if d, _ := url.PathUnescape(run); utf8.ValidString(d) {
				return d
			}

			return run
		})
	}

	return s
}

// whatwgIDNA is UTS 46 with the WHATWG flags: no STD3 rules (a_b.example stays valid) and no
// hyphen checks.
var whatwgIDNA = idna.New(idna.MapForLookup(), idna.StrictDomainName(false), idna.CheckHyphens(false), idna.BidiRule(), idna.Transitional(false))

// shortcut: not a full WHATWG parser, only the rules that k6 runs showed. k6 (core-js) follows an
// older WHATWG version, for IPv4 forms among others; port its parser if every input must parse
// as on k6.
func normalizeURL(raw string) (*url.URL, error) {
	s := strings.TrimFunc(raw, func(r rune) bool { return r <= ' ' })
	s = strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(s)

	// Backslash is a slash before the query in special schemes.
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = strings.ReplaceAll(s[:i], `\`, "/") + s[i:]
	} else {
		s = strings.ReplaceAll(s, `\`, "/")
	}

	// Any number of slashes can follow a special scheme: http:h, http:/h and http:///h all name h.
	if scheme, rest, ok := strings.Cut(s, ":"); ok && (strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https")) {
		s = scheme + "://" + strings.TrimLeft(rest, "/")
	}

	u, err := url.Parse(s)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" {
		return nil, errInvalidURL
	}

	host, err := normalizeHost(u)
	if err != nil {
		return nil, err
	}

	u.Host = host

	u.RawQuery = percentEncode(u.RawQuery, `"#<>'`) // WHATWG special-query set; net/url keeps RawQuery as is

	// The path as written: url.URL decodes it, and a percent escape must stay as it is.
	var segs []string

	parts := strings.Split(strings.TrimPrefix(cmp.Or(u.RawPath, u.EscapedPath()), "/"), "/")
	for i, seg := range parts {
		last := i == len(parts)-1

		switch strings.ToLower(seg) {
		case "..", ".%2e", "%2e.", "%2e%2e":
			if len(segs) > 0 {
				segs = segs[:len(segs)-1]
			}

			if last {
				segs = append(segs, "")
			}
		case ".", "%2e":
			if last {
				segs = append(segs, "")
			}
		default:
			segs = append(segs, percentEncode(seg, "\"#<>?`{}|^"))
		}
	}

	u.RawPath = "/" + strings.Join(segs, "/")
	u.Path, _ = url.PathUnescape(u.RawPath) // url.Parse has checked the escapes

	return u, nil
}

// normalizeHost gives the host and port of u as WHATWG serialises them.
func normalizeHost(u *url.URL) (string, error) {
	host := strings.ToLower(u.Hostname())

	switch {
	case strings.Contains(host, ":"): // IPv6 literal, in its compressed form
		a, err := netip.ParseAddr(host)
		if err != nil || a.Zone() != "" {
			return "", errInvalidURL
		}

		host = "[" + a.String() + "]"
	default:
		var err error
		if strings.ContainsFunc(host, func(r rune) bool { return r >= utf8.RuneSelf }) {
			if host, err = whatwgIDNA.ToASCII(host); err != nil {
				return "", errInvalidURL
			}
		}

		// An IPv4 address in any number form becomes an IP literal. No host is invalid, as on
		// WHATWG: u.Host is ":8080" for http://:8080, and IDNA maps some names to nothing.
		if host, err = ipv4(host); err != nil || host == "" || !httpguts.ValidHostHeader(host) {
			return "", errInvalidURL
		}
	}

	if p := u.Port(); p != "" && ((u.Scheme != "http" || p != "80") && (u.Scheme != "https" || p != "443")) {
		n, err := strconv.Atoi(p)
		if err != nil || n > 65535 {
			return "", errInvalidURL
		}

		host += ":" + strconv.Itoa(n)
	}

	return host, nil
}

// ipv4 gives the dotted form of host when it is an IPv4 address in a form that the IPv4 parser of
// k6 (core-js) accepts: 1 to 4 parts, each decimal, octal with a leading 0 or hex with 0x, the
// last one filling the bytes that remain. A host with a part that is no such number stays a name,
// and a number out of range makes the URL invalid.
func ipv4(host string) (string, error) {
	parts := strings.Split(host, ".")
	if len(parts) > 1 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}

	if len(parts) > 4 {
		return host, nil
	}

	nums := make([]uint64, len(parts))

	for i, p := range parts {
		n, ok := ipv4Number(p)
		if !ok {
			return host, nil
		}

		nums[i] = n
	}

	ip := nums[len(nums)-1]
	if ip >= 1<<(8*(5-len(nums))) || slices.ContainsFunc(nums[:len(nums)-1], func(n uint64) bool { return n > 255 }) {
		return "", errInvalidURL
	}

	for i, n := range nums[:len(nums)-1] {
		ip += n << (8 * (3 - i))
	}

	return netip.AddrFrom4([4]byte{byte(ip >> 24), byte(ip >> 16), byte(ip >> 8), byte(ip)}).String(), nil
}

func ipv4Number(p string) (uint64, bool) {
	if p == "" {
		return 0, false
	}

	base := 10

	switch {
	case len(p) > 1 && (p[:2] == "0x" || p[:2] == "0X"):
		p, base = p[2:], 16
	case len(p) > 1 && p[0] == '0':
		p, base = p[1:], 8
	}

	if p == "" {
		return 0, true
	}

	n, err := strconv.ParseUint(p, base, 64)
	if errors.Is(err, strconv.ErrRange) {
		return math.MaxUint64, true // a number, out of range
	}

	return n, err == nil
}

// percentEncode percent-encodes the C0 controls, space, the bytes from 0x7F and the bytes in set.
// The path set adds | and ^, which net/url would otherwise encode after it decodes every escape.
func percentEncode(s, set string) string {
	var b strings.Builder

	for _, c := range []byte(s) {
		if c <= ' ' || c >= 0x7f || strings.IndexByte(set, c) >= 0 {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}

	return b.String()
}
