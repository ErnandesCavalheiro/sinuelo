package agent

import (
	"testing"
	"time"

	"github.com/ErnandesCavalheiro/sinuelo/internal/retry"
)

func TestRateLimitPolicy(t *testing.T) {
	seconds := func(n int) *int { return &n }
	short := &retry.Policy{MaxAttempts: 2, MaxIntervalMS: 100}
	for _, c := range []struct {
		name      string
		cfg       LLMConfig
		wait, cap time.Duration
	}{
		{"default", LLMConfig{}, time.Hour, time.Minute},
		{"an explicit retry is honored", LLMConfig{Retry: short}, 0, 100 * time.Millisecond},
		{"off", LLMConfig{RateLimitMaxWaitSeconds: seconds(0)}, 0, time.Minute},
		{"both set", LLMConfig{Retry: short, RateLimitMaxWaitSeconds: seconds(120)}, 2 * time.Minute, 2 * time.Second},
		{"a long budget spaces the attempts", LLMConfig{RateLimitMaxWaitSeconds: seconds(24 * 3600)}, 24 * time.Hour, 24 * time.Minute},
	} {
		wait, backoff := c.cfg.rateLimit()
		if wait != c.wait || backoff.MaxInterval != c.cap {
			t.Errorf("%s: wait %s cap %s, want %s %s", c.name, wait, backoff.MaxInterval, c.wait, c.cap)
		}
	}
}
