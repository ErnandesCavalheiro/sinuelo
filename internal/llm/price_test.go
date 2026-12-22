package llm

import (
	"encoding/json"
	"errors"
	"math"
	"testing"

	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
)

func TestCost(t *testing.T) {
	cached := events.Usage{InputTokens: 10_000, CacheWriteTokens: 2_000, CacheReadTokens: 7_000, OutputTokens: 500}
	cost := func(model string, u events.Usage) float64 {
		p, ok := PriceOf(model)
		if !ok {
			t.Fatalf("no price for %s", model)
		}
		return p.Cost(u)
	}
	for name, c := range map[string]struct{ got, want float64 }{
		// 1000 at $4, 2000 at $5, 7000 at $0.20, 500 at $20
		"cached":      {cost("claude-opus-5-5", cached), 0.0254},
		"openai read": {cost("gpt-4.1", events.Usage{InputTokens: 1000, CacheReadTokens: 800}), 0.0008},
		"dated":       {cost("claude-haiku-4-5-20251001", events.Usage{InputTokens: 1000}), 0.001},
		"dated gpt":   {cost("gpt-4.1-2025-04-14", events.Usage{OutputTokens: 1000}), 0.008},
		"short":       {cost("claude-haiku-5-5", events.Usage{InputTokens: 100_000}), 0.01},
		"long prompt": {cost("claude-haiku-5-5", events.Usage{InputTokens: 200_000}), 0.1},
		// An override without cache prices: writes at 1.25x, reads in full.
		"override": {Price{InputPerMTok: 4, OutputPerMTok: 20}.Cost(cached), (1000*4 + 2000*5 + 7000*4 + 500*20) / 1e6},
	} {
		if math.Abs(c.got-c.want) > 1e-12 {
			t.Errorf("%s: cost = %v, want %v", name, c.got, c.want)
		}
	}
	for _, m := range []string{"claude-opus-9", "gpt-4.1-turbo", "claude-opus-5-5-preview"} {
		if _, ok := PriceOf(m); ok {
			t.Errorf("guessed a price for %s", m)
		}
	}
}

func TestCheckCostLimit(t *testing.T) {
	for config, ok := range map[string]bool{
		`{"model":"anthropic:claude-opus-5-5"}`:           true,
		`{"model":"anthropic:claude-haiku-4-5-20251001"}`: true,
		`{"model":"openai:gpt-4.1-mini"}`:                 true,
		`{"model":"fake:echo"}`:                           true,
		`{"model":"script:demo"}`:                         true,
		`{"model":"anthropic:claude-next"}`:               false,
		`{"model":"openai:llama3"}`:                       false,
		`{"model":"openai:llama3","pricing":{"input_per_mtok":0,"output_per_mtok":0}}`: true,
		`{"model":"openai:llama3","pricing":{}}`:                                       false,
		`{"model":"openai:gpt-4.1","pricing":{"input":1}}`:                             false,
	} {
		err := CheckCostLimit(json.RawMessage(config))
		if ok && err != nil || !ok && !errors.Is(err, ErrUnpricedModel) {
			t.Errorf("%s: %v", config, err)
		}
	}
}

// Journals written before cached tokens were recorded still decode.
func TestOldUsageDecodes(t *testing.T) {
	var u events.Usage
	if err := json.Unmarshal([]byte(`{"provider":"anthropic","input_tokens":12,"output_tokens":3,"cost_usd":0.1}`), &u); err != nil {
		t.Fatal(err)
	}
	if u.InputTokens != 12 || u.CacheReadTokens != 0 || u.CacheWriteTokens != 0 || u.CostUSD != 0.1 {
		t.Fatalf("%+v", u)
	}
}
