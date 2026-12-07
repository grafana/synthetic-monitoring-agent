package native

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
)

// Network is the network policy of the probe host, the same for every run.
type Network struct {
	// BlockedNets are the blocked IP ranges. A dial to an address in one of them, or a proxied
	// request to an IP address in one of them, fails the request with code 1110.
	BlockedNets []netip.Prefix
	// Proxy chooses the proxy of a request. Private probes pass http.ProxyFromEnvironment;
	// nil sends every request direct, as public probes must.
	Proxy func(*http.Request) (*url.URL, error)
}

const blockedHost = "*.cluster.local"

type lookupFunc func(ctx context.Context, host string) ([]netip.Addr, error)

func systemLookup(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// blockedError is a dial to a blocked host name (code 1111) or IP address (code 1110).
type blockedError struct {
	code int
	msg  string
}

func (e *blockedError) Error() string { return e.msg }

// dialer opens the connections of one run. Each connection goes to one address, and that is
// the address the blocked ranges are checked against, so a name that resolves to a blocked
// address cannot get past the check. It counts the bytes of every connection it opens.
type dialer struct {
	blocked []netip.Prefix
	lookup  lookupFunc
	logger  zerolog.Logger // the operator log

	sent, received atomic.Int64
}

func newDialer(blocked []netip.Prefix, lookup lookupFunc) *dialer {
	if lookup == nil {
		lookup = systemLookup
	}

	return &dialer{blocked: blocked, lookup: lookup}
}

// DialContext dials addr, a host and a port, as the transport gives it.
func (d *dialer) DialContext(ctx context.Context, network, addr string) (_ net.Conn, err error) {
	// net/http dials on a goroutine of its own, which the recover of the run does not cover.
	defer func() {
		if v := recover(); v != nil {
			logPanic(d.logger, v)

			err = errInternal
		}
	}()

	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}

	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil {
		return nil, fmt.Errorf("invalid port %q", portText)
	}

	ip, err := d.resolve(ctx, network, host)
	if err != nil {
		return nil, err
	}

	// One address, so the whole connection timeout goes to it and nothing falls back to another.
	conn, err := (&net.Dialer{Timeout: 30 * time.Second}).DialContext(ctx, network, netip.AddrPortFrom(ip, uint16(port)).String())
	if err != nil {
		return nil, err
	}

	return &countingConn{Conn: conn, d: d}, nil
}

// resolve gives the address to dial for host: the host itself when it is an IP address,
// otherwise one resolved address at random, IPv4 when the name has one.
func (d *dialer) resolve(ctx context.Context, network, host string) (netip.Addr, error) {
	if err := d.check(host); err != nil {
		return netip.Addr{}, err
	}

	if ip, err := netip.ParseAddr(host); err == nil {
		return ip, nil
	}

	addrs, err := d.addrs(ctx, host)
	if err != nil {
		return netip.Addr{}, &net.OpError{Op: "dial", Net: network, Err: err} // the text net.Dialer gives
	}

	ip := pick(addrs)

	return ip, d.checkIP(ip)
}

// check fails a blocked host as the request gives it: a name by the blocked pattern, an IP
// address by the blocked ranges.
func (d *dialer) check(host string) error {
	if ip, err := netip.ParseAddr(host); err == nil {
		return d.checkIP(ip)
	}

	name := strings.ToLower(strings.TrimRight(host, "."))

	for _, ip := range ipv4Readings(name) {
		if err := d.checkIP(ip); err != nil {
			return err
		}
	}

	if strings.HasSuffix(name, blockedHost[1:]) {
		return &blockedError{1111, fmt.Sprintf("hostname (%s) is in a blocked pattern (%s)", host, blockedHost)}
	}

	return nil
}

// ipv4Readings gives the IPv4 addresses that host can name: its reading by the URL parser,
// where a leading 0 is octal as in inet_aton, and its reading as four decimal parts.
func ipv4Readings(host string) []netip.Addr {
	var out []netip.Addr

	if s, err := ipv4(host); err == nil {
		if ip, err := netip.ParseAddr(s); err == nil {
			out = append(out, ip)
		}
	}

	var b [4]byte

	parts := strings.Split(host, ".")
	for i, p := range parts {
		n, err := strconv.ParseUint(p, 10, 8)
		if err != nil || len(parts) != 4 {
			return out
		}

		b[i] = byte(n)
	}

	return append(out, netip.AddrFrom4(b))
}

func (d *dialer) checkIP(ip netip.Addr) error {
	// Contains never matches an IPv4-mapped IPv6 address to an IPv4 range, or a zoned address.
	plain := ip.WithZone("").Unmap()
	for _, p := range d.blocked {
		if p.Contains(plain) || p.Contains(netip.AddrFrom16(plain.As16())) {
			return &blockedError{1110, fmt.Sprintf("IP (%s) is in a blacklisted range (%s)", plain, p.Masked())}
		}
	}

	return nil
}

// proxy wraps next, the proxy choice of a request, so that a request to a blocked target fails
// before it goes to its proxy, as a direct request fails before its dial.
func (d *dialer) proxy(next func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	if next == nil {
		return nil
	}

	return func(req *http.Request) (*url.URL, error) {
		u, err := next(req)
		if err != nil || u == nil {
			return u, err
		}

		hosts := []string{req.URL.Hostname()}
		if req.URL.Scheme == "http" {
			// The request line to the proxy names the Host header; a tunnel names the URL host.
			hosts = append(hosts, (&url.URL{Host: req.Host}).Hostname())
		}

		// The proxy resolves a name itself, so a proxied name is checked by its pattern only.
		for _, h := range hosts {
			if err := d.check(h); err != nil {
				return nil, err
			}
		}

		return u, nil
	}
}

func (d *dialer) addrs(ctx context.Context, host string) ([]netip.Addr, error) {
	addrs, err := d.lookup(ctx, host)
	if err != nil {
		return nil, err
	}

	if len(addrs) == 0 {
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}

	return addrs, nil
}

func pick(addrs []netip.Addr) netip.Addr {
	var v4 []netip.Addr

	for _, a := range addrs {
		if a.Unmap().Is4() {
			v4 = append(v4, a.Unmap())
		}
	}

	if len(v4) > 0 {
		addrs = v4
	}

	return addrs[rand.IntN(len(addrs))]
}

// countingConn counts the bytes of a connection, TLS records included. It embeds the
// interface, so no ReadFrom or WriteTo of the concrete type bypasses the counts.
type countingConn struct {
	net.Conn
	d *dialer
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.d.received.Add(int64(n))

	return n, err
}

// Write counts p before it writes it: the response can reach the run, which reads the counts,
// before the write call of the transport returns.
func (c *countingConn) Write(p []byte) (int, error) {
	c.d.sent.Add(int64(len(p)))
	n, err := c.Conn.Write(p)
	c.d.sent.Add(int64(n - len(p))) // takes back what a short write did not send

	return n, err
}
