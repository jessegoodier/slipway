package main

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

var (
	errNotConnected = errors.New("github not connected")
	errReauth       = errors.New("github authorization expired; reconnect at /quark8s/github/connect")
)

// record is one user's GitHub authorization (github_tokens).
type record struct {
	Version               int64 // bumped by every token write; the conditional-write key
	Access, Refresh       string
	AccessExp, RefreshExp time.Time
	LeaseUntil            time.Time // a replica is refreshing until then
	Reauth                bool      // refresh token rejected or expired: the user must connect again
}

type store interface {
	Get(ctx context.Context, user string) (*record, error) // nil, nil when the user never connected
	// Lease claims the right to refresh version for the given time. False if the version moved or a lease is live.
	Lease(ctx context.Context, user string, version int64, until, now time.Time) (bool, error)
	// SaveRefreshed stores the new pair as version+1 and drops the lease. False if the version moved (the user
	// connected again meanwhile; that newer authorization wins).
	SaveRefreshed(ctx context.Context, user string, version int64, r record) (bool, error)
	// MarkReauth flags version as unusable; no-op if the version moved. Does not bump the version, so a concurrent
	// successful SaveRefreshed always wins.
	MarkReauth(ctx context.Context, user string, version int64) error
}

type tokenPair struct {
	Access, Refresh                 string
	AccessExpiresIn, RefreshExpires time.Duration
}

type refresher interface {
	Refresh(ctx context.Context, refreshToken string) (tokenPair, error) // errBadRefresh if GitHub rejects the token
}

var errBadRefresh = errors.New("refresh token rejected")

// tokens hands out a user's access token, refreshing it with GitHub's single-use refresh tokens: one refresh per
// version across all replicas (a lease in the database), the new refresh token persisted before the new access token is used.
type tokens struct {
	store     store
	gh        refresher
	now       func() time.Time
	owner     string
	early     time.Duration // refresh in the background when less than this is left (requests don't wait)
	minLeft   time.Duration // below this the request waits for the refresh
	leaseFor  time.Duration
	pollEvery time.Duration

	mu       sync.Mutex
	inflight map[string]chan struct{}
	wg       sync.WaitGroup // running refreshes; Wait on shutdown so a spent refresh token's successor is persisted
}

func (t *tokens) Wait() { t.wg.Wait() }

func newTokens(s store, gh refresher, owner string) *tokens {
	return &tokens{store: s, gh: gh, now: time.Now, owner: owner, early: 30 * time.Minute, minLeft: time.Minute,
		leaseFor: 45 * time.Second, pollEvery: 200 * time.Millisecond, inflight: map[string]chan struct{}{}}
}

func (t *tokens) Access(ctx context.Context, user string) (string, error) {
	for {
		r, err := t.store.Get(ctx, user)
		if err != nil {
			return "", err
		}
		if r == nil {
			return "", errNotConnected
		}
		now := t.now()
		left := r.AccessExp.Sub(now)
		canRefresh := !r.Reauth && now.Before(r.RefreshExp)
		if left > t.early || (!canRefresh && left > 0) {
			return r.Access, nil
		}
		if !canRefresh {
			return "", errReauth
		}
		done := t.startRefresh(user, r)
		if left > t.minLeft {
			return r.Access, nil
		}
		select {
		case <-done:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

// startRefresh runs at most one refresh per user per process. It is detached from the request: a refresh that has
// spent the old refresh token must always get to persist the new one, even if the caller gave up.
func (t *tokens) startRefresh(user string, r *record) <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	if ch, ok := t.inflight[user]; ok {
		return ch
	}
	ch := make(chan struct{})
	t.inflight[user] = ch
	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		defer func() {
			t.mu.Lock()
			delete(t.inflight, user)
			t.mu.Unlock()
			close(ch)
		}()
		ctx, cancel := context.WithTimeout(context.Background(), t.leaseFor)
		defer cancel()
		t.refresh(ctx, user, r)
	}()
	return ch
}

func (t *tokens) refresh(ctx context.Context, user string, r *record) {
	now := t.now()
	ok, err := t.store.Lease(ctx, user, r.Version, now.Add(t.leaseFor), now)
	if err != nil {
		slog.Error("refresh lease", "user", user, "err", err)
		t.sleep(ctx, time.Second) // don't spin callers on a store outage
		return
	}
	if !ok { // another replica is refreshing (or already did): wait until the version moves or its lease ends
		t.waitForOther(ctx, user, r.Version)
		return
	}
	p, err := t.gh.Refresh(ctx, r.Refresh)
	if errors.Is(err, errBadRefresh) {
		t.markReauth(ctx, user, r.Version, "refresh token rejected")
		return
	}
	if err != nil {
		// Unknown outcome: GitHub may have spent the refresh token. The lease expires on its own and the next attempt
		// either works or gets bad_refresh_token (then the user reconnects).
		slog.Error("refresh", "user", user, "err", err)
		return
	}
	nr := record{Access: p.Access, Refresh: p.Refresh, AccessExp: now.Add(p.AccessExpiresIn), RefreshExp: now.Add(p.RefreshExpires)}
	// The old refresh token is spent; the new one exists only here. Retry the write until the lease runs out.
	for attempt := 0; ; attempt++ {
		saved, err := t.store.SaveRefreshed(ctx, user, r.Version, nr)
		if err == nil {
			if saved {
				slog.Info("refreshed", "user", user, "access_expires", nr.AccessExp.UTC().Format(time.RFC3339))
			} else {
				slog.Info("refresh discarded: user reconnected meanwhile", "user", user)
			}
			return
		}
		slog.Error("persist refreshed token", "user", user, "attempt", attempt, "err", err)
		if !t.sleep(ctx, time.Duration(attempt+1)*200*time.Millisecond) {
			slog.Error("refreshed token lost; user must reconnect", "user", user)
			return
		}
	}
}

func (t *tokens) markReauth(ctx context.Context, user string, version int64, why string) {
	slog.Warn("github reauthorization required", "user", user, "reason", why)
	if err := t.store.MarkReauth(ctx, user, version); err != nil {
		slog.Error("mark reauth", "user", user, "err", err)
	}
}

func (t *tokens) waitForOther(ctx context.Context, user string, version int64) {
	for t.sleep(ctx, t.pollEvery) {
		r, err := t.store.Get(ctx, user)
		if err != nil || r == nil || r.Version != version || r.Reauth || !t.now().Before(r.LeaseUntil) {
			return
		}
	}
}

func (t *tokens) sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
