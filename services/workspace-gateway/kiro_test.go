package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	ateapi "go.ate.dev/substrate/api/ateapi/v1"
	"google.golang.org/protobuf/proto"
)

const (
	kiroURI     = "ate-secret://acme.quark8s.internal/kiro/api-key"
	testKiroKey = "ksk_synthetic0123456789abcdef"
)

// kiroHosts are the hostnames that get the Kiro key, from egress-rules-kiro-api-key.yaml. Changing them is changing
// where a user's key may go: update this list with the file, never to make the test pass.
var kiroHosts = []string{"management.us-east-1.kiro.dev", "runtime.us-east-1.kiro.dev",
	"management.eu-central-1.kiro.dev", "runtime.eu-central-1.kiro.dev"}

func realManifests() *ateProvisioner {
	return &ateProvisioner{templateDir: testTemplates, egressFile: testTemplates + "/egress-policy.yaml"}
}

// kiroRules are pol's rules that send the Kiro key.
func kiroRules(pol *ateapi.EgressPolicy) []*ateapi.EgressRule {
	var out []*ateapi.EgressRule
	for _, r := range pol.GetRules() {
		for _, h := range r.GetHttps().GetEffects().GetReplaceHeaders() {
			if h.GetCredentialUri() == kiroURI {
				out = append(out, r)
			}
		}
	}
	return out
}

// The Kiro rule is in a policy only for a user with a saved key, in every persona, and sends the key only to Kiro's
// commercial-region hosts as "Authorization: Bearer <key>".
func TestEgressPolicyKiroRules(t *testing.T) {
	p, ref := realManifests(), actorRef{"acme-u-jane", "workspace"}
	for _, persona := range []string{"base", "engineering", "bedrock-users"} {
		without, err := p.egressPolicy(ref, persona, egressOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if r := kiroRules(without); len(r) != 0 {
			t.Errorf("%s without a key: Kiro rules %v", persona, r)
		}
		with, err := p.egressPolicy(ref, persona, egressOptions{KiroAPIKey: true})
		if err != nil {
			t.Fatal(err)
		}
		rules := kiroRules(with)
		if len(rules) != 1 {
			t.Fatalf("%s with a key: %d Kiro rules", persona, len(rules))
		}
		https := rules[0].GetHttps()
		if !slices.Equal(https.GetHostnames(), kiroHosts) {
			t.Errorf("%s: Kiro key goes to %v, want %v", persona, https.GetHostnames(), kiroHosts)
		}
		hs := https.GetEffects().GetReplaceHeaders()
		if len(hs) != 1 || hs[0].GetHeader() != "Authorization" || hs[0].GetPrefix() != "Bearer " {
			t.Errorf("%s: header %v", persona, hs)
		}
		for _, h := range https.GetHostnames() {
			if strings.Contains(h, "*") || strings.Contains(h, "us-gov") || h == "app.kiro.dev" {
				t.Errorf("%s: %q gets the key", persona, h)
			}
		}
		// The rest of the policy is the same with and without the key.
		if len(with.GetRules()) != len(without.GetRules())+1 || !proto.Equal(with.GetRules()[0], without.GetRules()[0]) {
			t.Errorf("%s: %d rules with, %d without", persona, len(with.GetRules()), len(without.GetRules()))
		}
		if m := with.GetMetadata(); m.GetAtespace() != "acme-u-jane" || m.GetName() != actorEgressPolicyName {
			t.Errorf("%s: metadata %v", persona, m)
		}
	}
	// A missing rules file fails the policy instead of leaving the key out silently.
	p.egressFile = t.TempDir() + "/egress-policy.yaml"
	if _, err := p.egressPolicy(ref, "base", egressOptions{KiroAPIKey: true}); err == nil {
		t.Error("policy built without its files")
	}
}

func TestPutEgressPolicy(t *testing.T) {
	ref := actorRef{"acme-u-jane", "workspace"}
	newProv := func(fc *fakeControl) *ateProvisioner {
		p := realManifests()
		p.control = func() (ateapi.ControlClient, func(), error) { return fc, func() {}, nil }
		return p
	}
	// An actor without a policy gets one created.
	fc := &fakeControl{}
	if err := newProv(fc).EgressPolicy(context.Background(), ref, "engineering", egressOptions{KiroAPIKey: true}); err != nil {
		t.Fatal(err)
	}
	if len(kiroRules(fc.pol)) != 1 || !slices.Contains(fc.calls, "egress:acme-u-jane/workspace") {
		t.Fatalf("create: %v %v", fc.calls, fc.pol)
	}
	// An existing one is replaced in place, through a concurrent write, with its uid and version.
	fc.calls, fc.conflicts = nil, 1
	if err := newProv(fc).EgressPolicy(context.Background(), ref, "engineering", egressOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(kiroRules(fc.pol)) != 0 || fc.pol.GetMetadata().GetUid() != "uid-1" {
		t.Fatalf("update: %v %v", fc.calls, fc.pol)
	}
	if got := strings.Join(fc.calls, " "); got != "get-egress update-egress:acme-u-jane/workspace get-egress update-egress:acme-u-jane/workspace" {
		t.Fatalf("calls %q", got)
	}
	// Conflicts every time: gives up with the error.
	fc.conflicts = 10
	if err := newProv(fc).EgressPolicy(context.Background(), ref, "engineering", egressOptions{}); err == nil {
		t.Fatal("endless conflicts succeeded")
	}
	// No actor (yet): nothing to do; Provision gives it its policy.
	fc = &fakeControl{noActor: true}
	if err := newProv(fc).EgressPolicy(context.Background(), ref, "engineering", egressOptions{KiroAPIKey: true}); err != nil || len(fc.calls) != 0 {
		t.Fatalf("no actor: %v %v", err, fc.calls)
	}
	// A template name alone must never grant Bedrock.
	fc = &fakeControl{actorTemplate: "workspace-bedrock-users-v3"}
	if err := newProv(fc).EgressPolicy(context.Background(), ref, "base", egressOptions{KiroAPIKey: true}); err != nil {
		t.Fatal(err)
	}
	hasBedrock := false
	for _, r := range fc.pol.GetRules() {
		for _, h := range r.GetHttp().GetHostnames() {
			if strings.Contains(h, "bedrock-proxy") {
				hasBedrock = true
			}
		}
	}
	if hasBedrock || len(kiroRules(fc.pol)) != 1 {
		t.Fatalf("unexpected Bedrock or Kiro rules: bedrock=%v kiro=%d", hasBedrock, len(kiroRules(fc.pol)))
	}
	// Provision replaces a policy left by an earlier run, so it matches the user's settings now.
	fc = &fakeControl{state: ateapi.ActorState_ACTOR_STATE_RUNNING}
	p := newProv(fc)
	p.pollEvery = time.Millisecond
	for _, kiro := range []bool{false, true} {
		if err := p.Provision(context.Background(), ref, "engineering", egressOptions{KiroAPIKey: kiro}); err != nil {
			t.Fatal(err)
		}
	}
	if len(kiroRules(fc.pol)) != 1 || !slices.Contains(fc.calls, "update-egress:acme-u-jane/workspace") {
		t.Fatalf("re-provision: %v", fc.calls)
	}
}

func kiroForm(g http.Handler, email, origin string, v url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/quark8s/kiro", strings.NewReader(v.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Host = "t4.example"
	r.Header.Set("X-Forwarded-Email", email)
	r.Header.Set("Origin", origin)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestKiroKeyForm(t *testing.T) {
	const email, origin = "jane.doe@example.org", "https://t4.example"
	reg := newMemRegistry(map[string]string{email: "jane-doe"})
	prov := &fakeProv{}
	g := newGateway("X-Forwarded-Email", reg, prov, 8080, &routerDialer{})
	main, _ := reg.Lookup(context.Background(), email)
	x, err := reg.ClaimExtra(context.Background(), main, "tester", "engineering", workspaceConfig{Orchestrator: "quark"})
	if err != nil {
		t.Fatal(err)
	}
	_ = reg.SetExtraStatus(context.Background(), x.User, x.Name, statusReady, "")
	reg.ws[email].Persona = "engineering"

	if w := onboardReq(g, http.MethodGet, "/quark8s/settings", email, ""); strings.Contains(w.Body.String(), "Kiro API key") {
		t.Fatal("form shown without a key store")
	}
	if w := kiroForm(g, email, origin, url.Values{"key": {testKiroKey}}); w.Code != http.StatusForbidden {
		t.Fatalf("endpoint without a key store: %d", w.Code)
	}
	st := &memAPIKeys{keys: map[string]string{}}
	g.kiro = st
	if w := onboardReq(g, http.MethodGet, "/quark8s/settings", email, ""); !strings.Contains(w.Body.String(), "Kiro API key") ||
		!strings.Contains(w.Body.String(), `href="/quark8s/settings#kiro"`) {
		t.Fatalf("no form: %s", w.Body)
	}
	if w := kiroForm(g, email, "https://evil.example", url.Values{"key": {testKiroKey}}); w.Code != http.StatusForbidden {
		t.Fatalf("cross-origin: %d", w.Code)
	}
	for _, bad := range []string{"", "ksk_short", "bob_live_0123456789abcdef", "ksk_has space inside the key",
		"ksk_line\r\nX-Injected: 1aaaaaaaaaaaaa", "ksk_" + strings.Repeat("a", 509)} {
		if w := kiroForm(g, email, origin, url.Values{"key": {bad}}); !strings.Contains(w.Body.String(), "look like a Kiro API key") {
			t.Fatalf("%q accepted: %s", bad, w.Body)
		}
	}
	if len(st.keys) != 0 || len(prov.egress) != 0 {
		t.Fatal("rejected forms stored a key or changed a policy")
	}

	// Save: the key, then the Kiro rules on every workspace of the user.
	w := kiroForm(g, email, origin, url.Values{"key": {" " + testKiroKey + "\n"}})
	if !strings.Contains(w.Body.String(), "Saved. kiro-cli") || !strings.Contains(w.Body.String(), "Remove key") || st.keys["jane-doe"] != testKiroKey {
		t.Fatalf("save: %v %s", st.keys, w.Body)
	}
	if strings.Contains(w.Body.String(), testKiroKey) {
		t.Fatal("key echoed back")
	}
	want := []string{"acme-u-jane-doe/workspace engineering kiro=true", "acme-u-jane-doe/tester engineering kiro=true"}
	if !slices.Equal(prov.egress, want) {
		t.Fatalf("egress %v, want %v", prov.egress, want)
	}

	// Remove: the rules come out first; if that fails, the key stays (and the page keeps its saved timestamp).
	savedAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	reg.ws[email].KiroKeySaved = savedAt
	prov.egress, prov.egressErr = nil, errors.New("ate-api down")
	if w := kiroForm(g, email, origin, url.Values{"remove": {"1"}}); !strings.Contains(w.Body.String(), "still in use") ||
		st.keys["jane-doe"] != testKiroKey || !strings.Contains(w.Body.String(), "Remove key") ||
		!strings.Contains(w.Body.String(), "2026-12-01 10:00 UTC") {
		t.Fatalf("failed remove: %v %s", st.keys, w.Body)
	}
	prov.egress, prov.egressErr = nil, nil
	if w := kiroForm(g, email, origin, url.Values{"remove": {"1"}}); !strings.Contains(w.Body.String(), "Removed.") || len(st.keys) != 0 {
		t.Fatalf("remove: %v %s", st.keys, w.Body)
	}
	if want := []string{"acme-u-jane-doe/workspace engineering kiro=false", "acme-u-jane-doe/tester engineering kiro=false"}; !slices.Equal(prov.egress, want) {
		t.Fatalf("egress %v, want %v", prov.egress, want)
	}

	// Saved, but the policy push failed: the key is kept and the page asks to save again.
	prov.egressErr = errors.New("ate-api down")
	if w := kiroForm(g, email, origin, url.Values{"key": {testKiroKey}}); !strings.Contains(w.Body.String(), "Save it again") ||
		st.keys["jane-doe"] != testKiroKey {
		t.Fatalf("failed push: %s", w.Body)
	}
	prov.egressErr, st.err = nil, errors.New("kms down")
	prov.egress = nil
	if w := kiroForm(g, email, origin, url.Values{"key": {testKiroKey}}); !strings.Contains(w.Body.String(), "Saving failed") || len(prov.egress) != 0 {
		t.Fatalf("kms failure: %v %s", prov.egress, w.Body)
	}

	if w := kiroForm(g, "nobody@example.org", origin, url.Values{"key": {testKiroKey}}); !strings.Contains(w.Body.String(), "don't have a workspace") {
		t.Fatalf("no workspace: %s", w.Body)
	}
	reg.ws[email].Status = statusCreating
	if w := kiroForm(g, email, origin, url.Values{"key": {testKiroKey}}); !strings.Contains(w.Body.String(), "ready yet") {
		t.Fatalf("not ready: %s", w.Body)
	}
	for i, want := range []string{"saved", "failed", "removed", "failed", "failed"} {
		if e := reg.logs[i]; e.Action != "kiro-key" || e.Result != want || strings.Contains(e.Detail, testKiroKey) {
			t.Errorf("log %d = %+v", i, e)
		}
	}
}

// New workspaces, main and extra, are provisioned with the owner's Kiro setting.
func TestProvisionUsesOwnerKiroKey(t *testing.T) {
	if (ownerEgress(&workspace{}) != egressOptions{}) {
		t.Error("no key: Kiro rules")
	}
	if !ownerEgress(&workspace{KiroKeySaved: time.Unix(1, 0)}).KiroAPIKey {
		t.Error("saved key: no Kiro rules")
	}
	prov := &fakeProv{}
	g := newGateway("X-Forwarded-Email", newMemRegistry(nil), prov, 8080, &routerDialer{})
	g.provision("jane.doe@example.org", &workspace{User: "jane-doe", Ref: actorRef{"acme-u-jane-doe", actorName}, KiroKeySaved: time.Unix(1, 0)})
	g.provisionExtra(&workspace{User: "jane-doe", Email: "jane.doe@example.org"}, &workspace{User: "jane-doe", Name: "x", Ref: actorRef{"acme-u-jane-doe", "x"}})
	if want := []egressOptions{{KiroAPIKey: true}, {}}; !slices.Equal(prov.provOpts, want) {
		t.Fatalf("provision options %v, want %v", prov.provOpts, want)
	}
}
