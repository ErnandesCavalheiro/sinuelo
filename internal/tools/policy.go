package tools

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Names of the worker settings that bound what an HTTP tool may do.
const (
	ToolEnvVar      = "SINUELO_TOOL_ENV"
	AllowedHostsVar = "SINUELO_TOOL_ALLOWED_HOSTS"
)

// Policy is the operator's limits on HTTP tools. Agents are written by API
// clients and tools are called by the worker, so anything the worker can reach
// or read has to be granted here, never by the agent's configuration.
//
// The zero value of the configuration (see ParsePolicy) lets tools read no
// environment variable and call any host except link-local and cloud metadata
// addresses.
type Policy struct {
	env     map[string][]hostRule // variable -> hosts it may be sent to
	allowed []hostRule            // nil: any host that is not blocked

	proxy           func(*http.Request) (*url.URL, error)
	direct, proxied *http.Client
}

// hostRule matches one host, on one port or (port "") on any.
type hostRule struct{ host, port string }

func (r hostRule) matches(host, port string) bool {
	return r.host == host && (r.port == "" || r.port == port)
}

var (
	envName  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	hostName = regexp.MustCompile(`^[a-z0-9_-]+(\.[a-z0-9_-]+)*\.?$`)
)

// ParsePolicy reads the two settings. toolEnv is a comma-separated list of
// NAME=host or NAME=host:port (repeat a name for several hosts); allowedHosts
// is a comma-separated list of host or host:port. Both may be empty.
func ParsePolicy(toolEnv, allowedHosts string) (*Policy, error) {
	p := newPolicy()
	for _, item := range splitList(toolEnv) {
		name, host, ok := strings.Cut(item, "=")
		name = strings.TrimSpace(name)
		if !ok || !envName.MatchString(name) {
			// The item is not echoed: someone may have put a secret there.
			return nil, fmt.Errorf("%s: each entry must be NAME=host or NAME=host:port, separated by commas", ToolEnvVar)
		}
		rule, err := parseHostRule(strings.TrimSpace(host))
		if err != nil {
			return nil, fmt.Errorf("%s: variable %s: %w", ToolEnvVar, name, err)
		}
		p.env[name] = append(p.env[name], rule)
	}
	if strings.TrimSpace(allowedHosts) != "" {
		for _, item := range splitList(allowedHosts) {
			rule, err := parseHostRule(item)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", AllowedHostsVar, err)
			}
			p.allowed = append(p.allowed, rule)
		}
		if len(p.allowed) == 0 {
			return nil, fmt.Errorf("%s: no hosts listed; unset it to allow any host", AllowedHostsVar)
		}
	}
	return p, nil
}

func splitList(s string) []string {
	var out []string
	for _, item := range strings.Split(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func parseHostRule(s string) (hostRule, error) {
	invalid := errors.New("invalid host: want host or host:port, with no scheme, path or wildcard")
	host, port := s, ""
	if h, p, err := net.SplitHostPort(s); err == nil {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != p {
			return hostRule{}, invalid
		}
		host, port = h, p
	} else if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		host = s[1 : len(s)-1]
	}
	host = normalizeHost(host)
	if _, err := netip.ParseAddr(host); err != nil && !hostName.MatchString(host) {
		return hostRule{}, invalid
	}
	return hostRule{host, port}, nil
}

// normalizeHost makes two spellings of a host compare equal: case, and the
// many ways to write an IPv6 address.
func normalizeHost(h string) string {
	if a, err := netip.ParseAddr(h); err == nil {
		return a.String()
	}
	return strings.ToLower(h)
}

// target is the host and port a URL connects to.
func target(u *url.URL) (host, port string) {
	port = u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	return normalizeHost(u.Hostname()), port
}

func allows(rules []hostRule, host, port string) bool {
	return slices.ContainsFunc(rules, func(r hostRule) bool { return r.matches(host, port) })
}

// readEnv returns the value of a variable that a header asks to send to
// host:port. Errors name the variable and never carry its value.
func (p *Policy) readEnv(header, name, host, port string) (string, error) {
	if !allows(p.env[name], host, port) {
		return "", fmt.Errorf("tool header %q reads environment variable %q, which %s does not allow to be sent to %s; the request was not sent",
			header, name, ToolEnvVar, net.JoinHostPort(host, port))
	}
	v := os.Getenv(name)
	if v == "" {
		return "", fmt.Errorf("tool header %q reads environment variable %q, which %s allows but is not set on the worker; the request was not sent",
			header, name, ToolEnvVar)
	}
	if strings.ContainsAny(v, "\r\n\x00") {
		return "", fmt.Errorf("tool header %q: environment variable %q holds characters that an HTTP header cannot carry (a trailing newline?); the request was not sent",
			header, name)
	}
	return v, nil
}

// ---- destinations that are never allowed ----

var metadataAddrs = []netip.Addr{
	netip.MustParseAddr("fd00:ec2::254"),   // AWS instance metadata over IPv6
	netip.MustParseAddr("fd00:ec2::23"),    // AWS pod identity credentials over IPv6
	netip.MustParseAddr("100.100.100.200"), // Alibaba Cloud metadata
}

var (
	nat64     = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour = netip.MustParsePrefix("2002::/16")
)

// blockedAddr reports whether a is link-local or a cloud metadata address,
// including when it is written inside an IPv6 address.
func blockedAddr(a netip.Addr) bool {
	a = a.WithZone("").Unmap() // a zone would make every comparison fail
	if a.IsLinkLocalUnicast() || slices.Contains(metadataAddrs, a) {
		return true
	}
	b := a.As16()
	switch {
	case nat64.Contains(a):
		return blockedAddr(netip.AddrFrom4([4]byte(b[12:16])))
	case sixToFour.Contains(a):
		return blockedAddr(netip.AddrFrom4([4]byte(b[2:6])))
	}
	return false
}

var errBlockedAddr = errors.New("link-local and cloud metadata addresses are never allowed as tool destinations")

// guardDial runs after name resolution, with the address about to be
// connected, so a name that changes its answer (DNS rebinding) is still caught.
func guardDial(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("%w (unreadable address %q)", errBlockedAddr, address)
	}
	if blockedAddr(ap.Addr()) {
		return fmt.Errorf("%w (%s)", errBlockedAddr, ap.Addr())
	}
	return nil
}

// checkProxied is the best that can be done when an HTTP proxy connects for
// us: the dialer only sees the proxy, so look at the name before handing it
// over. The proxy resolves it again, so the proxy has to enforce this too.
func checkProxied(ctx context.Context, host string) error {
	if a, err := netip.ParseAddr(host); err == nil {
		if blockedAddr(a) {
			return fmt.Errorf("%w (%s)", errBlockedAddr, a)
		}
		return nil
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil // only the proxy may be able to resolve it
	}
	for _, a := range addrs {
		if blockedAddr(a) {
			return fmt.Errorf("%w (%s resolves to %s)", errBlockedAddr, host, a.Unmap())
		}
	}
	return nil
}

func newPolicy() *Policy {
	p := &Policy{env: map[string][]hostRule{}, proxy: http.ProxyFromEnvironment}

	direct := http.DefaultTransport.(*http.Transport).Clone()
	direct.Proxy = nil
	direct.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: guardDial}).DialContext

	// The proxy's own address is the operator's choice, so it is not guarded.
	proxied := http.DefaultTransport.(*http.Transport).Clone()
	proxied.Proxy = func(r *http.Request) (*url.URL, error) { return p.proxy(r) }

	// A redirect would take the headers, secrets included, to a host that no
	// check has seen.
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	p.direct = &http.Client{Transport: direct, CheckRedirect: noRedirect}
	p.proxied = &http.Client{Transport: proxied, CheckRedirect: noRedirect}
	return p
}

// client checks the destination and picks the client that reaches it.
func (p *Policy) client(req *http.Request) (*http.Client, error) {
	host, port := target(req.URL)
	if p.allowed != nil && !allows(p.allowed, host, port) {
		return nil, fmt.Errorf("tool host %s is not listed in %s; the request was not sent", net.JoinHostPort(host, port), AllowedHostsVar)
	}
	via, err := p.proxy(req)
	if err != nil {
		return nil, fmt.Errorf("proxy configuration: %w", err)
	}
	if via == nil {
		return p.direct, nil
	}
	if err := checkProxied(req.Context(), host); err != nil {
		return nil, fmt.Errorf("%w; the request was not sent", err)
	}
	return p.proxied, nil
}
