package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github-credential-provider/credprovider"

	"shared/db/dbtest"
	"shared/sealed"
)

func TestUserFromActor(t *testing.T) {
	s := &server{team: "acme"}
	for id, want := range map[string]string{
		"spiffe://substrate-actor.local/actor/acme-u-jesse/workspace": "jesse",
		"spiffe://substrate-actor.local/actor/acme-u-a-b/x":           "a-b",
	} {
		if got, err := s.userFromActor(id); err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", id, got, err, want)
		}
	}
	for _, id := range []string{
		"", "spiffe://cluster.local/ns/acme-u-jesse/sa/workspace", // pod identity, not an actor
		"spiffe://substrate-actor.local/actor/globex-u-jesse/workspace", // another team's user of the same name
		"spiffe://substrate-actor.local/actor/acme2-u-jesse/workspace",
		"spiffe://substrate-actor.local/actor/u-jesse/workspace",
		"spiffe://substrate-actor.local/actor/team-a/workspace", // not a user atespace
		"spiffe://substrate-actor.local/actor/acme-u-/workspace",
		"spiffe://substrate-actor.local/worker-for-actor/acme-u-jesse/workspace",
		"spiffe://substrate-actor.local/actor/acme-u-jesse/workspace/extra",
		"spiffe://substrate-actor.local/actor/acme-u-Jesse/workspace",
		"https://substrate-actor.local/actor/acme-u-jesse/workspace",
	} {
		if got, err := s.userFromActor(id); err == nil {
			t.Errorf("%q: accepted as user %q", id, got)
		}
	}
}

type fakeTokens map[string]string

func (f fakeTokens) Access(_ context.Context, user string) (string, error) {
	if user == "broken" {
		return "", errors.New("database down")
	}
	if tok, ok := f[user]; ok {
		return tok, nil
	}
	return "", errNotConnected
}

// fakeKeys holds API keys by "<kind>#<user>".
type fakeKeys map[string]string

func (f fakeKeys) APIKey(_ context.Context, user, kind string) (string, error) {
	if k, ok := f[kind+"#"+user]; ok {
		return k, nil
	}
	return "", errNoAPIKey
}

func TestFetchSecret(t *testing.T) {
	s := &server{team: "acme", tokens: fakeTokens{"jesse": "ghu_jesse", "other": "ghu_other"}, keys: fakeKeys{
		sealed.BobKey + "#jesse": "bob_jesse", sealed.KiroKey + "#jesse": "ksk_jesse", sealed.KiroKey + "#other": "ksk_other",
		sealed.AnthropicKey + "#jesse": "ant_jesse", sealed.OpenAIKey + "#jesse": "oai_jesse",
	}}
	fetch := func(actor, uri string) (string, codes.Code) {
		r, err := s.FetchSecret(context.Background(), &credprovider.FetchSecretRequest{Uri: uri, ActorSpiffeId: actor})
		return string(r.GetOpaqueBytes()), status.Code(err)
	}
	jesse := "spiffe://substrate-actor.local/actor/acme-u-jesse/workspace"
	if got, c := fetch(jesse, "ate-secret://acme.quark8s.internal/user-token/api"); c != codes.OK || got != "ghu_jesse" {
		t.Errorf("api: %q %v", got, c)
	}
	got, c := fetch(jesse, "ate-secret://acme.quark8s.internal/user-token/git-basic")
	dec, _ := base64.StdEncoding.DecodeString(got)
	if c != codes.OK || string(dec) != "x-access-token:ghu_jesse" {
		t.Errorf("git-basic: %q %v", dec, c)
	}
	if got, c := fetch(jesse, "ate-secret://acme.quark8s.internal/bob/api-key"); c != codes.OK || got != "bob_jesse" {
		t.Errorf("bob: %q %v", got, c)
	}
	if got, c := fetch(jesse, "ate-secret://acme.quark8s.internal/kiro/api-key"); c != codes.OK || got != "ksk_jesse" {
		t.Errorf("kiro: %q %v", got, c)
	}
	if got, c := fetch(jesse, "ate-secret://acme.quark8s.internal/anthropic/api-key"); c != codes.OK || got != "ant_jesse" {
		t.Errorf("anthropic: %q %v", got, c)
	}
	if got, c := fetch(jesse, "ate-secret://acme.quark8s.internal/openai/api-key"); c != codes.OK || got != "oai_jesse" {
		t.Errorf("openai: %q %v", got, c)
	}
	cases := []struct {
		actor, uri string
		want       codes.Code
	}{
		{"spiffe://substrate-actor.local/actor/acme-u-other/workspace", "ate-secret://acme.quark8s.internal/bob/api-key", codes.NotFound},
		{"spiffe://substrate-actor.local/actor/team-x/workspace", "ate-secret://acme.quark8s.internal/bob/api-key", codes.PermissionDenied},
		{"spiffe://substrate-actor.local/actor/acme-u-nobody/workspace", "ate-secret://acme.quark8s.internal/kiro/api-key", codes.NotFound},
		{"spiffe://substrate-actor.local/actor/team-x/workspace", "ate-secret://acme.quark8s.internal/kiro/api-key", codes.PermissionDenied},
		{"spiffe://substrate-actor.local/actor/acme-u-nobody/workspace", "ate-secret://acme.quark8s.internal/anthropic/api-key", codes.NotFound},
		{"spiffe://substrate-actor.local/actor/team-x/workspace", "ate-secret://acme.quark8s.internal/anthropic/api-key", codes.PermissionDenied},
		{"spiffe://substrate-actor.local/actor/acme-u-nobody/workspace", "ate-secret://acme.quark8s.internal/openai/api-key", codes.NotFound},
		{"spiffe://substrate-actor.local/actor/team-x/workspace", "ate-secret://acme.quark8s.internal/openai/api-key", codes.PermissionDenied},
		{jesse, "ate-secret://acme.quark8s.internal/kiro/other", codes.NotFound},
		{"spiffe://cluster.local/ns/agent-system/sa/workspace-gateway", "ate-secret://acme.quark8s.internal/user-token/api", codes.PermissionDenied},
		{"spiffe://substrate-actor.local/actor/team-x/workspace", "ate-secret://acme.quark8s.internal/user-token/api", codes.PermissionDenied},
		{"spiffe://substrate-actor.local/actor/acme-u-nobody/workspace", "ate-secret://acme.quark8s.internal/user-token/api", codes.NotFound},
		{jesse, "ate-secret://acme.quark8s.internal/user/other/api", codes.NotFound},
		{"spiffe://substrate-actor.local/actor/globex-u-jesse/workspace", "ate-secret://acme.quark8s.internal/user-token/api", codes.PermissionDenied},
		{jesse, "ate-secret://globex.quark8s.internal/user-token/api", codes.NotFound},
		{jesse, "ate-secret://acme.quark8s.internal.evil/user-token/api", codes.NotFound},
		{jesse, "/user-token/api", codes.NotFound},
		{jesse, "ate-secret://k8s.io/default/ns/s/k", codes.NotFound},
		{"spiffe://substrate-actor.local/actor/acme-u-broken/workspace", "ate-secret://acme.quark8s.internal/user-token/api", codes.Unavailable},
	}
	for _, tc := range cases {
		if got, c := fetch(tc.actor, tc.uri); c != tc.want || got != "" {
			t.Errorf("%s %s: %q %v, want %v", tc.actor, tc.uri, got, c, tc.want)
		}
	}
}

func TestParseTokenResponse(t *testing.T) {
	p, err := parseTokenResponse([]byte(`{"access_token":"ghu_x","expires_in":28800,"refresh_token":"ghr_y","refresh_token_expires_in":15897600,"token_type":"bearer","scope":""}`))
	if err != nil || p.Access != "ghu_x" || p.Refresh != "ghr_y" || p.AccessExpiresIn != 8*time.Hour {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := parseTokenResponse([]byte(`{"error":"bad_refresh_token","error_description":"x"}`)); !errors.Is(err, errBadRefresh) {
		t.Fatalf("bad_refresh_token: %v", err)
	}
	if _, err := parseTokenResponse([]byte(`{"access_token":"gho_x","token_type":"bearer"}`)); err == nil {
		t.Fatal("non-expiring token accepted")
	}
}

// memStore implements the store's conditional semantics (its WHERE clauses) in memory.
type memStore struct {
	mu   sync.Mutex
	recs map[string]record
}

func (m *memStore) Get(_ context.Context, user string) (*record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.recs[user]
	if !ok {
		return nil, nil
	}
	return &r, nil
}

func (m *memStore) Lease(_ context.Context, user string, v int64, until, now time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.recs[user]
	if r.Version != v || !r.LeaseUntil.Before(now) {
		return false, nil
	}
	r.LeaseUntil = until
	m.recs[user] = r
	return true, nil
}

func (m *memStore) SaveRefreshed(_ context.Context, user string, v int64, nr record) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.recs[user].Version != v {
		return false, nil
	}
	nr.Version = v + 1
	m.recs[user] = nr
	return true, nil
}

func (m *memStore) MarkReauth(_ context.Context, user string, v int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.recs[user]
	if r.Version == v {
		r.Reauth, r.LeaseUntil = true, time.Time{}
		m.recs[user] = r
	}
	return nil
}

// fakeGitHub enforces single-use refresh tokens: reusing one fails, like GitHub's bad_refresh_token.
type fakeGitHub struct {
	mu    sync.Mutex
	valid map[string]bool
	calls atomic.Int32
	n     int
}

func (g *fakeGitHub) Refresh(_ context.Context, rt string) (tokenPair, error) {
	g.calls.Add(1)
	time.Sleep(50 * time.Millisecond) // widen the race window
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.valid[rt] {
		return tokenPair{}, errBadRefresh
	}
	delete(g.valid, rt)
	g.n++
	nr := fmt.Sprintf("ghr_%d", g.n)
	g.valid[nr] = true
	return tokenPair{Access: fmt.Sprintf("ghu_%d", g.n), Refresh: nr, AccessExpiresIn: 8 * time.Hour, RefreshExpires: 180 * 24 * time.Hour}, nil
}

func TestRefreshRotationConcurrent(t *testing.T) {
	now := time.Now()
	st := &memStore{recs: map[string]record{"jesse": {Version: 1, Access: "ghu_old", Refresh: "ghr_0",
		AccessExp: now.Add(-time.Minute), RefreshExp: now.Add(time.Hour)}}}
	gh := &fakeGitHub{valid: map[string]bool{"ghr_0": true}}
	replicas := []*tokens{newTokens(st, gh, "a"), newTokens(st, gh, "b")} // two pods sharing the table
	for _, r := range replicas {
		r.pollEvery = 5 * time.Millisecond
	}
	var wg sync.WaitGroup
	got := make([]string, 40)
	errs := make([]error, 40)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second) // atenet-egress injectionTimeout
			defer cancel()
			got[i], errs[i] = replicas[i%2].Access(ctx, "jesse")
		}()
	}
	wg.Wait()
	for i := range got {
		if errs[i] != nil || got[i] != "ghu_1" {
			t.Fatalf("caller %d: %q %v", i, got[i], errs[i])
		}
	}
	if c := gh.calls.Load(); c != 1 {
		t.Fatalf("github refresh called %d times, want 1", c)
	}
	r, _ := st.Get(context.Background(), "jesse")
	if r.Refresh != "ghr_1" || r.Version != 2 || !gh.valid[r.Refresh] {
		t.Fatalf("stored %+v; the persisted refresh token must be the live one", r)
	}
}

func TestRefreshEarlyDoesNotBlock(t *testing.T) {
	now := time.Now()
	st := &memStore{recs: map[string]record{"jesse": {Version: 1, Access: "ghu_old", Refresh: "ghr_0",
		AccessExp: now.Add(10 * time.Minute), RefreshExp: now.Add(time.Hour)}}}
	gh := &fakeGitHub{valid: map[string]bool{"ghr_0": true}}
	tk := newTokens(st, gh, "a")
	if tok, err := tk.Access(context.Background(), "jesse"); err != nil || tok != "ghu_old" {
		t.Fatalf("%q %v", tok, err) // still valid: served at once, refresh runs behind
	}
	tk.Wait()
	if tok, _ := tk.Access(context.Background(), "jesse"); tok != "ghu_1" {
		t.Fatalf("after background refresh: %q", tok)
	}
}

func TestRefreshRejectedNeedsReauth(t *testing.T) {
	now := time.Now()
	st := &memStore{recs: map[string]record{"jesse": {Version: 1, Access: "ghu_old", Refresh: "ghr_revoked",
		AccessExp: now.Add(-time.Minute), RefreshExp: now.Add(time.Hour)}}}
	tk := newTokens(st, &fakeGitHub{valid: map[string]bool{}}, "a")
	if _, err := tk.Access(context.Background(), "jesse"); !errors.Is(err, errReauth) {
		t.Fatalf("got %v, want errReauth", err)
	}
	if _, err := tk.Access(context.Background(), "nobody"); !errors.Is(err, errNotConnected) {
		t.Fatalf("got %v, want errNotConnected", err)
	}
}

// A user who reconnects while a refresh is in flight keeps the new authorization; the refresh result is dropped.
func TestReconnectWinsOverRefresh(t *testing.T) {
	st := &memStore{recs: map[string]record{"jesse": {Version: 1, Refresh: "ghr_0"}}}
	if ok, _ := st.Lease(context.Background(), "jesse", 1, time.Now().Add(time.Minute), time.Now()); !ok {
		t.Fatal("lease")
	}
	st.recs["jesse"] = record{Version: 2, Access: "ghu_new_connect"} // workspace-gateway callback
	if ok, _ := st.SaveRefreshed(context.Background(), "jesse", 1, record{Access: "ghu_refreshed"}); ok {
		t.Fatal("stale refresh overwrote a newer connect")
	}
}

func testStore(t *testing.T) *pgStore {
	t.Helper()
	box, err := sealed.New(sealed.NewKey("k1"))
	if err != nil {
		t.Fatal(err)
	}
	st := &pgStore{db: dbtest.New(t), box: box}
	for _, u := range []string{"jesse", "mallory"} {
		dbtest.Exec(t, st.db, `INSERT INTO users (id, email) VALUES ($1, $1 || '@example.com')`, u)
	}
	return st
}

func TestAPIKeyStore(t *testing.T) {
	st, ctx := testStore(t), context.Background()
	save := func(user, kind string, ct []byte) {
		dbtest.Exec(t, st.db, `INSERT INTO api_keys (user_id, kind, ciphertext) VALUES ($1, $2, $3)`, user, kind, ct)
	}
	bob := st.box.Seal(sealed.BobKey, "jesse", []byte("bob_secret"))
	save("jesse", sealed.BobKey, bob)
	if got, err := st.APIKey(ctx, "jesse", sealed.BobKey); err != nil || got != "bob_secret" {
		t.Errorf("jesse's Bob key: %q %v", got, err)
	}
	if _, err := st.APIKey(ctx, "jesse", sealed.KiroKey); !errors.Is(err, errNoAPIKey) {
		t.Errorf("no Kiro key: %v", err)
	}
	save("mallory", sealed.BobKey, bob) // copied from jesse's row
	save("jesse", sealed.OpenAIKey, bob)
	for user, kind := range map[string]string{"mallory": sealed.BobKey, "jesse": sealed.OpenAIKey} {
		if got, err := st.APIKey(ctx, user, kind); err == nil || errors.Is(err, errNoAPIKey) {
			t.Errorf("%s's copied %s opened: %q %v", user, kind, got, err)
		}
	}
}

func TestGitHubTokenStore(t *testing.T) {
	st, ctx := testStore(t), context.Background()
	now := time.Now().Truncate(time.Second)
	if r, err := st.Get(ctx, "jesse"); r != nil || err != nil {
		t.Fatalf("never connected: %+v %v", r, err)
	}
	dbtest.Exec(t, st.db, `INSERT INTO github_tokens (user_id, login, github_id, ciphertext, access_exp, refresh_exp)
		VALUES ('jesse', 'octo', 1, $1, $2, $3)`,
		st.box.Seal(sealed.GitHubToken, "jesse", []byte(`{"access_token":"ghu_0","refresh_token":"ghr_0"}`)), now, now.Add(time.Hour))
	r, err := st.Get(ctx, "jesse")
	if err != nil || r.Access != "ghu_0" || r.Refresh != "ghr_0" || r.Version != 1 || !r.AccessExp.Equal(now) || !r.LeaseUntil.IsZero() {
		t.Fatalf("Get: %+v %v", r, err)
	}
	must := func(what string, want bool) func(bool, error) {
		return func(got bool, err error) {
			t.Helper()
			if err != nil || got != want {
				t.Errorf("%s: %v %v, want %v", what, got, err, want)
			}
		}
	}
	must("first lease", true)(st.Lease(ctx, "jesse", 1, now.Add(time.Minute), now))
	must("lease while one is live", false)(st.Lease(ctx, "jesse", 1, now.Add(time.Minute), now))
	must("lease after it ended", true)(st.Lease(ctx, "jesse", 1, now.Add(3*time.Minute), now.Add(2*time.Minute)))
	must("lease of another version", false)(st.Lease(ctx, "jesse", 2, now.Add(time.Hour), now.Add(10*time.Minute)))
	must("stale save", false)(st.SaveRefreshed(ctx, "jesse", 7, record{Access: "x"}))
	must("save", true)(st.SaveRefreshed(ctx, "jesse", 1, record{Access: "ghu_1", Refresh: "ghr_1", AccessExp: now, RefreshExp: now}))
	if err := st.MarkReauth(ctx, "jesse", 1); err != nil { // the version moved: no effect
		t.Fatal(err)
	}
	if r, err = st.Get(ctx, "jesse"); err != nil || r.Access != "ghu_1" || r.Version != 2 || r.Reauth || !r.LeaseUntil.IsZero() {
		t.Fatalf("after the refresh: %+v %v", r, err)
	}
	if err := st.MarkReauth(ctx, "jesse", 2); err != nil {
		t.Fatal(err)
	}
	if r, _ = st.Get(ctx, "jesse"); !r.Reauth {
		t.Error("not marked for reauthorization")
	}
}

func TestDynamicAppSecretAndStore(t *testing.T) {
	st, ctx, dir := testStore(t), context.Background(), t.TempDir()
	src := newDynamicAppSecret(st, dir)
	write := func(name, v string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want := func(id, secret string) {
		t.Helper()
		if got, err := src.Current(ctx); err != nil || got.ClientID != id || got.ClientSecret != secret {
			t.Fatalf("got (%+v, %v), want %s/%s", got, err, id, secret)
		}
	}
	if _, err := src.Current(ctx); err == nil {
		t.Fatal("expected an error when unconfigured")
	}
	// A GitOps Secret, with the client ID from the environment, then from the Secret.
	src.envCID = "cid-env"
	write("client-secret", "sec-dir")
	want("cid-env", "sec-dir")
	write("client-id", "cid-file")
	want("cid-file", "sec-dir")
	// What an admin set up in the browser comes first.
	dbtest.Exec(t, st.db, `INSERT INTO github_app (slug, client_id, ciphertext) VALUES ('app', 'cid-admin', $1)`,
		st.box.Seal(sealed.GitHubApp, "", []byte("sec-admin")))
	want("cid-admin", "sec-admin")
}
