package tools

// A client for the part of the Model Context Protocol that a tool call needs,
// over the Streamable HTTP transport. Two kinds of server exist:
//
//   - up to revision 2025-11-25: initialize, then tools/call, optionally in a
//     session named by the Mcp-Session-Id header;
//   - from revision 2026-07-28: no handshake and no sessions; every request
//     says its own version.
//
// Every call opens its own session and closes it afterwards: nothing is shared
// between runs, tenants or credentials, and nothing can go stale.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	mcpVersion       = "2026-07-28" // the revision without a handshake
	mcpLegacyVersion = "2025-11-25" // what initialize asks for

	// IdempotencyMeta is the key in the _meta of a tools/call that carries the
	// same value as the Idempotency-Key header.
	IdempotencyMeta = "sinuelo/idempotencyKey"

	mcpCleanupTimeout = 5 * time.Second
)

// Older revisions a server may answer initialize with. tools/call is the same
// in all of them.
var mcpLegacyVersions = []string{mcpLegacyVersion, "2025-06-18", "2025-03-26", "2024-11-05"}

var errSessionExpired = errors.New("mcp session expired")

var mcpClientInfo = map[string]string{"name": "sinuelo", "version": "1"}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  any             `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// mcpConn is one tool call's conversation with a server.
type mcpConn struct {
	x       Executor
	p       *Policy
	modern  bool   // revision 2026-07-28 or later
	version string // negotiated; empty before initialize answers
	session string
	secrets []string // values read from the environment
}

func (x Executor) executeMCP(ctx context.Context, timeout time.Duration, p *Policy, c Call) (json.RawMessage, error) {
	ctx2, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	m := &mcpConn{x: x, p: p}
	out, err := m.run(ctx2, c)
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err() // run interrupted, not a tool failure
	}
	return out, err
}

// redact removes the values read from the environment from what the server
// sent: it may echo them, and results and errors are journaled. A value like
// "Bearer abc..." is also removed without its first word.
func (m *mcpConn) redact(b []byte) []byte {
	for _, secret := range m.secrets {
		for _, part := range append([]string{secret}, strings.Fields(secret)...) {
			if len(part) >= 8 { // shorter is not a secret, and would mangle text
				b = bytes.ReplaceAll(b, []byte(part), []byte("[redacted]"))
			}
		}
	}
	return b
}

// run opens a session and calls the tool. Until tools/call is sent the tool
// cannot have run, so failures before that are never Ambiguous.
func (m *mcpConn) run(ctx context.Context, c Call) (json.RawMessage, error) {
	for again := false; ; again = true {
		err := m.open(ctx)
		var out json.RawMessage
		sent := false
		if err == nil {
			sent = true
			out, err = m.callTool(ctx, c)
		}
		if !errors.Is(err, errSessionExpired) {
			m.close(ctx, sent && ctx.Err() != nil)
			return out, err
		}
		// The server refused the request because it no longer knows the
		// session: start over, once.
		m.session, m.version = "", ""
		if again {
			return nil, &Error{Kind: NotProcessed, Status: http.StatusNotFound, Message: "mcp server dropped two sessions in a row"}
		}
	}
}

// open does the initialize handshake, or finds that the server has none.
func (m *mcpConn) open(ctx context.Context) error {
	if m.modern {
		return nil
	}
	res, reply, raw, err := m.exchange(ctx, rpcMessage{ID: json.RawMessage(`1`), Method: "initialize", Params: map[string]any{
		"protocolVersion": mcpLegacyVersion, "capabilities": map[string]any{}, "clientInfo": mcpClientInfo,
	}}, nil)
	if err != nil {
		return notSent(err)
	}
	// A server without the handshake rejects it as a bad request or as an
	// unknown method (-32601) or version (-32022).
	if s := res.StatusCode; s == http.StatusBadRequest || s == http.StatusNotFound || s == http.StatusMethodNotAllowed ||
		(reply != nil && reply.Error != nil && (reply.Error.Code == -32601 || reply.Error.Code == -32022)) {
		m.modern = true
		return nil
	}
	if err := failure(res, reply, raw); err != nil {
		return notSent(err)
	}
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if json.Unmarshal(reply.Result, &init) != nil || !slices.Contains(mcpLegacyVersions, init.ProtocolVersion) {
		return &Error{Kind: Permanent, Message: fmt.Sprintf("mcp server answered initialize with unsupported protocol version %q", init.ProtocolVersion)}
	}
	m.version = init.ProtocolVersion
	m.session = res.Header.Get("Mcp-Session-Id")

	res, _, raw, err = m.exchange(ctx, rpcMessage{Method: "notifications/initialized"}, nil)
	if errors.Is(err, errSessionExpired) {
		return err
	}
	if err != nil {
		return notSent(err)
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return notSent(statusError(res, raw))
	}
	return nil
}

// notSent classifies a failure that happened before tools/call was sent: the
// tool did not run, so it is safe to try again.
func notSent(err error) error {
	var te *Error
	if !errors.As(err, &te) || te.Kind != Ambiguous {
		return err
	}
	out := *te
	out.Kind = NotProcessed
	if te.Status >= 300 && te.Status < 400 {
		out.Kind = Permanent // the URL is wrong
	}
	return &out
}

func (m *mcpConn) callTool(ctx context.Context, c Call) (json.RawMessage, error) {
	name := m.x.Tool
	if name == "" {
		name = c.Tool
	}
	args := c.Input
	if len(bytes.TrimSpace(args)) == 0 || string(bytes.TrimSpace(args)) == "null" {
		args = json.RawMessage(`{}`)
	}
	meta := map[string]any{IdempotencyMeta: c.IdempotencyKey}
	header := http.Header{}
	header.Set("Idempotency-Key", c.IdempotencyKey)
	if m.modern {
		meta["io.modelcontextprotocol/protocolVersion"] = mcpVersion
		meta["io.modelcontextprotocol/clientCapabilities"] = map[string]any{}
		meta["io.modelcontextprotocol/clientInfo"] = mcpClientInfo
		header.Set("Mcp-Name", headerValue(name))
		paramHeaders(header, c.Schema, args)
	}
	res, reply, raw, err := m.exchange(ctx, rpcMessage{ID: json.RawMessage(`2`), Method: "tools/call",
		Params: map[string]any{"name": name, "arguments": args, "_meta": meta}}, header)
	if err != nil {
		return nil, err
	}
	if err := failure(res, reply, raw); err != nil {
		return nil, err
	}
	return toolResult(reply.Result)
}

// failure classifies an exchange that did not produce a result.
func failure(res *http.Response, reply *rpcMessage, raw []byte) error {
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return statusError(res, raw)
	}
	if reply == nil {
		return &Error{Kind: Ambiguous, Status: res.StatusCode, Message: "mcp server sent no response to the request: " + snippet(raw)}
	}
	if e := reply.Error; e != nil {
		// These say the request was rejected before any tool ran. Any other
		// code (internal error, server defined) may come from a tool that ran.
		kind := Ambiguous
		switch e.Code {
		case -32700, -32600, -32601, -32602, -32020, -32021, -32022:
			kind = Permanent
		}
		return &Error{Kind: kind, Status: res.StatusCode, Message: fmt.Sprintf("mcp error %d: %s", e.Code, snippet([]byte(e.Message)))}
	}
	return nil
}

// newRequest builds a POST or DELETE to the server with the protocol's
// headers, which the tool's own headers cannot replace.
func (m *mcpConn) newRequest(ctx context.Context, method string, msg *rpcMessage, extra http.Header) (*http.Request, *http.Client, error) {
	var body io.Reader
	if msg != nil {
		msg.JSONRPC = "2.0"
		b, err := json.Marshal(msg)
		if err != nil {
			return nil, nil, &Error{Kind: Permanent, Message: err.Error()}
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, m.x.URL, body)
	if err != nil {
		return nil, nil, &Error{Kind: Permanent, Message: "invalid mcp server url"}
	}
	req.GetBody = nil // no silent resend by net/http, as in executeHTTP
	client, secrets, err := m.p.prepare(req, m.x.Headers)
	if err != nil {
		return nil, nil, &Error{Kind: Permanent, Message: err.Error()}
	}
	m.secrets = secrets
	for k, v := range extra {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	switch {
	case m.modern:
		req.Header.Set("MCP-Protocol-Version", mcpVersion)
		req.Header.Set("Mcp-Method", msg.Method)
	case m.version != "":
		req.Header.Set("MCP-Protocol-Version", m.version)
	}
	if m.session != "" {
		req.Header.Set("Mcp-Session-Id", m.session)
	}
	return req, client, nil
}

// exchange sends one message. For a request (one with an id) answered with a
// success it returns the JSON-RPC reply; raw holds the body of anything else.
func (m *mcpConn) exchange(ctx context.Context, msg rpcMessage, extra http.Header) (*http.Response, *rpcMessage, []byte, error) {
	req, client, err := m.newRequest(ctx, http.MethodPost, &msg, extra)
	if err != nil {
		return nil, nil, nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		// Not err's own text: it quotes the URL, query included.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, nil, nil, transportError(err)
	}
	defer res.Body.Close()
	ok := res.StatusCode >= 200 && res.StatusCode < 300
	body := &io.LimitedReader{R: res.Body, N: maxResponse + 1}
	request := msg.Method != "" && msg.ID != nil // not a notification or an answer

	if ct, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); ok && request && ct == "text/event-stream" {
		reply, err := m.readStream(ctx, body, msg.ID)
		if err != nil {
			why := "mcp stream ended without a response: " + err.Error()
			if body.N == 0 {
				why = "mcp response is larger than 8 MiB"
			}
			return nil, nil, nil, &Error{Kind: Ambiguous, Status: res.StatusCode, Message: why}
		}
		return res, reply, nil, nil
	}
	raw, err := io.ReadAll(body)
	raw = m.redact(raw)
	if m.session != "" && res.StatusCode == http.StatusNotFound {
		return nil, nil, nil, errSessionExpired
	}
	switch {
	case err != nil:
		return nil, nil, nil, &Error{Kind: Ambiguous, Status: res.StatusCode, Message: "reading response: " + err.Error()}
	case body.N == 0:
		return nil, nil, nil, &Error{Kind: Ambiguous, Status: res.StatusCode, Message: "mcp response is larger than 8 MiB"}
	}
	var reply rpcMessage
	if !request || json.Unmarshal(raw, &reply) != nil || (reply.Result == nil && reply.Error == nil) {
		return res, nil, raw, nil
	}
	return res, &reply, raw, nil
}

// readStream reads server-sent events until the reply to request id.
func (m *mcpConn) readStream(ctx context.Context, r io.Reader, id json.RawMessage) (*rpcMessage, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, maxResponse+1)
	var data []byte
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) > 0 {
			if v, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				data = append(append(data, bytes.TrimPrefix(v, []byte(" "))...), '\n')
			}
			continue
		}
		var msg rpcMessage
		err := json.Unmarshal(m.redact(data), &msg)
		data = data[:0]
		switch {
		case err != nil: // an empty or unrelated event
		case msg.Method != "" && msg.ID != nil:
			m.answer(ctx, msg)
		case msg.Method == "" && (bytes.Equal(msg.ID, id) || string(msg.ID) == "null"):
			if msg.Result != nil || msg.Error != nil {
				return &msg, nil
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return nil, io.ErrUnexpectedEOF
}

// answer replies to a request the server makes in the middle of a call. Only
// ping is supported: no client capability is declared.
func (m *mcpConn) answer(ctx context.Context, req rpcMessage) {
	reply := rpcMessage{ID: req.ID, Result: json.RawMessage(`{}`)}
	if req.Method != "ping" {
		reply.Result, reply.Error = nil, &rpcError{Code: -32601, Message: "not supported by this client"}
	}
	_, _, _, _ = m.exchange(ctx, reply, nil)
}

// close ends the session, after telling the server that a call it may still be
// working on was given up. It does not delay the result of the call.
func (m *mcpConn) close(ctx context.Context, gaveUp bool) {
	if m.modern || (m.session == "" && !gaveUp) {
		return
	}
	cp := *m
	go func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mcpCleanupTimeout)
		defer cancel()
		if gaveUp {
			_, _, _, _ = cp.exchange(ctx, rpcMessage{Method: "notifications/cancelled",
				Params: map[string]any{"requestId": 2, "reason": "timed out or cancelled"}}, nil)
		}
		if cp.session == "" {
			return
		}
		req, client, err := cp.newRequest(ctx, http.MethodDelete, nil, nil)
		if err != nil {
			return
		}
		if res, err := client.Do(req); err == nil {
			res.Body.Close()
		}
	}()
}

// headerValue encodes a value that cannot travel in a header as it is.
func headerValue(s string) string {
	plain := s == strings.TrimSpace(s) && !strings.HasPrefix(s, "=?base64?") &&
		!strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 && r != '\t' || r > 0x7e })
	if plain {
		return s
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(s)) + "?="
}

var headerToken = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+.^_|~-]+$`)

type schemaProperty struct {
	Header     string                    `json:"x-mcp-header"`
	Properties map[string]schemaProperty `json:"properties"`
}

// paramHeaders copies the arguments that the tool's schema marks with
// x-mcp-header into Mcp-Param-* headers, as revision 2026-07-28 requires.
func paramHeaders(h http.Header, schema, args json.RawMessage) {
	var root schemaProperty
	var values map[string]any
	d := json.NewDecoder(bytes.NewReader(args))
	d.UseNumber()
	if json.Unmarshal(schema, &root) != nil || d.Decode(&values) != nil {
		return
	}
	var walk func(map[string]schemaProperty, map[string]any)
	walk = func(props map[string]schemaProperty, values map[string]any) {
		for name, p := range props {
			value := values[name]
			if nested, ok := value.(map[string]any); ok {
				walk(p.Properties, nested)
			}
			if !headerToken.MatchString(p.Header) {
				continue
			}
			var s string
			switch v := value.(type) {
			case string:
				s = v
			case bool:
				s = strconv.FormatBool(v)
			case json.Number:
				n, err := v.Float64()
				if err != nil || n != math.Trunc(n) {
					continue
				}
				s = strconv.FormatInt(int64(n), 10)
			default:
				continue
			}
			h.Set("Mcp-Param-"+p.Header, headerValue(s))
		}
	}
	walk(root.Properties, values)
}
