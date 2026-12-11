// Package retry implements exponential backoff with jitter (D6).
package retry

import (
	"math"
	"math/rand/v2"
	"time"
)

type Policy struct {
	MaxAttempts         int           `json:"max_attempts"`
	InitialInterval     time.Duration `json:"-"`
	MaxInterval         time.Duration `json:"-"`
	Multiplier          float64       `json:"multiplier"`
	RandomizationFactor float64       `json:"randomization_factor"`

	InitialIntervalMS int `json:"initial_interval_ms,omitempty"`
	MaxIntervalMS     int `json:"max_interval_ms,omitempty"`
}

func Default() Policy {
	return Policy{MaxAttempts: 5, InitialInterval: time.Second, MaxInterval: 30 * time.Second, Multiplier: 2, RandomizationFactor: 0.2}
}

// Normalize fills zero fields from Default and applies the *_ms JSON fields.
func (p Policy) Normalize() Policy {
	d := Default()
	if p.InitialIntervalMS > 0 {
		p.InitialInterval = time.Duration(p.InitialIntervalMS) * time.Millisecond
	}
	if p.MaxIntervalMS > 0 {
		p.MaxInterval = time.Duration(p.MaxIntervalMS) * time.Millisecond
	}
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = d.MaxAttempts
	}
	if p.InitialInterval <= 0 {
		p.InitialInterval = d.InitialInterval
	}
	if p.MaxInterval <= 0 {
		p.MaxInterval = d.MaxInterval
	}
	if p.Multiplier < 1 {
		p.Multiplier = d.Multiplier
	}
	if p.RandomizationFactor < 0 || p.RandomizationFactor >= 1 {
		p.RandomizationFactor = d.RandomizationFactor
	}
	return p
}

// Delay is the wait before the next attempt after `attempt` attempts failed
// (attempt >= 1). retryAfter, when the server sent one, is a floor.
func (p Policy) Delay(attempt int, retryAfter time.Duration) time.Duration {
	p = p.Normalize()
	base := float64(p.InitialInterval) * math.Pow(p.Multiplier, float64(max(attempt-1, 0)))
	base = math.Min(base, float64(p.MaxInterval))
	jitter := base * p.RandomizationFactor * (2*rand.Float64() - 1)
	d := time.Duration(base + jitter)
	return max(d, retryAfter)
}

// Exhausted reports whether no attempts remain after `attempt` attempts.
func (p Policy) Exhausted(attempt int) bool { return attempt >= p.Normalize().MaxAttempts }
