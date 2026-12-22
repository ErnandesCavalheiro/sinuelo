package tools

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
)

// maxToolError is how much of a tool's own error message the model gets.
const maxToolError = 4000

type contentBlock struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Data        string `json:"data"` // image, audio: base64
	MimeType    string `json:"mimeType"`
	URI         string `json:"uri"` // resource_link
	Name        string `json:"name"`
	Description string `json:"description"`
	Resource    struct {
		URI      string `json:"uri"`
		MimeType string `json:"mimeType"`
		Text     string `json:"text"`
		Blob     string `json:"blob"`
	} `json:"resource"`
}

// toolResult turns a tools/call result into the step's output. The model reads
// that JSON as text, and it is journaled, so binary content is described and
// left out.
//
//   - structuredContent with only text beside it: the structured value alone,
//     since that text is its serialization;
//   - structuredContent with other content: {"content", "structuredContent"};
//   - otherwise the content as one text, passed through if it is JSON.
//
// A result with isError is the tool's answer that it failed: Permanent, so the
// model is told and the call is not repeated.
func toolResult(raw json.RawMessage) (json.RawMessage, error) {
	var res struct {
		ResultType string          `json:"resultType"`
		Content    []contentBlock  `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
		IsError    bool            `json:"isError"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, &Error{Kind: Ambiguous, Message: "unreadable mcp tool result: " + err.Error()}
	}
	switch res.ResultType {
	case "", "complete": // servers before 2026-07-28 omit it
	case "input_required":
		return nil, &Error{Kind: Permanent, Message: "the mcp tool asked the client for more input (elicitation or sampling), which is not supported"}
	default:
		return nil, &Error{Kind: Ambiguous, Message: fmt.Sprintf("unknown mcp result type %q", res.ResultType)}
	}

	parts, onlyText := []string{}, true
	for _, b := range res.Content {
		if b.Type != "text" {
			onlyText = false
		}
		parts = append(parts, describe(b))
	}
	text := strings.Join(parts, "\n")
	structured := bytes.TrimSpace(res.Structured)
	if string(structured) == "null" {
		structured = nil
	}

	if res.IsError {
		if text == "" {
			text = string(structured)
		}
		if text == "" {
			text = "the tool reported an error with no message"
		}
		if len(text) > maxToolError {
			text = strings.ToValidUTF8(text[:maxToolError], "") + "..."
		}
		return nil, &Error{Kind: Permanent, Message: text}
	}
	switch {
	case structured != nil && onlyText:
		return structured, nil
	case structured != nil:
		out, err := json.Marshal(map[string]any{"content": text, "structuredContent": json.RawMessage(structured)})
		return out, err
	case len(parts) == 0:
		return json.RawMessage(`null`), nil
	case onlyText && json.Valid([]byte(text)):
		return json.RawMessage(text), nil
	}
	out, err := json.Marshal(text)
	return out, err
}

func describe(b contentBlock) string {
	size := func(data string) int { return base64.StdEncoding.DecodedLen(len(data)) }
	omitted := func(kind, mimeType, data string) string {
		return fmt.Sprintf("[%s: %s, about %d bytes, not passed to the model]", kind, mimeType, size(data))
	}
	switch b.Type {
	case "text":
		return b.Text
	case "image", "audio":
		return omitted(b.Type, b.MimeType, b.Data)
	case "resource_link":
		s := fmt.Sprintf("[resource link: %s %s]", b.Name, b.URI)
		if b.Description != "" {
			s += " " + b.Description
		}
		return s
	case "resource":
		r := b.Resource
		if r.Blob != "" {
			return omitted("resource "+r.URI, r.MimeType, r.Blob)
		}
		return fmt.Sprintf("[resource %s]\n%s", r.URI, r.Text)
	}
	return fmt.Sprintf("[content of type %q, not passed to the model]", b.Type)
}
