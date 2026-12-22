package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// An account without credit is also answered 429, and no wait fixes it.
func TestOpenAIQuotaIsNotARateLimit(t *testing.T) {
	for body, retryable := range map[string]bool{
		`{"error":{"code":"insufficient_quota","type":"insufficient_quota"}}`: false,
		`{"error":{"code":"rate_limit_exceeded","type":"requests"}}`:          true,
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(body))
		}))
		_, err := NewOpenAI("k", srv.URL).Complete(context.Background(), Request{Model: "m"})
		srv.Close()
		var e *Error
		if !errors.As(err, &e) || e.Retryable != retryable || (e.Code == "rate_limited") != retryable {
			t.Errorf("%s: %+v", body, err)
		}
	}
}
