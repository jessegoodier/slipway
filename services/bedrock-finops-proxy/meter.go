package main

import (
	"encoding/json"

	"github.com/aws/smithy-go/eventstream"
)

// pricingVersion is written to every ledger row; bump it whenever the table below changes.
const pricingVersion = "2026-11-17.global.v1"

// USD per 1M tokens, Standard tier, keyed by model family; every call goes through an application inference
// profile copied from the global. (Global cross-Region) system profile.
// Global CRIS pricing assumes Anthropic first-party rates; cache write = 1.25x input (5m TTL) or 2x (1h TTL),
// cache read = 0.05x input. Haiku 5.5 is $0.50/$2.50 above 100K prompt tokens.
// Confirm on https://aws.amazon.com/bedrock/pricing/ before relying on chargeback numbers.
//
// Only priced families with an inference profile (MODEL_PROFILES) are allowed.
var pricing = map[string]price{
	"claude-sonnet-5-5": {In: 2.00, Out: 10.00, CacheWrite5m: 2.50, CacheWrite1h: 4.00, CacheRead: 0.10},
	"claude-opus-5-5":   {In: 4.00, Out: 20.00, CacheWrite5m: 5.00, CacheWrite1h: 8.00, CacheRead: 0.20},
	"claude-haiku-5-5": {In: 0.10, Out: 0.50, CacheWrite5m: 0.125, CacheWrite1h: 0.20, CacheRead: 0.005,
		LongAbove: 100_000, Long: &price{In: 0.50, Out: 2.50, CacheWrite5m: 0.625, CacheWrite1h: 1.00, CacheRead: 0.025}},
}

type price struct {
	In, Out, CacheWrite5m, CacheWrite1h, CacheRead float64
	LongAbove                                      int64 // prompt tokens (input + cache read + cache write) above which Long applies to the whole request
	Long                                           *price
}

// usage counts are additive: Input excludes cache reads and writes, as in both the Anthropic usage block
// and Bedrock's invocationMetrics. CacheWrite1h is the 1h-TTL part of CacheWrite.
type usage struct {
	Input, Output, CacheRead, CacheWrite, CacheWrite1h int64
}

func (u usage) cost(model string) float64 {
	p := pricing[model]
	if p.Long != nil && u.Input+u.CacheRead+u.CacheWrite > p.LongAbove {
		p = *p.Long
	}
	cw5m := max(u.CacheWrite-u.CacheWrite1h, 0)
	return (float64(u.Input)*p.In + float64(u.Output)*p.Out + float64(u.CacheRead)*p.CacheRead +
		float64(cw5m)*p.CacheWrite5m + float64(u.CacheWrite1h)*p.CacheWrite1h) / 1e6
}

// anthropicUsage is the Messages API usage block (non-streaming body, message_start, message_delta).
type anthropicUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreation            *struct {
		Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

func (a anthropicUsage) usage() usage {
	u := usage{Input: a.InputTokens, Output: a.OutputTokens, CacheRead: a.CacheReadInputTokens, CacheWrite: a.CacheCreationInputTokens}
	if a.CacheCreation != nil {
		u.CacheWrite1h = a.CacheCreation.Ephemeral1h
	}
	return u
}

// bodyUsage reads usage from a non-streaming InvokeModel response body.
func bodyUsage(body []byte) (usage, bool) {
	var b struct {
		Usage *anthropicUsage `json:"usage"`
	}
	if json.Unmarshal(body, &b) != nil || b.Usage == nil {
		return usage{}, false
	}
	return b.Usage.usage(), true
}

// converseUsage is the Converse TokenUsage block (ConverseStream "metadata" event). As with invocationMetrics,
// inputTokens excludes cache reads and writes (Pi's own cost code treats the four counts as additive, too).
// cacheDetails splits cache writes by TTL ("5m", "1h").
type converseUsage struct {
	InputTokens           int64 `json:"inputTokens"`
	OutputTokens          int64 `json:"outputTokens"`
	CacheReadInputTokens  int64 `json:"cacheReadInputTokens"`
	CacheWriteInputTokens int64 `json:"cacheWriteInputTokens"`
	CacheDetails          []struct {
		TTL         string `json:"ttl"`
		InputTokens int64  `json:"inputTokens"`
	} `json:"cacheDetails"`
}

func (c converseUsage) usage() usage {
	u := usage{Input: c.InputTokens, Output: c.OutputTokens, CacheRead: c.CacheReadInputTokens, CacheWrite: c.CacheWriteInputTokens}
	for _, d := range c.CacheDetails {
		if d.TTL == "1h" {
			u.CacheWrite1h += d.InputTokens
		}
	}
	return u
}

// streamMeter follows an InvokeModelWithResponseStream body (or, with converse set, a ConverseStream body). Each "chunk" event carries {"bytes": base64(JSON event)};
// the last one also carries "amazon-bedrock-invocationMetrics", which is authoritative. Until it arrives, usage comes
// from message_start/message_delta, so a stream the client abandons is still charged for what was reported.
type streamMeter struct {
	converse bool
	u        usage
	final    bool              // saw invocationMetrics
	events   []json.RawMessage // decoded events, for the prompt log
	logBytes int
	logMax   int // 0 = don't keep events
}

type streamEvent struct {
	Type    string `json:"type"`
	Message *struct {
		Usage *anthropicUsage `json:"usage"`
	} `json:"message"`
	Usage   *anthropicUsage `json:"usage"`
	Metrics *struct {
		InputTokenCount           int64 `json:"inputTokenCount"`
		OutputTokenCount          int64 `json:"outputTokenCount"`
		CacheReadInputTokenCount  int64 `json:"cacheReadInputTokenCount"`
		CacheWriteInputTokenCount int64 `json:"cacheWriteInputTokenCount"`
	} `json:"amazon-bedrock-invocationMetrics"`
}

func (m *streamMeter) observe(msg eventstream.Message) {
	if m.converse {
		m.observeConverse(msg)
		return
	}
	if t, _ := msg.Headers.Get(":event-type").(eventstream.StringValue); t != "chunk" {
		return
	}
	var chunk struct {
		Bytes []byte `json:"bytes"` // encoding/json base64-decodes []byte
	}
	var ev streamEvent
	if json.Unmarshal(msg.Payload, &chunk) != nil || json.Unmarshal(chunk.Bytes, &ev) != nil {
		return
	}
	m.keep(chunk.Bytes)

	var au *anthropicUsage
	if ev.Message != nil {
		au = ev.Message.Usage
	} else if ev.Usage != nil {
		au = ev.Usage
	}
	if au != nil {
		// invocationMetrics has no 1h/5m split, so that always comes from the Anthropic usage block.
		if au.CacheCreation != nil {
			m.u.CacheWrite1h = au.CacheCreation.Ephemeral1h
		}
		if !m.final {
			switch ev.Type {
			case "message_start":
				m.u = au.usage()
			case "message_delta":
				m.u.Output = au.OutputTokens
			}
		}
	}
	if x := ev.Metrics; x != nil {
		m.u.Input, m.u.Output = x.InputTokenCount, x.OutputTokenCount
		m.u.CacheRead, m.u.CacheWrite = x.CacheReadInputTokenCount, x.CacheWriteInputTokenCount
		m.final = true
	}
}

// keep adds one decoded event to the prompt log, within logMax.
func (m *streamMeter) keep(ev []byte) {
	if m.logBytes+len(ev) <= m.logMax {
		m.events = append(m.events, ev)
		m.logBytes += len(ev)
	}
}

// observeConverse handles one ConverseStream frame. Its payload is plain JSON named by the :event-type header
// (:exception-type for errors); it is logged as {"<name>": payload}, the SDK's union shape. Only the closing
// "metadata" event reports usage, so a stream that ends before it is metered as zero and marked partial.
func (m *streamMeter) observeConverse(msg eventstream.Message) {
	name, _ := msg.Headers.Get(":event-type").(eventstream.StringValue)
	if name == "" {
		name, _ = msg.Headers.Get(":exception-type").(eventstream.StringValue)
	}
	if name == "" || !json.Valid(msg.Payload) {
		return
	}
	if ev, err := json.Marshal(map[string]json.RawMessage{string(name): msg.Payload}); err == nil {
		m.keep(ev)
	}
	if name != "metadata" {
		return
	}
	var md struct {
		Usage *converseUsage `json:"usage"`
	}
	if json.Unmarshal(msg.Payload, &md) == nil && md.Usage != nil {
		m.u, m.final = md.Usage.usage(), true
	}
}
