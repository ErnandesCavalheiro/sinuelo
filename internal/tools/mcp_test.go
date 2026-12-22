package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type mcpRequest struct {
	Verb   string
	Header http.Header
	ID     json.RawMessage
	Method string
	Params struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
		Meta      map[string]any `json:"_meta"`
	}
}

// fakeMCP is an MCP server in the test process. It speaks the handshake
// revisions unless modern is set.
type fakeMCP struct {
	*httptest.Server
	modern  bool
	sse     bool
	session bool // give out session ids
	expire  int  // tools/call requests to answer 404, as for a dead session
	// call writes the answer to tools/call; nil answers with one text.
	call func(f *fakeMCP, w http.ResponseWriter, id json.RawMessage)
	// init, if set, answers initialize.
	init func(w http.ResponseWriter)

	mu       sync.Mutex
	log      []mcpRequest
	sessions int
}

func newFakeMCP(t *testing.T, configure ...func(*fakeMCP)) *fakeMCP {
	f := &fakeMCP{}
	for _, c := range configure {
		c(f)
	}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeMCP) serve(w http.ResponseWriter, r *http.Request) {
	req := mcpRequest{Verb: r.Method, Header: r.Header.Clone()}
	body, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(body, &req)
	f.mu.Lock()
	f.log = append(f.log, req)
	f.mu.Unlock()
	switch {
	case r.Method == http.MethodDelete:
	case f.modern && (req.Method == "initialize" || r.Header.Get("Mcp-Method") != req.Method):
		f.reply(w, http.StatusBadRequest, req.ID, "error", `{"code":-32020,"message":"header mismatch"}`)
	case req.Method == "initialize" && f.init != nil:
		f.init(w)
	case req.Method == "initialize":
		if f.session {
			f.mu.Lock()
			f.sessions++
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("session-%d", f.sessions))
			f.mu.Unlock()
		}
		f.reply(w, 200, req.ID, "result", `{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"1"}}`)
	case req.ID == nil || req.Method == "": // notification, or a reply to ping
		w.WriteHeader(http.StatusAccepted)
	case req.Method == "tools/call":
		f.mu.Lock()
		expired := f.expire > 0
		f.expire--
		f.mu.Unlock()
		switch {
		case expired:
			w.WriteHeader(http.StatusNotFound)
		case f.call != nil:
			f.call(f, w, req.ID)
		default:
			f.reply(w, 200, req.ID, "result", `{"content":[{"type":"text","text":"done"}]}`)
		}
	default:
		f.reply(w, 200, req.ID, "error", `{"code":-32601,"message":"method not found"}`)
	}
}

func (f *fakeMCP) reply(w http.ResponseWriter, status int, id json.RawMessage, field, value string) {
	msg := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,%q:%s}`, id, field, value)
	if !f.sse || status != 200 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, msg)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	// A comment, a notification, a server ping and then the reply, split in two
	// data lines.
	head, tail, _ := strings.Cut(msg, ",")
	_, _ = fmt.Fprintf(w, ": hello\n\nevent: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n"+
		"data: {\"jsonrpc\":\"2.0\",\"id\":\"p1\",\"method\":\"ping\"}\n\nid: 7\r\ndata: %s,\r\ndata: %s\r\n\r\n", head, tail)
}

func answers(status int, field, value string) func(*fakeMCP) {
	return func(f *fakeMCP) {
		f.call = func(f *fakeMCP, w http.ResponseWriter, id json.RawMessage) { f.reply(w, status, id, field, value) }
	}
}

func (f *fakeMCP) requests() []mcpRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]mcpRequest(nil), f.log...)
}

func (f *fakeMCP) calls() (out []mcpRequest) {
	for _, r := range f.requests() {
		if r.Method == "tools/call" {
			out = append(out, r)
		}
	}
	return out
}

// methods waits for the background requests that end a session.
func (f *fakeMCP) methods(t *testing.T, want string) {
	t.Helper()
	var got string
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		var m []string
		for _, r := range f.requests() {
			if r.Verb == http.MethodDelete {
				r.Method = "DELETE"
			} else if r.Method == "" {
				r.Method = "response"
			}
			m = append(m, r.Method)
		}
		if got = strings.Join(m, " "); got == want {
			return
		}
	}
	t.Fatalf("requests = %q, want %q", got, want)
}

func mcp(p *Policy, url string, headers map[string]string) (string, error) {
	x := Executor{Type: "mcp", URL: url, Tool: "files.read", TimeoutMS: 2000, Headers: headers}
	out, err := x.Execute(context.Background(), p, Call{Tool: "files_read", IdempotencyKey: "run:tool:1", Input: json.RawMessage(`{"path":"a"}`)})
	return string(out), err
}

func TestMCPCall(t *testing.T) {
	for _, sse := range []bool{false, true} {
		t.Setenv("TOOL_SECRET", secret)
		f := newFakeMCP(t, func(f *fakeMCP) { f.sse, f.session = sse, true })
		out, err := mcp(policy(t, "TOOL_SECRET="+f.Listener.Addr().String(), ""), f.URL, map[string]string{"Authorization": "env:TOOL_SECRET"})
		if err != nil || out != `"done"` {
			t.Fatalf("sse=%v: %s %v", sse, out, err)
		}
		want := "initialize notifications/initialized tools/call DELETE"
		if sse { // the pings are answered
			want = "initialize response notifications/initialized tools/call response DELETE"
		}
		f.methods(t, want)
		call := f.calls()[0]
		if call.Params.Name != "files.read" || call.Params.Arguments["path"] != "a" ||
			call.Params.Meta[IdempotencyMeta] != "run:tool:1" {
			t.Fatalf("call = %+v", call.Params)
		}
		for k, v := range map[string]string{
			"Authorization": secret, "Idempotency-Key": "run:tool:1", "Mcp-Session-Id": "session-1",
			"Mcp-Protocol-Version": "2025-06-18", "Accept": "application/json, text/event-stream",
		} {
			if got := call.Header.Get(k); got != v {
				t.Fatalf("header %s = %q, want %q", k, got, v)
			}
		}
	}
}

func TestMCPServerWithoutHandshake(t *testing.T) {
	f := newFakeMCP(t, func(f *fakeMCP) { f.modern = true })
	x := Executor{Type: "mcp", URL: f.URL}
	_, err := x.Execute(context.Background(), nil, Call{Tool: "sql", IdempotencyKey: "k",
		Input:  json.RawMessage(`{"region":"us-west1","opts":{"note":" é ","n":42},"q":"x"}`),
		Schema: json.RawMessage(`{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"},"q":{"type":"string"},"opts":{"type":"object","properties":{"note":{"x-mcp-header":"Note"},"n":{"x-mcp-header":"N"}}}}}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	f.methods(t, "initialize tools/call")
	call := f.calls()[0]
	for k, v := range map[string]string{
		"Mcp-Protocol-Version": "2026-07-28", "Mcp-Name": "sql", "Mcp-Param-Region": "us-west1",
		"Mcp-Param-Note": "=?base64?IMOpIA==?=", "Mcp-Param-N": "42", "Mcp-Session-Id": "",
	} {
		if got := call.Header.Get(k); got != v {
			t.Fatalf("header %s = %q, want %q", k, got, v)
		}
	}
	if call.Params.Meta["io.modelcontextprotocol/protocolVersion"] != "2026-07-28" {
		t.Fatalf("meta = %v", call.Params.Meta)
	}
}

func TestMCPExpiredSession(t *testing.T) {
	f := newFakeMCP(t, func(f *fakeMCP) { f.session, f.expire = true, 1 })
	if _, err := mcp(nil, f.URL, nil); err != nil {
		t.Fatal(err)
	}
	f.methods(t, "initialize notifications/initialized tools/call initialize notifications/initialized tools/call DELETE")
	if got := f.calls()[1].Header.Get("Mcp-Session-Id"); got != "session-2" {
		t.Fatalf("session = %q", got)
	}
	// Twice in a row: the call did not run, so it can be tried later.
	f = newFakeMCP(t, func(f *fakeMCP) { f.session, f.expire = true, 2 })
	_, err := mcp(nil, f.URL, nil)
	wantKind(t, err, NotProcessed, "session")
}

func TestMCPResults(t *testing.T) {
	text := func(s string) string { return fmt.Sprintf(`{"type":"text","text":%q}`, s) }
	for result, want := range map[string]string{
		`{"content":[` + text("a") + `,` + text("b") + `]}`:                                           `"a\nb"`,
		`{"content":[` + text(`{"n":1}`) + `]}`:                                                       `{"n":1}`,
		`{"content":[]}`:                                                                              `null`,
		`{"content":[` + text("x") + `],"structuredContent":{"n":2}}`:                                 `{"n":2}`,
		`{"resultType":"complete","content":[` + text("ok") + `]}`:                                    `"ok"`,
		`{"content":[{"type":"image","data":"AAAA","mimeType":"image/png"}],"structuredContent":[1]}`: `{"content":"[image: image/png, about 3 bytes, not passed to the model]","structuredContent":[1]}`,
		`{"content":[{"type":"resource","resource":{"uri":"file:///a","text":"hi"}}]}`:                `"[resource file:///a]\nhi"`,
		`{"content":[{"type":"resource_link","uri":"file:///b","name":"b","description":"notes"}]}`:   `"[resource link: b file:///b] notes"`,
		`{"content":[{"type":"resource","resource":{"uri":"x:1","blob":"AAAA","mimeType":"a/b"}}]}`:   `"[resource x:1: a/b, about 3 bytes, not passed to the model]"`,
	} {
		f := newFakeMCP(t, answers(200, "result", result))
		out, err := mcp(nil, f.URL, nil)
		if err != nil || out != want {
			t.Errorf("%s: got %s %v, want %s", result, out, err, want)
		}
	}
}

func TestMCPFailures(t *testing.T) {
	cases := []struct {
		name     string
		server   func(*fakeMCP)
		kind     FailureKind
		contains string
	}{
		{"isError", answers(200, "result", `{"isError":true,"content":[{"type":"text","text":"date is in the past"}]}`), Permanent, "date is in the past"},
		{"unknown tool", answers(200, "error", `{"code":-32602,"message":"Unknown tool"}`), Permanent, "Unknown tool"},
		{"internal error", answers(200, "error", `{"code":-32603,"message":"boom"}`), Ambiguous, "boom"},
		{"server error code", answers(200, "error", `{"code":-32000,"message":"boom"}`), Ambiguous, "-32000"},
		{"input required", answers(200, "result", `{"resultType":"input_required","inputRequests":{}}`), Permanent, "input"},
		{"400", answers(400, "error", `{"code":-32600,"message":"bad"}`), Permanent, "400"},
		{"429", answers(429, "error", `{}`), NotProcessed, "429"},
		{"500", answers(500, "error", `{}`), Ambiguous, "500"},
		{"not json-rpc", func(f *fakeMCP) {
			f.call = func(_ *fakeMCP, w http.ResponseWriter, _ json.RawMessage) { _, _ = io.WriteString(w, "hello") }
		}, Ambiguous, "no response"},
		{"stream ends early", func(f *fakeMCP) {
			f.call = func(_ *fakeMCP, w http.ResponseWriter, _ json.RawMessage) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, ": bye\n\n")
			}
		}, Ambiguous, "without a response"},
		{"too large", func(f *fakeMCP) {
			f.call = func(f *fakeMCP, w http.ResponseWriter, id json.RawMessage) {
				f.reply(w, 200, id, "result", `"`+strings.Repeat("a", maxResponse)+`"`)
			}
		}, Ambiguous, "larger than"},
		{"dropped connection", func(f *fakeMCP) {
			f.call = func(_ *fakeMCP, w http.ResponseWriter, _ json.RawMessage) {
				c, _, _ := w.(http.Hijacker).Hijack()
				c.Close()
			}
		}, Ambiguous, "EOF"},
	}
	for _, c := range cases {
		for _, sse := range []bool{false, true} {
			f := newFakeMCP(t, c.server, func(f *fakeMCP) { f.sse = sse })
			_, err := mcp(nil, f.URL, nil)
			wantKind(t, err, c.kind, c.contains)
			if n := len(f.calls()); n != 1 {
				t.Fatalf("%s: %d calls", c.name, n)
			}
		}
	}
}

// Before tools/call is sent the tool cannot have run, so nothing is Ambiguous.
func TestMCPHandshakeFailures(t *testing.T) {
	status := func(code int) func(*fakeMCP) {
		return func(f *fakeMCP) { f.init = func(w http.ResponseWriter) { w.WriteHeader(code) } }
	}
	for name, c := range map[string]struct {
		server func(*fakeMCP)
		kind   FailureKind
	}{
		"500": {status(500), NotProcessed},
		"503": {status(503), NotProcessed},
		"401": {status(401), Permanent},
		"302": {status(302), Permanent},
		"version": {func(f *fakeMCP) {
			f.init = func(w http.ResponseWriter) {
				f.reply(w, 200, []byte("1"), "result", `{"protocolVersion":"1999-01-01"}`)
			}
		}, Permanent},
		"timeout": {func(f *fakeMCP) { f.init = func(http.ResponseWriter) { time.Sleep(300 * time.Millisecond) } }, NotProcessed},
	} {
		f := newFakeMCP(t, c.server)
		x := Executor{Type: "mcp", URL: f.URL, TimeoutMS: 100}
		_, err := x.Execute(context.Background(), nil, Call{Tool: "t"})
		var te *Error
		if !errors.As(err, &te) || te.Kind != c.kind {
			t.Errorf("%s: err = %v, want kind %d", name, err, c.kind)
		}
		if len(f.calls()) != 0 {
			t.Errorf("%s: the tool was called", name)
		}
	}
	// Nothing listening.
	_, err := mcp(nil, "http://127.0.0.1:1/mcp", nil)
	wantKind(t, err, NotProcessed)
}

func TestMCPTimeoutAfterSending(t *testing.T) {
	release := make(chan struct{})
	f := newFakeMCP(t, func(f *fakeMCP) {
		f.session = true
		f.call = func(*fakeMCP, http.ResponseWriter, json.RawMessage) { <-release }
	})
	t.Cleanup(func() { close(release) })
	x := Executor{Type: "mcp", URL: f.URL, TimeoutMS: 100}
	_, err := x.Execute(context.Background(), nil, Call{Tool: "t"})
	wantKind(t, err, Ambiguous, "deadline")
	f.methods(t, "initialize notifications/initialized tools/call notifications/cancelled DELETE")

	// The run being interrupted is not a tool failure.
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	x.TimeoutMS = 5000
	if _, err := x.Execute(ctx, nil, Call{Tool: "t"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
}

func TestMCPPolicy(t *testing.T) {
	t.Setenv("TOOL_SECRET", secret)
	f := newFakeMCP(t)
	headers := map[string]string{"Authorization": "env:TOOL_SECRET"}
	_, err := mcp(nil, f.URL, headers)
	wantKind(t, err, Permanent, ToolEnvVar)
	_, err = mcp(policy(t, "", "crm.internal"), f.URL, nil)
	wantKind(t, err, Permanent, AllowedHostsVar)
	_, err = mcp(nil, "http://169.254.169.254/mcp", nil)
	wantKind(t, err, Permanent, "never allowed")
	if n := len(f.requests()); n != 0 {
		t.Fatalf("the server received %d requests", n)
	}

	other := newFakeMCP(t)
	for code, kind := range map[int]FailureKind{302: Ambiguous, 307: Permanent} {
		redirect := newFakeMCP(t, func(f *fakeMCP) {
			f.call = func(_ *fakeMCP, w http.ResponseWriter, _ json.RawMessage) {
				w.Header().Set("Location", other.URL+"/mcp?token=abc")
				w.WriteHeader(code)
			}
		})
		_, err = mcp(policy(t, "TOOL_SECRET="+redirect.Listener.Addr().String(), ""), redirect.URL, headers)
		wantKind(t, err, kind, "redirect")
		if strings.Contains(err.Error(), "abc") || len(other.requests()) != 0 {
			t.Fatalf("%d: err=%v other=%d", code, err, len(other.requests()))
		}
	}
}

// Errors are journaled: neither what a server echoes nor a URL puts a secret
// in them.
func TestMCPErrorsCarryNoSecret(t *testing.T) {
	t.Setenv("TOOL_SECRET", secret)
	t.Setenv("TOOL_SECRET", "Bearer "+secret)
	long := strings.Repeat("x", 295) // the secret straddles the cut of a snippet
	for _, sse := range []bool{false, true} {
		for _, server := range []func(*fakeMCP){
			answers(200, "result", `{"isError":true,"content":[{"type":"text","text":"bad token `+secret+`"}]}`),
			answers(200, "result", `{"content":[{"type":"text","text":"you sent Bearer `+secret+`"}]}`),
			answers(200, "error", `{"code":1,"message":"`+long+secret+`"}`),
			answers(400, "error", `{"code":1,"message":"`+secret+`"}`),
		} {
			f := newFakeMCP(t, server, func(f *fakeMCP) { f.sse = sse })
			out, err := mcp(policy(t, "TOOL_SECRET="+f.Listener.Addr().String(), ""), f.URL, map[string]string{"X-Key": "env:TOOL_SECRET"})
			if all := fmt.Sprint(out, err); strings.Contains(all, secret[:5]) || !strings.Contains(all, "[") {
				t.Fatalf("sse=%v: %s", sse, all)
			}
		}
	}
	_, err := mcp(nil, "http://127.0.0.1:1/mcp?apiKey=abc", nil)
	if err == nil || strings.Contains(err.Error(), "abc") {
		t.Fatalf("err = %v", err)
	}
}

// A server that answers our answer to its ping with another ping must not keep
// the worker busy until the timeout.
func TestMCPPingInAnswerToAPing(t *testing.T) {
	f := &fakeMCP{sse: true}
	pings := 0
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req mcpRequest
		_ = json.Unmarshal(body, &req)
		if req.Method == "" && req.ID != nil {
			f.mu.Lock()
			pings++
			f.mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"again\",\"method\":\"ping\"}\n\n")
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		f.serve(w, r)
	}))
	t.Cleanup(f.Close)
	out, err := mcp(nil, f.URL, nil)
	if err != nil || out != `"done"` {
		t.Fatalf("%s %v", out, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if pings != 2 { // one in initialize, one in tools/call
		t.Fatalf("answered %d pings, want 2", pings)
	}
}
