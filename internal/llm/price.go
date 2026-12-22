package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/ErnandesCavalheiro/sinuelo/internal/events"
)

// Price is USD per million tokens. The JSON form is an agent's "pricing".
type Price struct {
	InputPerMTok  float64 `json:"input_per_mtok"`
	OutputPerMTok float64 `json:"output_per_mtok"`
	// Prompt tokens written to and read from the provider's prompt cache.
	// Unset, writes cost 1.25x the input price (Anthropic's 5-minute rate;
	// OpenAI reports no writes) and reads the full input price, which can only
	// overstate the cost.
	CacheWritePerMTok *float64 `json:"cache_write_per_mtok,omitempty"`
	CacheReadPerMTok  *float64 `json:"cache_read_per_mtok,omitempty"`

	longPrompt *Price // for prompts over longPromptTokens
}

const longPromptTokens = 100_000

// price builds a list price. cacheRead is the fraction of the input price a
// cached prompt token costs.
func price(in, out, cacheRead float64) Price {
	read := in * cacheRead
	return Price{InputPerMTok: in, OutputPerMTok: out, CacheReadPerMTok: &read}
}

func tiered(short, long Price) Price {
	short.longPrompt = &long
	return short
}

// Prices are list prices; agents can override them in their configuration.
var Prices = map[string]Price{
	"claude-fable-5-2":  price(8, 40, 0.025),
	"claude-mythos-5-2": price(8, 40, 0.025),
	"claude-fable-5-1":  price(10, 50, 0.025),
	"claude-mythos-5-1": price(10, 50, 0.025),
	"claude-fable-5":    price(10, 50, 0.1),
	"claude-mythos-5":   price(10, 50, 0.1),
	"claude-opus-5-6":   price(4, 20, 0.05),
	"claude-opus-5-5":   price(4, 20, 0.05),
	"claude-opus-5":     price(5, 25, 0.1),
	"claude-opus-4-8":   price(5, 25, 0.1),
	"claude-opus-4-7":   price(5, 25, 0.1),
	"claude-opus-4-6":   price(5, 25, 0.1),
	"claude-sonnet-5-6": price(2, 10, 0.05),
	"claude-sonnet-5-5": price(2, 10, 0.05),
	"claude-sonnet-5":   price(2, 10, 0.1),
	"claude-sonnet-4-6": price(3, 15, 0.1),
	"claude-haiku-5-5":  tiered(price(0.10, 0.50, 0.1), price(0.50, 2.50, 0.1)),
	"claude-haiku-4-5":  price(1, 5, 0.1),
	"gpt-4.1":           price(2, 8, 0.25),
	"gpt-4.1-mini":      price(0.4, 1.6, 0.25),
	"gpt-4.1-nano":      price(0.1, 0.4, 0.25),
}

// modelDate is the snapshot suffix of a dated model id:
// claude-haiku-4-5-20251001, gpt-4.1-2025-04-14.
var modelDate = regexp.MustCompile(`-(\d{8}|\d{4}-\d{2}-\d{2})$`)

// PriceOf returns the list price of a model, or of the model a dated id is a
// snapshot of. Nothing else is guessed.
func PriceOf(model string) (Price, bool) {
	if p, ok := Prices[model]; ok {
		return p, true
	}
	p, ok := Prices[modelDate.ReplaceAllString(model, "")]
	return p, ok
}

// Cost is what a call with this usage costs. u.InputTokens includes the
// cached tokens.
func (p Price) Cost(u events.Usage) float64 {
	if p.longPrompt != nil && u.InputTokens > longPromptTokens {
		p = *p.longPrompt
	}
	write, read := 1.25*p.InputPerMTok, p.InputPerMTok
	if p.CacheWritePerMTok != nil {
		write = *p.CacheWritePerMTok
	}
	if p.CacheReadPerMTok != nil {
		read = *p.CacheReadPerMTok
	}
	full := u.InputTokens - u.CacheWriteTokens - u.CacheReadTokens
	return (float64(full)*p.InputPerMTok + float64(u.CacheWriteTokens)*write +
		float64(u.CacheReadTokens)*read + float64(u.OutputTokens)*p.OutputPerMTok) / 1e6
}

// ErrUnpricedModel: a cost limit was set on a run whose model has no price,
// so the limit could never be reached.
var ErrUnpricedModel = errors.New("model has no known price")

// CheckCostLimit fails if a run of this agent configuration cannot be held to
// max_cost. Only calls to providers that bill are checked: fake: and script:
// models are free.
func CheckCostLimit(agentConfig json.RawMessage) error {
	var c struct {
		Model   string `json:"model"`
		Pricing *struct {
			Input  *float64 `json:"input_per_mtok"`
			Output *float64 `json:"output_per_mtok"`
		} `json:"pricing"`
	}
	if err := json.Unmarshal(agentConfig, &c); err != nil {
		return fmt.Errorf("agent config: %w", err)
	}
	provider, model, _ := strings.Cut(c.Model, ":")
	if provider != "anthropic" && provider != "openai" {
		return nil
	}
	if c.Pricing != nil {
		if c.Pricing.Input != nil && c.Pricing.Output != nil {
			return nil
		}
	} else if _, ok := PriceOf(model); ok {
		return nil
	}
	return fmt.Errorf(`%w: %q, so max_cost would never be reached. Set "pricing": {"input_per_mtok": ..., "output_per_mtok": ...} in the agent configuration and create a new run`,
		ErrUnpricedModel, c.Model)
}
