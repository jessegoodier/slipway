package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/aws/smithy-go/eventstream"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestCostSonnet(t *testing.T) {
	u := usage{Input: 1000, Output: 2000, CacheRead: 100_000, CacheWrite: 10_000, CacheWrite1h: 4000}
	// 1000*2 + 2000*10 + 100000*0.10 + 6000*2.50 + 4000*4 = 63000 per 1M
	if got := u.cost("claude-sonnet-5-5"); !near(got, 0.063) {
		t.Fatalf("cost = %v, want 0.063", got)
	}
}

func TestCostOpusOutputOnly(t *testing.T) {
	if got := (usage{Output: 1_000_000}).cost("claude-opus-5-5"); !near(got, 20) {
		t.Fatalf("cost = %v, want 20", got)
	}
}

func TestCostHaikuLongContext(t *testing.T) {
	if got := (usage{Input: 1000, Output: 1000}).cost("claude-haiku-5-5"); !near(got, 0.0006) {
		t.Fatalf("short = %v, want 0.0006", got)
	}
	// 110K prompt tokens > 100K: whole request at the long rates. 50000*0.50 + 60000*0.025 = 26500 per 1M
	if got := (usage{Input: 50_000, CacheRead: 60_000}).cost("claude-haiku-5-5"); !near(got, 0.0265) {
		t.Fatalf("long = %v, want 0.0265", got)
	}
}

func TestFamily(t *testing.T) {
	for _, m := range []string{"us.anthropic.claude-haiku-5-5", "global.anthropic.claude-haiku-5-5", "anthropic.claude-haiku-5-5", "claude-haiku-5-5"} {
		if got := family(m); got != "claude-haiku-5-5" {
			t.Fatalf("family(%q) = %q", m, got)
		}
	}
}

func TestCostUnknownModelIsZero(t *testing.T) {
	if got := (usage{Input: 1e6}).cost("anthropic.claude-haiku-5-5"); got != 0 {
		t.Fatalf("cost = %v", got)
	}
}

func TestBodyUsage(t *testing.T) {
	u, ok := bodyUsage([]byte(`{"id":"m","usage":{"input_tokens":12,"output_tokens":34,"cache_read_input_tokens":56,
		"cache_creation_input_tokens":78,"cache_creation":{"ephemeral_5m_input_tokens":70,"ephemeral_1h_input_tokens":8}}}`))
	if !ok || u != (usage{Input: 12, Output: 34, CacheRead: 56, CacheWrite: 78, CacheWrite1h: 8}) {
		t.Fatalf("got %+v %v", u, ok)
	}
	if _, ok := bodyUsage([]byte(`{"message":"ValidationException"}`)); ok {
		t.Fatal("error body should have no usage")
	}
}

// frame builds one Bedrock InvokeModelWithResponseStream "chunk" event around an Anthropic stream event.
func frame(t *testing.T, ev any) []byte {
	t.Helper()
	inner, _ := json.Marshal(ev)
	payload, _ := json.Marshal(map[string][]byte{"bytes": inner})
	var buf bytes.Buffer
	err := eventstream.NewEncoder().Encode(&buf, eventstream.Message{
		Headers: eventstream.Headers{
			{Name: ":event-type", Value: eventstream.StringValue("chunk")},
			{Name: ":content-type", Value: eventstream.StringValue("application/json")},
			{Name: ":message-type", Value: eventstream.StringValue("event")},
		},
		Payload: payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

var (
	evStart = map[string]any{"type": "message_start", "message": map[string]any{"usage": map[string]any{
		"input_tokens": 10, "output_tokens": 1, "cache_read_input_tokens": 100, "cache_creation_input_tokens": 50,
		"cache_creation": map[string]any{"ephemeral_5m_input_tokens": 20, "ephemeral_1h_input_tokens": 30},
	}}}
	evText  = map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": "hi"}}
	evDelta = map[string]any{"type": "message_delta", "usage": map[string]any{"output_tokens": 400}}
	evStop  = map[string]any{"type": "message_stop", "amazon-bedrock-invocationMetrics": map[string]any{
		"inputTokenCount": 10, "outputTokenCount": 500, "cacheReadInputTokenCount": 100, "cacheWriteInputTokenCount": 50,
		"invocationLatency": 1234, "firstByteLatency": 99,
	}}
)

func meterFrames(t *testing.T, frames ...[]byte) *streamMeter {
	t.Helper()
	m := &streamMeter{logMax: 1 << 20}
	r := bytes.NewReader(bytes.Join(frames, nil))
	for {
		msg, err := eventstream.NewDecoder().Decode(r, nil)
		if errors.Is(err, io.EOF) {
			return m
		}
		if err != nil {
			t.Fatal(err)
		}
		m.observe(msg)
	}
}

func TestStreamMeterUsesInvocationMetrics(t *testing.T) {
	m := meterFrames(t, frame(t, evStart), frame(t, evText), frame(t, evDelta), frame(t, evStop))
	want := usage{Input: 10, Output: 500, CacheRead: 100, CacheWrite: 50, CacheWrite1h: 30}
	if !m.final || m.u != want {
		t.Fatalf("got %+v final=%v, want %+v", m.u, m.final, want)
	}
	if len(m.events) != 4 {
		t.Fatalf("logged %d events", len(m.events))
	}
}

func TestStreamMeterPartialFallsBackToAnthropicUsage(t *testing.T) {
	m := meterFrames(t, frame(t, evStart), frame(t, evText), frame(t, evDelta))
	want := usage{Input: 10, Output: 400, CacheRead: 100, CacheWrite: 50, CacheWrite1h: 30}
	if m.final || m.u != want {
		t.Fatalf("got %+v final=%v, want %+v", m.u, m.final, want)
	}
}

func TestStreamMeterLogCap(t *testing.T) {
	m := &streamMeter{logMax: 0}
	r := bytes.NewReader(frame(t, evStart))
	msg, err := eventstream.NewDecoder().Decode(r, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.observe(msg)
	if len(m.events) != 0 || m.u.Input != 10 {
		t.Fatalf("events=%d usage=%+v", len(m.events), m.u)
	}
}

// cframe builds one ConverseStream event: plain JSON payload named by :event-type.
func cframe(t *testing.T, name string, ev any) []byte {
	t.Helper()
	payload, _ := json.Marshal(ev)
	var buf bytes.Buffer
	err := eventstream.NewEncoder().Encode(&buf, eventstream.Message{
		Headers: eventstream.Headers{
			{Name: ":event-type", Value: eventstream.StringValue(name)},
			{Name: ":content-type", Value: eventstream.StringValue("application/json")},
			{Name: ":message-type", Value: eventstream.StringValue("event")},
		},
		Payload: payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

var (
	cvStart    = map[string]any{"role": "assistant", "p": "abc"}
	cvText     = map[string]any{"contentBlockIndex": 0, "delta": map[string]any{"text": "hi"}, "p": "abc"}
	cvStop     = map[string]any{"stopReason": "end_turn", "p": "abc"}
	cvMetadata = map[string]any{
		"usage": map[string]any{
			"inputTokens": 10, "outputTokens": 500, "totalTokens": 660, "cacheReadInputTokens": 100, "cacheWriteInputTokens": 50,
			"cacheDetails": []map[string]any{{"ttl": "1h", "inputTokens": 30}, {"ttl": "5m", "inputTokens": 20}},
		},
		"metrics": map[string]any{"latencyMs": 1234}, "p": "abc",
	}
)

func TestConverseMeterUsesMetadata(t *testing.T) {
	m := &streamMeter{converse: true, logMax: 1 << 20}
	r := bytes.NewReader(bytes.Join([][]byte{cframe(t, "messageStart", cvStart), cframe(t, "contentBlockDelta", cvText),
		cframe(t, "messageStop", cvStop), cframe(t, "metadata", cvMetadata)}, nil))
	for {
		msg, err := eventstream.NewDecoder().Decode(r, nil)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		m.observe(msg)
	}
	want := usage{Input: 10, Output: 500, CacheRead: 100, CacheWrite: 50, CacheWrite1h: 30}
	if !m.final || m.u != want {
		t.Fatalf("got %+v final=%v, want %+v", m.u, m.final, want)
	}
	if len(m.events) != 4 || !strings.HasPrefix(string(m.events[0]), `{"messageStart":`) {
		t.Fatalf("events %s", m.events)
	}
}

func TestConverseMeterIgnoresInvokeChunks(t *testing.T) {
	m := &streamMeter{converse: true}
	msg, err := eventstream.NewDecoder().Decode(bytes.NewReader(frame(t, evStart)), nil)
	if err != nil {
		t.Fatal(err)
	}
	m.observe(msg)
	if m.final || m.u != (usage{}) {
		t.Fatalf("got %+v", m.u)
	}
}
