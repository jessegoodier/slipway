package main

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
)

const (
	testAnthropicKey = "sk-ant-api03-synthetic0123456789abcdef"
	testOpenAIKey    = "sk-proj-synthetic0123456789abcdef"
)

func TestAnthropicEgressPolicyRules(t *testing.T) {
	p := &ateProvisioner{egressFile: testTemplates + "/egress-policy.yaml"}
	ref := actorRef{"acme-u-jane", "workspace"}
	without, err := p.egressPolicy(ref, "base", egressOptions{})
	if err != nil {
		t.Fatal(err)
	}
	with, err := p.egressPolicy(ref, "base", egressOptions{AnthropicAPIKey: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(with.Rules) != len(without.Rules)+1 {
		t.Fatalf("rules: without=%d with=%d", len(without.Rules), len(with.Rules))
	}
	r := with.Rules[len(with.Rules)-1].GetHttps()
	if r == nil || !slices.Equal(r.Hostnames, []string{"api.anthropic.com"}) {
		t.Fatalf("unexpected anthropic rule: %+v", with.Rules[len(with.Rules)-1])
	}
	hdrs := r.GetEffects().GetReplaceHeaders()
	if len(hdrs) != 1 || hdrs[0].Header != "x-api-key" || hdrs[0].Prefix != "" ||
		hdrs[0].CredentialUri != "ate-secret://acme.quark8s.internal/anthropic/api-key" {
		t.Fatalf("unexpected anthropic replaceHeaders: %+v", hdrs)
	}
}

func TestOpenAIEgressPolicyRules(t *testing.T) {
	p := &ateProvisioner{egressFile: testTemplates + "/egress-policy.yaml"}
	ref := actorRef{"acme-u-jane", "workspace"}
	without, err := p.egressPolicy(ref, "base", egressOptions{})
	if err != nil {
		t.Fatal(err)
	}
	with, err := p.egressPolicy(ref, "base", egressOptions{OpenAIAPIKey: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(with.Rules) != len(without.Rules)+1 {
		t.Fatalf("rules: without=%d with=%d", len(without.Rules), len(with.Rules))
	}
	r := with.Rules[len(with.Rules)-1].GetHttps()
	if r == nil || !slices.Equal(r.Hostnames, []string{"api.openai.com"}) {
		t.Fatalf("unexpected openai rule: %+v", with.Rules[len(with.Rules)-1])
	}
	hdrs := r.GetEffects().GetReplaceHeaders()
	if len(hdrs) != 1 || hdrs[0].Header != "Authorization" || hdrs[0].Prefix != "Bearer " ||
		hdrs[0].CredentialUri != "ate-secret://acme.quark8s.internal/openai/api-key" {
		t.Fatalf("unexpected openai replaceHeaders: %+v", hdrs)
	}
}

func TestAnthropicKeySaveAndRemove(t *testing.T) {
	const email = "jane@example.org"
	reg := newMemRegistry(map[string]string{email: "jane"})
	prov := &fakeProv{}
	store := &memAPIKeys{keys: map[string]string{}}
	g := newGateway("X-Forwarded-Email", reg, prov, 8080, &routerDialer{})
	g.anthropic = store

	// Settings page shows the API key section and explains that subscriptions sign in inside the workspace.
	page := onboardReq(g, http.MethodGet, "/quark8s/settings", email, "").Body.String()
	if !strings.Contains(page, "Claude (Anthropic) API key") || !strings.Contains(page, "claude auth login") {
		t.Fatalf("settings page missing Claude API key section or subscription note: %s", page)
	}

	// Invalid key is rejected without writing store or egress.
	w := workspacePost(g, "/quark8s/anthropic", email, "", url.Values{"key": {"sk-proj-not-anthropic-key"}})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "sk-ant-") || len(store.keys) != 0 || len(prov.egress) != 0 {
		t.Fatalf("bad key: code=%d store=%v egress=%v", w.Code, store.keys, prov.egress)
	}

	// Valid key saves to store first, then updates egress with AnthropicAPIKey=true.
	w = workspacePost(g, "/quark8s/anthropic", email, "", url.Values{"key": {testAnthropicKey}})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Saved.") || store.keys["jane"] != testAnthropicKey {
		t.Fatalf("save: code=%d store=%v body=%s", w.Code, store.keys, w.Body.String())
	}
	if strings.Contains(w.Body.String(), testAnthropicKey) {
		t.Fatal("key echoed back")
	}
	if len(prov.egressOpts) != 1 || !prov.egressOpts[0].AnthropicAPIKey {
		t.Fatalf("egress opts after save: %+v", prov.egressOpts)
	}

	// Remove fails if egress update fails: key is NOT deleted.
	prov.egressErr = errors.New("ate-api down")
	w = workspacePost(g, "/quark8s/anthropic", email, "", url.Values{"remove": {"1"}})
	if !strings.Contains(w.Body.String(), "still in use") || store.keys["jane"] != testAnthropicKey {
		t.Fatalf("remove egress fail: store=%v body=%s", store.keys, w.Body.String())
	}

	// Remove succeeds when egress succeeds: rules removed first, then key deleted.
	prov.egressErr = nil
	w = workspacePost(g, "/quark8s/anthropic", email, "", url.Values{"remove": {"1"}})
	if !strings.Contains(w.Body.String(), "Removed.") || store.keys["jane"] != "" {
		t.Fatalf("remove: store=%v body=%s", store.keys, w.Body.String())
	}
	if last := prov.egressOpts[len(prov.egressOpts)-1]; last.AnthropicAPIKey {
		t.Fatalf("egress opts after remove: %+v", last)
	}
}

func TestOpenAIKeySaveAndRemove(t *testing.T) {
	const email = "jane@example.org"
	reg := newMemRegistry(map[string]string{email: "jane"})
	prov := &fakeProv{}
	store := &memAPIKeys{keys: map[string]string{}}
	g := newGateway("X-Forwarded-Email", reg, prov, 8080, &routerDialer{})
	g.openai = store

	// Settings page shows the API key section and explains that subscriptions sign in inside the workspace.
	page := onboardReq(g, http.MethodGet, "/quark8s/settings", email, "").Body.String()
	if !strings.Contains(page, "Codex (OpenAI) API key") || !strings.Contains(page, "codex login --device-auth") {
		t.Fatalf("settings page missing Codex API key section or subscription note: %s", page)
	}

	// Invalid keys (including Anthropic and OpenRouter prefixes) are rejected without writing store or egress.
	for _, bad := range []string{"not-an-openai-key", testAnthropicKey, testOpenRouterKey} {
		w := workspacePost(g, "/quark8s/openai", email, "", url.Values{"key": {bad}})
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "OpenAI API key") || len(store.keys) != 0 || len(prov.egress) != 0 {
			t.Fatalf("bad key %q: code=%d store=%v egress=%v", bad, w.Code, store.keys, prov.egress)
		}
	}

	// Valid key saves to store first, then updates egress with OpenAIAPIKey=true.
	w := workspacePost(g, "/quark8s/openai", email, "", url.Values{"key": {testOpenAIKey}})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Saved.") || store.keys["jane"] != testOpenAIKey {
		t.Fatalf("save: code=%d store=%v body=%s", w.Code, store.keys, w.Body.String())
	}
	if strings.Contains(w.Body.String(), testOpenAIKey) {
		t.Fatal("key echoed back")
	}
	if len(prov.egressOpts) != 1 || !prov.egressOpts[0].OpenAIAPIKey {
		t.Fatalf("egress opts after save: %+v", prov.egressOpts)
	}

	// Remove fails if egress update fails: key is NOT deleted.
	prov.egressErr = errors.New("ate-api down")
	w = workspacePost(g, "/quark8s/openai", email, "", url.Values{"remove": {"1"}})
	if !strings.Contains(w.Body.String(), "still in use") || store.keys["jane"] != testOpenAIKey {
		t.Fatalf("remove egress fail: store=%v body=%s", store.keys, w.Body.String())
	}

	// Remove succeeds when egress succeeds: rules removed first, then key deleted.
	prov.egressErr = nil
	w = workspacePost(g, "/quark8s/openai", email, "", url.Values{"remove": {"1"}})
	if !strings.Contains(w.Body.String(), "Removed.") || store.keys["jane"] != "" {
		t.Fatalf("remove: store=%v body=%s", store.keys, w.Body.String())
	}
	if last := prov.egressOpts[len(prov.egressOpts)-1]; last.OpenAIAPIKey {
		t.Fatalf("egress opts after remove: %+v", last)
	}
}
