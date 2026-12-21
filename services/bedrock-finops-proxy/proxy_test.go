package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

type fakeVerifier struct{}

func (fakeVerifier) verify(_ context.Context, raw string) (identity, error) {
	if user, ok := strings.CutPrefix(raw, "good-"); ok {
		return identity{User: user, Atespace: "acme-u-" + user, Actor: "workspace", ActorUID: "uid"}, nil
	}
	return identity{}, errors.New("bad token")
}

type fakeStore struct {
	mu       sync.Mutex
	users    map[string]userSettings
	spend    map[string]float64
	activity map[string]int
	ledger   []ledgerEntry
	logs     map[string][]byte
}

func newFakeStore() *fakeStore {
	return &fakeStore{users: map[string]userSettings{}, spend: map[string]float64{}, activity: map[string]int{}, logs: map[string][]byte{}}
}

func (f *fakeStore) User(_ context.Context, u string) (userSettings, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.users[u], nil
}
func (f *fakeStore) Spend(_ context.Context, u, d string) (float64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.spend[quotaKey(u, d)], nil
}
func (f *fakeStore) AddSpend(_ context.Context, u, d string, c float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.spend[quotaKey(u, d)] += c
	return nil
}
func (f *fakeStore) Activity(_ context.Context, a string, d int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.activity[a] += d
	return nil
}
func (f *fakeStore) Ledger(_ context.Context, e ledgerEntry) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ledger = append(f.ledger, e)
	return nil
}
func (f *fakeStore) PromptLog(_ context.Context, k string, b []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs[k] = b
	return nil
}

var testNow = time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)

const sonnet = "us.anthropic.claude-sonnet-5-5"

const sonnetProfile = "arn:aws:bedrock:us-east-1:111122223333:application-inference-profile/sonnet123"

type harness struct {
	p        *proxy
	st       *fakeStore
	upstream *httptest.Server
	hits     int
	lastReq  *http.Request
}

// newHarness: upstream answers invoke with a JSON body and invoke-with-response-stream / converse-stream with
// EventStream frames.
func newHarness(t *testing.T, streamBody []byte) *harness {
	t.Helper()
	h := &harness{st: newFakeStore()}
	h.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.hits++
		h.lastReq = r.Clone(context.Background())
		w.Header().Set("X-Amzn-Requestid", "up-1")
		w.Header().Set("X-Upstream-Secret", "leak")
		switch {
		case strings.HasSuffix(r.URL.Path, "/invoke-with-response-stream"), strings.HasSuffix(r.URL.Path, "/converse-stream"):
			w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
			_, _ = w.Write(streamBody)
		case strings.HasSuffix(r.URL.Path, "/invoke"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":1000,"output_tokens":2000}}`)
		default:
			_, _ = io.WriteString(w, `{"inputTokens":7}`)
		}
	}))
	t.Cleanup(h.upstream.Close)
	h.p = &proxy{
		auth: fakeVerifier{}, store: h.st, upstream: h.upstream.URL, region: "us-east-1",
		creds: func(user string) aws.CredentialsProvider { // key id names the user, so tests see whose session signed
			return aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				return aws.Credentials{AccessKeyID: "AKID" + user, SecretAccessKey: "secret", SessionToken: "tok"}, nil
			})
		},
		signer: v4.NewSigner(), client: h.upstream.Client(), defaultLimit: 10, promptLogs: true,
		now:      func() time.Time { return testNow },
		profiles: map[string]string{"claude-sonnet-5-5": sonnetProfile},
	}
	return h
}

func (h *harness) do(token, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("X-Amzn-Bedrock-GuardrailIdentifier", "gr")
	rec := httptest.NewRecorder()
	h.p.routes().ServeHTTP(rec, req)
	return rec
}

func errType(rec *httptest.ResponseRecorder) string { return rec.Header().Get("X-Amzn-Errortype") }

func TestAuthRejected(t *testing.T) {
	h := newHarness(t, nil)
	for _, tok := range []string{"", "placeholder"} {
		rec := h.do(tok, "/model/"+sonnet+"/invoke", `{}`)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("token %q: status %d", tok, rec.Code)
		}
		if strings.Contains(rec.Body.String(), "placeholder") {
			t.Fatal("token echoed back")
		}
	}
	if h.hits != 0 {
		t.Fatal("upstream called without auth")
	}
}

func TestModelAllowlist(t *testing.T) {
	h := newHarness(t, nil)
	// haiku-5-5 is priced but has no profile in the harness; fable-5-2 has neither; dated IDs never match.
	for _, m := range []string{"anthropic.claude-haiku-5-5", "us.anthropic.claude-fable-5-2", "us.anthropic.claude-haiku-4-5-20251001-v1:0"} {
		rec := h.do("good-42", "/model/"+m+"/invoke", `{}`)
		if rec.Code != http.StatusForbidden || errType(rec) != "AccessDeniedException" {
			t.Fatalf("%s: %d %s", m, rec.Code, errType(rec))
		}
	}
	if rec := h.do("good-42", "/model/"+sonnet+"/converse", `{}`); rec.Code != http.StatusNotFound {
		t.Fatalf("converse: %d", rec.Code)
	}
	if h.hits != 0 {
		t.Fatal("upstream called for rejected model")
	}
}

func TestDailyQuotaExceeded403(t *testing.T) {
	h := newHarness(t, nil)
	h.st.spend[quotaKey("42", "2026-11-16")] = 10.0
	rec := h.do("good-42", "/model/"+sonnet+"/invoke", `{}`)
	if rec.Code != http.StatusForbidden || errType(rec) != "DailyQuotaExceeded" {
		t.Fatalf("status %d type %q", rec.Code, errType(rec))
	}
	var b struct{ Message string }
	_ = json.Unmarshal(rec.Body.Bytes(), &b)
	if !strings.HasPrefix(b.Message, "DailyQuotaExceeded") {
		t.Fatalf("body %s", rec.Body)
	}
	if h.hits != 0 || h.st.activity["acme-u-42/workspace"] != 0 {
		t.Fatal("over-cap request reached upstream or touched activity")
	}

	// Yesterday's spend doesn't count, and a per-user override lifts the cap.
	h.st.users["42"] = userSettings{DailyLimitUSD: 25}
	if rec := h.do("good-42", "/model/"+sonnet+"/invoke", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("override: %d %s", rec.Code, rec.Body)
	}
}

func TestServiceTierRejected(t *testing.T) {
	h := newHarness(t, nil)
	if rec := h.do("good-42", "/model/"+sonnet+"/invoke", `{"service_tier":"priority"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestInvokeSignsMetersAndLogs(t *testing.T) {
	h := newHarness(t, nil)
	rec := h.do("good-42", "/model/"+sonnet+"/invoke", `{"anthropic_version":"bedrock-2023-05-31","messages":[]}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"text":"hi"`) {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
	if rec.Header().Get("X-Upstream-Secret") != "" || rec.Header().Get("X-Amzn-Requestid") != "up-1" {
		t.Fatal("response header filter wrong")
	}
	up := h.lastReq
	if up.URL.EscapedPath() != "/model/"+url.PathEscape(sonnetProfile)+"/invoke" {
		t.Fatalf("not routed via the inference profile: %s", up.URL.EscapedPath())
	}
	if !strings.HasPrefix(up.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AKIDacme-u-42/") ||
		!strings.Contains(up.Header.Get("Authorization"), "/us-east-1/bedrock/aws4_request") {
		t.Fatalf("not SigV4 signed: %q", up.Header.Get("Authorization"))
	}
	if up.Header.Get("X-Amz-Security-Token") != "tok" || up.Header.Get("X-Amzn-Bedrock-Guardrailidentifier") != "" {
		t.Fatal("upstream headers wrong")
	}
	for _, vs := range up.Header {
		for _, v := range vs {
			if strings.Contains(v, "good-42") {
				t.Fatal("actor JWT forwarded upstream")
			}
		}
	}
	// 1000*2 + 2000*10 = 22000 per 1M
	if got := h.st.spend[quotaKey("42", "2026-11-16")]; !near(got, 0.022) {
		t.Fatalf("spend %v", got)
	}
	if len(h.st.ledger) != 1 || h.st.ledger[0].Actor != "acme-u-42/workspace" || h.st.ledger[0].Partial {
		t.Fatalf("ledger %+v", h.st.ledger)
	}
	if h.st.activity["acme-u-42/workspace"] != 0 {
		t.Fatal("in-flight not decremented")
	}
	if len(h.st.logs) != 1 {
		t.Fatalf("prompt logs %d", len(h.st.logs))
	}
	for k, v := range h.st.logs {
		if !strings.HasPrefix(k, "prompts/date=2026-11-16/user=acme-u-42/") || !strings.Contains(string(v), `"anthropic_version"`) {
			t.Fatalf("log %s %s", k, v)
		}
	}
}

func TestPromptLogOptOut(t *testing.T) {
	h := newHarness(t, nil)
	h.st.users["42"] = userSettings{PromptLogOptOut: true}
	h.do("good-42", "/model/"+sonnet+"/invoke", `{}`)
	if len(h.st.logs) != 0 || len(h.st.ledger) != 1 {
		t.Fatalf("logs %d ledger %d", len(h.st.logs), len(h.st.ledger))
	}
}

func TestStreamRelayedAndMetered(t *testing.T) {
	stream := bytes.Join([][]byte{frame(t, evStart), frame(t, evText), frame(t, evDelta), frame(t, evStop)}, nil)
	h := newHarness(t, stream)
	rec := h.do("good-7", "/model/"+sonnet+"/invoke-with-response-stream", `{}`)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/vnd.amazon.eventstream" {
		t.Fatalf("status %d ct %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	// The client must be able to decode exactly the same events.
	r := bytes.NewReader(rec.Body.Bytes())
	n := 0
	for {
		msg, err := eventstream.NewDecoder().Decode(r, nil)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n++
		if n == 4 && !strings.Contains(string(msg.Payload), "bytes") {
			t.Fatal("payload changed")
		}
	}
	if n != 4 {
		t.Fatalf("relayed %d frames", n)
	}
	want := usage{Input: 10, Output: 500, CacheRead: 100, CacheWrite: 50, CacheWrite1h: 30}.cost("claude-sonnet-5-5")
	if got := h.st.spend[quotaKey("7", "2026-11-16")]; !near(got, want) || got == 0 {
		t.Fatalf("spend %v want %v", got, want)
	}
	if h.st.ledger[0].Partial {
		t.Fatal("complete stream marked partial")
	}
}

func TestStreamWithoutMetricsIsPartial(t *testing.T) {
	h := newHarness(t, bytes.Join([][]byte{frame(t, evStart), frame(t, evDelta)}, nil))
	h.do("good-7", "/model/"+sonnet+"/invoke-with-response-stream", `{}`)
	if len(h.st.ledger) != 1 || !h.st.ledger[0].Partial || h.st.ledger[0].Usage.Output != 400 {
		t.Fatalf("ledger %+v", h.st.ledger)
	}
}

func TestCountTokensPassThroughNoQuota(t *testing.T) {
	h := newHarness(t, nil)
	h.st.spend[quotaKey("42", "2026-11-16")] = 99
	rec := h.do("good-42", "/model/"+sonnet+"/count-tokens", `{}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "inputTokens") || len(h.st.ledger) != 0 {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
}

func TestInferenceProfiles(t *testing.T) {
	h := newHarness(t, nil)
	req := httptest.NewRequest(http.MethodGet, "/inference-profiles?typeEquals=SYSTEM_DEFINED", nil)
	req.Header.Set("Authorization", "Bearer good-1")
	rec := httptest.NewRecorder()
	h.p.routes().ServeHTTP(rec, req)
	var out struct {
		InferenceProfileSummaries []struct{ InferenceProfileId string }
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.InferenceProfileSummaries) != 1 { // only families with a profile
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestConverseStreamRelayedAndMetered(t *testing.T) {
	stream := bytes.Join([][]byte{cframe(t, "messageStart", cvStart), cframe(t, "contentBlockDelta", cvText),
		cframe(t, "messageStop", cvStop), cframe(t, "metadata", cvMetadata)}, nil)
	h := newHarness(t, stream)
	rec := h.do("good-7", "/model/"+sonnet+"/converse-stream", `{"messages":[{"role":"user","content":[{"text":"hi"}]}]}`)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/vnd.amazon.eventstream" {
		t.Fatalf("status %d ct %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if !bytes.Equal(rec.Body.Bytes(), stream) {
		t.Fatal("stream not relayed unchanged")
	}
	up := h.lastReq
	if up.URL.EscapedPath() != "/model/"+url.PathEscape(sonnetProfile)+"/converse-stream" ||
		!strings.HasPrefix(up.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
		t.Fatalf("upstream %s %q", up.URL.EscapedPath(), up.Header.Get("Authorization"))
	}
	want := usage{Input: 10, Output: 500, CacheRead: 100, CacheWrite: 50, CacheWrite1h: 30}
	if got := h.st.spend[quotaKey("7", "2026-11-16")]; !near(got, want.cost("claude-sonnet-5-5")) || got == 0 {
		t.Fatalf("spend %v", got)
	}
	if len(h.st.ledger) != 1 || h.st.ledger[0].Partial || h.st.ledger[0].Usage != want {
		t.Fatalf("ledger %+v", h.st.ledger)
	}
	if h.st.activity["acme-u-7/workspace"] != 0 {
		t.Fatal("in-flight not decremented")
	}
	for _, v := range h.st.logs {
		var doc struct {
			Op       string
			Response []map[string]json.RawMessage
		}
		if err := json.Unmarshal(v, &doc); err != nil || doc.Op != "converse-stream" || len(doc.Response) != 4 || doc.Response[3]["metadata"] == nil {
			t.Fatalf("prompt log %s", v)
		}
	}
}

func TestConverseStreamWithoutMetadataIsPartial(t *testing.T) {
	h := newHarness(t, bytes.Join([][]byte{cframe(t, "messageStart", cvStart), cframe(t, "contentBlockDelta", cvText)}, nil))
	h.do("good-7", "/model/"+sonnet+"/converse-stream", `{}`)
	if len(h.st.ledger) != 1 || !h.st.ledger[0].Partial || h.st.ledger[0].CostUSD != 0 {
		t.Fatalf("ledger %+v", h.st.ledger)
	}
}

func TestConverseStreamControls(t *testing.T) {
	h := newHarness(t, nil)
	if rec := h.do("", "/model/"+sonnet+"/converse-stream", `{}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", rec.Code)
	}
	if rec := h.do("good-42", "/model/us.anthropic.claude-fable-5-2/converse-stream", `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("disallowed model: %d", rec.Code)
	}
	for _, body := range []string{
		`{"serviceTier":{"type":"priority"}}`,
		`{"performanceConfig":{"latency":"optimized"}}`,
		`{"guardrailConfig":{"guardrailIdentifier":"gr","guardrailVersion":"1"}}`,
	} {
		if rec := h.do("good-42", "/model/"+sonnet+"/converse-stream", body); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", body, rec.Code)
		}
	}
	h.st.spend[quotaKey("42", "2026-11-16")] = 10.0
	if rec := h.do("good-42", "/model/"+sonnet+"/converse-stream", `{}`); rec.Code != http.StatusForbidden || errType(rec) != "DailyQuotaExceeded" {
		t.Fatalf("quota: %d %s", rec.Code, errType(rec))
	}
	if h.hits != 0 {
		t.Fatal("rejected request reached upstream")
	}
	// Explicit defaults are fine.
	h.st.spend[quotaKey("42", "2026-11-16")] = 0
	if rec := h.do("good-42", "/model/"+sonnet+"/converse-stream",
		`{"serviceTier":{"type":"default"},"performanceConfig":{"latency":"standard"},"guardrailConfig":null}`); rec.Code != http.StatusOK {
		t.Fatalf("defaults: %d %s", rec.Code, rec.Body)
	}
}

func quotaKey(user, day string) string { return user + "/" + day }
