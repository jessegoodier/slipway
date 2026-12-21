package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

const (
	maxRequestBody = 32 << 20 // Bedrock's InvokeModel limit is lower; this only bounds memory
	maxResponseLog = 16 << 20
)

type proxy struct {
	auth         verifier
	store        store
	upstream     string // https://bedrock-runtime.us-east-1.amazonaws.com
	region       string
	creds        func(user string) aws.CredentialsProvider // per-user invoker-role session (usercreds.go)
	signer       *v4.Signer
	client       *http.Client
	defaultLimit float64
	promptLogs   bool // a bucket is configured
	now          func() time.Time
	// profiles maps a model family (claude-sonnet-5-5) to the application inference profile ARN that every call
	// for it goes through (MODEL_PROFILES). A family without a profile is rejected, even if priced.
	profiles map[string]string
}

// geoPrefix covers the system profile prefixes clients send (us.anthropic.x, global.anthropic.x, anthropic.x).
var geoPrefix = regexp.MustCompile(`^(?:(?:global|us|us-gov|eu|apac|jp|au|ca)\.)?anthropic\.`)

// family returns the bare model name ("claude-sonnet-5-5") for any of the client's spellings.
func family(model string) string { return geoPrefix.ReplaceAllString(model, "") }

func (p *proxy) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("POST /model/{model}/{op}", p.handleModel)
	// Claude Code points its control-plane client (ListInferenceProfiles) at ANTHROPIC_BEDROCK_BASE_URL too.
	mux.HandleFunc("GET /inference-profiles", p.handleProfiles)
	return mux
}

// awsError writes a Bedrock-shaped error. It never echoes request headers: the Authorization header is a bearer JWT.
func awsError(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Amzn-Errortype", typ)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
}

func (p *proxy) authenticate(w http.ResponseWriter, r *http.Request) (identity, bool) {
	raw := bearer(r)
	if raw == "" {
		awsError(w, http.StatusUnauthorized, "UnrecognizedClientException", "missing actor token")
		return identity{}, false
	}
	id, err := p.auth.verify(r.Context(), raw)
	if err != nil {
		slog.Warn("auth rejected", "err", err.Error())
		awsError(w, http.StatusUnauthorized, "UnrecognizedClientException", "invalid actor token")
		return identity{}, false
	}
	return id, true
}

// allowedModels lists families that are both priced and have an inference profile.
func (p *proxy) allowedModels() []string {
	m := make([]string, 0, len(pricing))
	for k := range pricing {
		if p.profiles[k] != "" {
			m = append(m, k)
		}
	}
	slices.Sort(m)
	return m
}

func (p *proxy) handleProfiles(w http.ResponseWriter, r *http.Request) {
	if _, ok := p.authenticate(w, r); !ok {
		return
	}
	var out []map[string]any
	for _, m := range p.allowedModels() {
		// Clients keep using us.anthropic.* IDs; the proxy routes them to the application profile.
		out = append(out, map[string]any{
			"inferenceProfileId": "us.anthropic." + m, "inferenceProfileName": "us.anthropic." + m, "status": "ACTIVE", "type": "SYSTEM_DEFINED",
			"models": []map[string]string{{"modelArn": "arn:aws:bedrock:" + p.region + "::foundation-model/anthropic." + m}},
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"inferenceProfileSummaries": out})
}

func (p *proxy) handleModel(w http.ResponseWriter, r *http.Request) {
	op, model := r.PathValue("op"), r.PathValue("model")
	// converse-stream serves Pi's native amazon-bedrock provider; non-streaming converse has no client yet.
	if op != "invoke" && op != "invoke-with-response-stream" && op != "count-tokens" && op != "converse-stream" {
		awsError(w, http.StatusNotFound, "UnknownOperationException", "unsupported operation")
		return
	}
	id, ok := p.authenticate(w, r)
	if !ok {
		return
	}
	model, profile := family(model), ""
	if _, ok := pricing[model]; ok {
		profile = p.profiles[model]
	}
	if profile == "" {
		awsError(w, http.StatusForbidden, "AccessDeniedException",
			fmt.Sprintf("model %q is not allowed on this platform; use one of %s", r.PathValue("model"), strings.Join(p.allowedModels(), ", ")))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBody))
	if err != nil {
		awsError(w, http.StatusRequestEntityTooLarge, "ValidationException", "request body too large")
		return
	}
	ctx := r.Context()
	log := slog.With("user", id.User, "actor", id.Atespace+"/"+id.Actor, "model", model, "op", op)

	if op == "count-tokens" { // free; no quota or metering
		resp, err := p.send(ctx, id.Atespace, profile, op, r.Header, body)
		if err != nil {
			log.Error("upstream", "err", err)
			awsError(w, http.StatusBadGateway, "ServiceUnavailableException", "upstream unavailable")
			return
		}
		defer resp.Body.Close()
		copyResponseHeaders(w, resp)
		_, _ = io.Copy(w, resp.Body)
		return
	}

	if msg := unpricedOption(op, body); msg != "" {
		awsError(w, http.StatusBadRequest, "ValidationException", msg)
		return
	}

	// Pre-flight quota. Fail closed with a retryable 503 if the store is down.
	settings, err := p.store.User(ctx, id.User)
	if err != nil {
		log.Error("users lookup", "err", err)
		awsError(w, http.StatusServiceUnavailable, "ServiceUnavailableException", "quota store unavailable")
		return
	}
	limit := p.defaultLimit
	if settings.DailyLimitUSD > 0 {
		limit = settings.DailyLimitUSD
	}
	start := p.now()
	day := start.UTC().Format("2006-01-02")
	spent, err := p.store.Spend(ctx, id.User, day)
	if err != nil {
		log.Error("quota lookup", "err", err)
		awsError(w, http.StatusServiceUnavailable, "ServiceUnavailableException", "quota store unavailable")
		return
	}
	if spent >= limit {
		log.Info("daily quota exceeded", "spent_usd", spent, "limit_usd", limit)
		// 403, never 429: Claude Code retries 429 with backoff, which looks like a hang.
		awsError(w, http.StatusForbidden, "DailyQuotaExceeded", fmt.Sprintf(
			"DailyQuotaExceeded: you have used $%.2f of your $%.2f daily Bedrock budget. It resets at 00:00 UTC. Do not retry.",
			spent, limit))
		return
	}

	// Metering must survive the client hanging up.
	bg := context.WithoutCancel(ctx)
	actorKey := id.Atespace + "/" + id.Actor
	if err := p.store.Activity(ctx, actorKey, 1); err != nil {
		log.Error("activity start", "err", err)
	}
	defer func() {
		if err := p.store.Activity(bg, actorKey, -1); err != nil {
			log.Error("activity end", "err", err)
		}
	}()

	resp, err := p.send(ctx, id.Atespace, profile, op, r.Header, body)
	if err != nil {
		log.Error("upstream", "err", err)
		awsError(w, http.StatusBadGateway, "ServiceUnavailableException", "upstream unavailable")
		return
	}
	defer resp.Body.Close()
	copyResponseHeaders(w, resp)

	logPrompt := p.promptLogs && !settings.PromptLogOptOut
	var u usage
	var respLog any
	partial := false
	if resp.StatusCode == http.StatusOK && (op == "invoke-with-response-stream" || op == "converse-stream") {
		m := &streamMeter{converse: op == "converse-stream"}
		if logPrompt {
			m.logMax = maxResponseLog
		}
		partial = relayStream(w, resp.Body, m) != nil || !m.final
		u, respLog = m.u, m.events
	} else {
		raw, _ := io.ReadAll(resp.Body)
		_, _ = w.Write(raw)
		if resp.StatusCode == http.StatusOK {
			u, _ = bodyUsage(raw)
		}
		respLog = rawJSON(raw)
	}

	cost := u.cost(model)
	reqID := newID()
	recCtx, cancel := context.WithTimeout(bg, 15*time.Second)
	defer cancel()
	if cost > 0 {
		if err := p.store.AddSpend(recCtx, id.User, day, cost); err != nil {
			log.Error("add spend", "err", err, "cost_usd", cost) // money lost from the counter; ledger below still has it
		}
	}
	upID := resp.Header.Get("X-Amzn-Requestid")
	if err := p.store.Ledger(recCtx, ledgerEntry{
		User: id.User, Actor: actorKey, ActorUID: id.ActorUID, Model: model, RequestID: reqID, UpstreamRequestID: upID,
		Time: start, Usage: u, CostUSD: cost, Status: resp.StatusCode, Partial: partial,
	}); err != nil {
		log.Error("ledger", "err", err)
	}
	if logPrompt {
		doc, _ := json.Marshal(map[string]any{
			"request_id": reqID, "upstream_request_id": upID, "time": start.UTC().Format(time.RFC3339Nano),
			"user": id.User, "actor": actorKey, "model": model, "op": op, "status": resp.StatusCode,
			"request": rawJSON(body), "response": respLog,
		})
		key := fmt.Sprintf("prompts/date=%s/user=%s/%s-%s.json", day, id.Atespace, start.UTC().Format("150405"), reqID)
		if err := p.store.PromptLog(recCtx, key, doc); err != nil {
			log.Error("prompt log", "err", err)
		}
	}
	log.Info("request", "status", resp.StatusCode, "cost_usd", cost, "in", u.Input, "out", u.Output,
		"cache_read", u.CacheRead, "cache_write", u.CacheWrite, "partial", partial, "ms", time.Since(start).Milliseconds())
}

// send re-signs the request with SigV4 as user's invoker-role session, so the AWS bill attributes the call to them.
// Only Content-Type and Accept are forwarded: the actor's Authorization JWT and any X-Amzn-Bedrock-* knobs
// (guardrails, service tier) never reach Bedrock.
func (p *proxy) send(ctx context.Context, user, profile, op string, in http.Header, body []byte) (*http.Response, error) {
	// p.upstream is fixed Bedrock runtime config; profile is looked up from allowlisted MODEL_PROFILES and path-escaped.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, //nolint:gosec // upstream host and profile ARN are allowlisted config
		p.upstream+"/model/"+url.PathEscape(profile)+"/"+op, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", cmp(in.Get("Content-Type"), "application/json"))
	req.Header.Set("Accept", cmp(in.Get("Accept"), "application/json"))
	creds, err := p.creds(user).Retrieve(ctx)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	if err := p.signer.SignHTTP(ctx, creds, req, hex.EncodeToString(sum[:]), "bedrock", p.region, time.Now()); err != nil {
		return nil, err
	}
	return p.client.Do(req) //nolint:gosec // req targets fixed Bedrock runtime endpoint constructed above
}

// unpricedOption names a request option the pricing table does not cover, or returns "". InvokeModel takes the
// service tier in the body (latency and guardrails are X-Amzn-Bedrock-* headers, which send drops); Converse takes
// all three in the body, so they are checked here. A body that is not JSON is left for Bedrock to reject.
func unpricedOption(op string, body []byte) string {
	if op != "converse-stream" {
		var b struct {
			ServiceTier string `json:"service_tier"`
		}
		if json.Unmarshal(body, &b) == nil && b.ServiceTier != "" && b.ServiceTier != "default" {
			return "service_tier is not allowed" // priority costs more than the pricing table assumes
		}
		return ""
	}
	var b struct {
		ServiceTier *struct {
			Type string `json:"type"`
		} `json:"serviceTier"`
		PerformanceConfig *struct {
			Latency string `json:"latency"`
		} `json:"performanceConfig"`
		GuardrailConfig json.RawMessage `json:"guardrailConfig"`
	}
	if json.Unmarshal(body, &b) != nil {
		return ""
	}
	switch {
	case b.ServiceTier != nil && b.ServiceTier.Type != "" && b.ServiceTier.Type != "default":
		return "serviceTier is not allowed"
	case b.PerformanceConfig != nil && b.PerformanceConfig.Latency != "" && b.PerformanceConfig.Latency != "standard":
		return "performanceConfig.latency is not allowed"
	case len(b.GuardrailConfig) > 0 && string(b.GuardrailConfig) != "null":
		return "guardrailConfig is not allowed"
	}
	return ""
}

func cmp(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func copyResponseHeaders(w http.ResponseWriter, resp *http.Response) {
	for k, vs := range resp.Header {
		if k == "Content-Type" || strings.HasPrefix(k, "X-Amzn-") {
			w.Header()[k] = vs
		}
	}
	w.WriteHeader(resp.StatusCode)
}

// relayStream decodes each EventStream frame, meters it, and re-encodes it to the client (same headers and payload,
// fresh CRCs). If the client goes away it stops reading, which closes the upstream stream.
func relayStream(w http.ResponseWriter, body io.Reader, m *streamMeter) error {
	fl, _ := w.(http.Flusher)
	dec, enc := eventstream.NewDecoder(), eventstream.NewEncoder()
	for {
		msg, err := dec.Decode(body, nil)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		m.observe(msg)
		if err := enc.Encode(w, msg); err != nil {
			return err
		}
		if fl != nil {
			fl.Flush()
		}
	}
}

// rawJSON keeps valid JSON as-is in the prompt log and stores anything else as a string.
func rawJSON(b []byte) any {
	if json.Valid(b) {
		return json.RawMessage(b)
	}
	return string(b)
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
