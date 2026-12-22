package tools

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// endpoint counts requests and keeps the last one's headers.
type endpoint struct {
	*httptest.Server
	hits   atomic.Int32
	header atomic.Pointer[http.Header]
}

func newEndpoint(t *testing.T, handler http.HandlerFunc) *endpoint {
	e := &endpoint{}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.hits.Add(1)
		h := r.Header.Clone()
		e.header.Store(&h)
		if handler != nil {
			handler(w, r)
		}
	}))
	t.Cleanup(e.Close)
	return e
}

func (e *endpoint) addr() string { return e.Listener.Addr().String() }

func policy(t *testing.T, toolEnv, hosts string) *Policy {
	t.Helper()
	p, err := ParsePolicy(toolEnv, hosts)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func call(p *Policy, url string, headers map[string]string) (json.RawMessage, error) {
	x := Executor{Type: "http", URL: url, TimeoutMS: 5000, Headers: headers}
	return x.Execute(context.Background(), p, Call{Tool: "t", IdempotencyKey: "k"})
}

func wantKind(t *testing.T, err error, kind FailureKind, contains ...string) {
	t.Helper()
	var te *Error
	if !errors.As(err, &te) || te.Kind != kind {
		t.Fatalf("err = %#v, want kind %d", err, kind)
	}
	for _, s := range contains {
		if !strings.Contains(te.Message, s) {
			t.Fatalf("message %q lacks %q", te.Message, s)
		}
	}
}

const secret = "s3cr3t-value"

func TestUnboundVariableNeverReachesAServer(t *testing.T) {
	t.Setenv("TOOL_SECRET", secret)
	e := newEndpoint(t, nil)
	_, port, _ := net.SplitHostPort(e.addr())
	headers := map[string]string{"Authorization": "env:TOOL_SECRET"}
	for name, p := range map[string]*Policy{
		"nil policy":      nil,
		"empty":           policy(t, "", ""),
		"other variable":  policy(t, "OTHER=127.0.0.1", ""),
		"other host":      policy(t, "TOOL_SECRET=crm.internal", ""),
		"other port":      policy(t, "TOOL_SECRET=127.0.0.1:1", ""),
		"other spelling":  policy(t, "TOOL_SECRET=localhost:"+port, ""),
		"other case name": policy(t, "tool_secret=127.0.0.1", ""),
	} {
		_, err := call(p, e.URL, headers)
		wantKind(t, err, Permanent, "TOOL_SECRET", ToolEnvVar)
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("%s: error carries the value", name)
		}
		if n := e.hits.Load(); n != 0 {
			t.Fatalf("%s: the server received %d requests", name, n)
		}
	}
}

func TestBoundVariableIsSent(t *testing.T) {
	t.Setenv("TOOL_SECRET", secret)
	e := newEndpoint(t, nil)
	_, port, _ := net.SplitHostPort(e.addr())
	for _, toolEnv := range []string{
		"TOOL_SECRET=127.0.0.1",
		"TOOL_SECRET=" + e.addr(),
		"TOOL_SECRET=other.host, TOOL_SECRET=127.0.0.1",
		"TOOL_SECRET=LocalHost:" + port,
	} {
		url := e.URL
		if strings.Contains(toolEnv, "LocalHost") {
			url = "http://LOCALHOST:" + port
		}
		if _, err := call(policy(t, toolEnv, ""), url, map[string]string{"X-Token": "env:TOOL_SECRET", "X-Plain": "a"}); err != nil {
			t.Fatalf("%s: %v", toolEnv, err)
		}
		if h := *e.header.Load(); h.Get("X-Token") != secret || h.Get("X-Plain") != "a" {
			t.Fatalf("%s: headers = %v", toolEnv, h)
		}
	}
}

func TestAllowedButUnusableVariableIsAnError(t *testing.T) {
	e := newEndpoint(t, nil)
	p := policy(t, "TOOL_SECRET=127.0.0.1", "")
	for value, want := range map[string]string{"": "not set", secret + "\n": "trailing newline"} {
		t.Setenv("TOOL_SECRET", value)
		_, err := call(p, e.URL, map[string]string{"Authorization": "env:TOOL_SECRET"})
		wantKind(t, err, Permanent, "TOOL_SECRET", want)
		if strings.Contains(err.Error(), secret) {
			t.Fatal("error carries the value")
		}
	}
	if e.hits.Load() != 0 {
		t.Fatal("request was sent")
	}
}

func TestParsePolicyRejectsBadSyntax(t *testing.T) {
	for _, toolEnv := range []string{
		"TOKEN", "=host", "1TOKEN=host", "TOKEN=", "TOKEN=*", "TOKEN=*.example.com",
		"TOKEN=https://example.com", "TOKEN=example.com/path", "TOKEN=user@host",
		"TOKEN=host:0", "TOKEN=host:http", "TOKEN=host:99999", "TOKEN=a b",
		"A=host;B=host", "TOKEN=host,nohost",
	} {
		if _, err := ParsePolicy(toolEnv, ""); err == nil || !strings.Contains(err.Error(), ToolEnvVar) {
			t.Errorf("tool env %q: err = %v", toolEnv, err)
		}
	}
	for _, hosts := range []string{"*", "a.com,*.b.com", "http://a.com", ",", "a.com:x"} {
		if _, err := ParsePolicy("", hosts); err == nil || !strings.Contains(err.Error(), AllowedHostsVar) {
			t.Errorf("hosts %q: err = %v", hosts, err)
		}
	}
	for _, ok := range [][2]string{
		{"", ""}, {" A=a.com , B=b.internal:8080,", "a.com, b.internal:8080"},
		{"A=::1,B=[::1]:80,C=[fd00::1]", "[::1]:8080"}, {"A=my_service.ns.svc:80", ""},
	} {
		if _, err := ParsePolicy(ok[0], ok[1]); err != nil {
			t.Errorf("%q %q: %v", ok[0], ok[1], err)
		}
	}
}

func TestAllowedHosts(t *testing.T) {
	e := newEndpoint(t, nil)
	_, err := call(policy(t, "", "crm.internal"), e.URL, nil)
	wantKind(t, err, Permanent, AllowedHostsVar)
	_, err = call(policy(t, "", "127.0.0.1:1"), e.URL, nil)
	wantKind(t, err, Permanent, AllowedHostsVar)
	if e.hits.Load() != 0 {
		t.Fatal("request was sent")
	}
	if _, err := call(policy(t, "", "crm.internal,"+e.addr()), e.URL, nil); err != nil {
		t.Fatal(err)
	}
	// The allowlist does not unblock metadata addresses.
	_, err = call(policy(t, "", "169.254.169.254"), "http://169.254.169.254/latest", nil)
	wantKind(t, err, Permanent, "never allowed")
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	t.Setenv("TOOL_SECRET", secret)
	other := newEndpoint(t, nil)
	for status, kind := range map[int]FailureKind{
		301: Ambiguous, 302: Ambiguous, 303: Ambiguous, 307: Permanent, 308: Permanent,
	} {
		first := newEndpoint(t, func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL+"/next?token=abc", status)
		})
		_, err := call(policy(t, "TOOL_SECRET="+first.addr(), ""), first.URL, map[string]string{"X-Key": "env:TOOL_SECRET"})
		wantKind(t, err, kind, "redirect", "/next")
		if strings.Contains(err.Error(), "token=abc") {
			t.Fatalf("%d: query of the Location leaked into the error: %v", status, err)
		}
		if first.hits.Load() != 1 || other.hits.Load() != 0 {
			t.Fatalf("%d: first=%d other=%d", status, first.hits.Load(), other.hits.Load())
		}
	}
}

func TestBlockedAddresses(t *testing.T) {
	for _, s := range []string{
		"169.254.0.1", "169.254.169.254", "169.254.170.2", "::ffff:169.254.169.254",
		"fe80::1", "fe80::1%eth0", "febf::1", "fd00:ec2::254", "fd00:ec2::23", "100.100.100.200",
		"64:ff9b::a9fe:a9fe", "2002:a9fe:a9fe::1",
	} {
		if !blockedAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s is allowed", s)
		}
	}
	for _, s := range []string{
		"127.0.0.1", "::1", "10.0.0.1", "172.16.0.1", "192.168.1.1", "8.8.8.8", "169.253.0.1",
		"::ffff:10.0.0.1", "fd00:ec2::1", "fd12::1", "100.64.0.1", "64:ff9b::808:808",
	} {
		if blockedAddr(netip.MustParseAddr(s)) {
			t.Errorf("%s is blocked", s)
		}
	}
}

// The check is on the address being dialled, so any way of naming a blocked
// address is refused, and as Permanent: nothing was sent.
func TestBlockedDestinationsAreRefused(t *testing.T) {
	urls := []string{
		"http://169.254.169.254/latest/meta-data/", "http://[::ffff:169.254.169.254]/", "http://100.100.100.200/",
	}
	// Without IPv6 the socket fails before the address can be checked.
	if ln, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		ln.Close()
		urls = append(urls, "http://[fd00:ec2::254]/", "http://[fe80::1%25lo]/")
	}
	for _, u := range urls {
		_, err := call(policy(t, "", ""), u, nil)
		wantKind(t, err, Permanent, "never allowed")
	}
}

// guardDial sees what a name resolved to, which is what stops DNS rebinding.
func TestDialGuard(t *testing.T) {
	for _, address := range []string{"169.254.169.254:80", "[fe80::1%eth0]:443", "[::ffff:169.254.1.1]:80", "not-an-address"} {
		if err := guardDial("tcp", address, nil); !errors.Is(err, errBlockedAddr) {
			t.Errorf("%s: %v", address, err)
		}
	}
	for _, address := range []string{"127.0.0.1:80", "[::1]:80", "10.1.2.3:8080"} {
		if err := guardDial("tcp", address, nil); err != nil {
			t.Errorf("%s: %v", address, err)
		}
	}
}

// Behind a proxy the dialer only sees the proxy.
func TestBlockedDestinationsBehindAProxy(t *testing.T) {
	proxy := newEndpoint(t, nil)
	p := policy(t, "", "")
	p.proxy = func(*http.Request) (*url.URL, error) { return url.Parse(proxy.URL) }
	_, err := call(p, "http://169.254.169.254/", nil)
	wantKind(t, err, Permanent, "never allowed")
	if proxy.hits.Load() != 0 {
		t.Fatal("the proxy received the request")
	}
	if _, err := call(p, "http://tool.invalid/run", nil); err != nil {
		t.Fatal(err)
	}
	if proxy.hits.Load() != 1 {
		t.Fatalf("proxy hits = %d", proxy.hits.Load())
	}
}

func TestResponseClassification(t *testing.T) {
	for status, kind := range map[int]FailureKind{400: Permanent, 429: NotProcessed, 503: NotProcessed, 500: Ambiguous, 408: Ambiguous} {
		e := newEndpoint(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		_, err := call(nil, e.URL, nil)
		wantKind(t, err, kind)
	}
}

// net/http resends a request with an Idempotency-Key header by itself when a
// reused connection closes; a tool call must reach the tool once.
func TestDroppedConnectionIsNotResent(t *testing.T) {
	var drop atomic.Bool
	e := newEndpoint(t, func(w http.ResponseWriter, _ *http.Request) {
		if drop.Load() {
			c, _, _ := w.(http.Hijacker).Hijack()
			c.Close()
		}
	})
	if _, err := call(nil, e.URL, nil); err != nil {
		t.Fatal(err)
	}
	drop.Store(true)
	_, err := call(nil, e.URL, nil)
	wantKind(t, err, Ambiguous)
	if n := e.hits.Load(); n != 2 {
		t.Fatalf("hits = %d, want 2", n)
	}
}
