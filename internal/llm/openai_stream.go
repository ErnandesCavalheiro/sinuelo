package llm

import (
	"bufio"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

func isEventStream(res *http.Response) bool {
	t, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	return t == "text/event-stream"
}

// readOpenAIStream reads a Chat Completions stream and returns the body a
// request without streaming would have got, so both are decoded the same way.
func readOpenAIStream(body io.Reader, onDelta func(string)) ([]byte, error) {
	var (
		id, finish, event, refusal string
		content                    strings.Builder
		hasContent, done           bool
		usage                      json.RawMessage
		calls                      []map[string]any
		arguments                  []*strings.Builder
		byIndex                    = map[int]int{}
	)
	lines := bufio.NewScanner(io.LimitReader(body, 64<<20))
	lines.Buffer(nil, 32<<20)
	for !done && lines.Scan() {
		if name, ok := strings.CutPrefix(lines.Text(), "event:"); ok {
			event = strings.TrimSpace(name)
			continue
		}
		data, ok := strings.CutPrefix(lines.Text(), "data:")
		if !ok {
			continue // blank lines and comments
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			done = true
			continue
		}
		var chunk struct {
			ID      string `json:"id"`
			Choices []struct {
				Index int `json:"index"`
				Delta struct {
					Content   *string          `json:"content"`
					Refusal   *string          `json:"refusal"`
					ToolCalls []map[string]any `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
			Usage json.RawMessage `json:"usage"`
			Error *streamError    `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return nil, &Error{Provider: "openai", Code: "bad_response", Message: "decode stream: " + err.Error(), Retryable: true}
		}
		if chunk.Error != nil || event == "error" {
			return nil, chunk.Error.classify(data)
		}
		if chunk.ID != "" {
			id = chunk.ID
		}
		if len(chunk.Usage) > 0 && string(chunk.Usage) != "null" {
			usage = chunk.Usage
		}
		for _, c := range chunk.Choices {
			if c.Index != 0 {
				continue
			}
			if c.FinishReason != "" {
				finish = c.FinishReason
			}
			if c.Delta.Content != nil {
				hasContent = true
				content.WriteString(*c.Delta.Content)
				if *c.Delta.Content != "" {
					onDelta(*c.Delta.Content)
				}
			}
			if c.Delta.Refusal != nil {
				refusal += *c.Delta.Refusal
			}
			// A call arrives in pieces, told apart by index: the first has its
			// id and name, the rest append to the arguments. Other fields
			// (some compatible servers need them sent back) are kept.
			for _, piece := range c.Delta.ToolCalls {
				index, _ := piece["index"].(float64)
				i, seen := byIndex[int(index)]
				if !seen {
					i = len(calls)
					byIndex[int(index)] = i
					calls = append(calls, map[string]any{"type": "function", "function": map[string]any{}})
					arguments = append(arguments, &strings.Builder{})
				}
				for k, v := range piece {
					switch fn, isFn := v.(map[string]any); {
					case k == "index" || v == nil || v == "":
					case k == "function" && isFn:
						into := calls[i]["function"].(map[string]any)
						for fk, fv := range fn {
							if s, ok := fv.(string); ok && fk == "arguments" {
								arguments[i].WriteString(s)
							} else if fv != nil && fv != "" {
								into[fk] = fv
							}
						}
					default:
						calls[i][k] = v
					}
				}
			}
		}
	}
	if err := lines.Err(); err != nil {
		return nil, err
	}
	if finish == "" {
		return nil, io.ErrUnexpectedEOF // cut off: what arrived is not the reply
	}
	message := map[string]any{"role": "assistant", "content": nil}
	if hasContent && (content.Len() > 0 || len(calls) == 0) {
		message["content"] = content.String()
	}
	if refusal != "" {
		message["refusal"] = refusal
	}
	if len(calls) > 0 {
		for i, c := range calls {
			c["function"].(map[string]any)["arguments"] = arguments[i].String()
		}
		message["tool_calls"] = calls
	}
	return json.Marshal(map[string]any{
		"id": id, "usage": usage,
		"choices": []any{map[string]any{"message": message, "finish_reason": finish}},
	})
}

// streamError is an error sent inside a stream that had already answered 200.
type streamError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code"` // a string, or an HTTP status on some servers
}

func (e *streamError) classify(raw string) *Error {
	status, code, message := 500, "", truncate(raw, 500)
	if e != nil {
		kind, _ := e.Code.(string)
		if n, ok := e.Code.(float64); ok {
			kind = strconv.Itoa(int(n))
		}
		kinds := []string{kind, e.Type}
		has := func(names ...string) bool {
			return slices.ContainsFunc(kinds, func(k string) bool { return slices.Contains(names, k) })
		}
		switch {
		case has("insufficient_quota"):
			status, code = 429, "insufficient_quota"
		case has("rate_limit_exceeded", "rate_limit_error", "429"):
			status = 429
		case has("overloaded", "overloaded_error", "529"):
			status = 529
		case has("invalid_api_key", "authentication_error", "401"):
			status = 401
		case has("invalid_request_error", "context_length_exceeded", "400"):
			status = 400
		}
		if e.Message != "" {
			message = e.Message
		}
	}
	mapped, retryable := Classify(status)
	if code != "" {
		mapped, retryable = code, false
	}
	return &Error{Provider: "openai", Status: status, Code: mapped, Retryable: retryable, Message: message}
}
