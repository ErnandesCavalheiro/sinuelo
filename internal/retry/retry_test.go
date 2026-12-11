package retry

import (
	"testing"
	"time"
)

func TestDelayGrowsAndCaps(t *testing.T) {
	p := Policy{MaxAttempts: 10, InitialInterval: time.Second, MaxInterval: 5 * time.Second, Multiplier: 2, RandomizationFactor: 0.2}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	for i, w := range want {
		for range 50 {
			d := p.Delay(i+1, 0)
			lo, hi := time.Duration(float64(w)*0.8), time.Duration(float64(w)*1.2)
			if d < lo || d > hi {
				t.Fatalf("attempt %d: delay %v outside [%v, %v]", i+1, d, lo, hi)
			}
		}
	}
}

func TestRetryAfterIsAFloor(t *testing.T) {
	p := Default()
	if d := p.Delay(1, 20*time.Second); d != 20*time.Second {
		t.Fatalf("delay = %v", d)
	}
}

func TestExhausted(t *testing.T) {
	p := Policy{MaxAttempts: 3}
	if p.Exhausted(2) || !p.Exhausted(3) {
		t.Fatal("exhaustion boundary wrong")
	}
	if Default().Exhausted(4) {
		t.Fatal("default allows 5 attempts")
	}
}

func TestNormalizeFromJSONFields(t *testing.T) {
	p := Policy{InitialIntervalMS: 10, MaxIntervalMS: 50}.Normalize()
	if p.InitialInterval != 10*time.Millisecond || p.MaxInterval != 50*time.Millisecond || p.MaxAttempts != 5 {
		t.Fatalf("%+v", p)
	}
}
