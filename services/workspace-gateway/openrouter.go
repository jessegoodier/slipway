package main

// Per-user OpenRouter API key (POST /quark8s/openrouter). It is stored sealed
// (apikeys.go) and never enters the workspace. Saving it adds egress-rules-openrouter.yaml to the egress policy of every
// workspace the user has (egressPolicy, provision.go): atenet-egress then replaces the `Authorization: Bearer ...`
// header on OpenRouter's hosts with the real key from github-credential-provider (ate-secret://.../openrouter/api-key).
// Removing it takes the rules out again so OpenRouter traffic falls back to normal tls_passthrough.

import (
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// openrouterKey: OpenRouter API keys start with sk-or- (e.g. sk-or-v1-...). The rest is printable ASCII without spaces,
// since egress puts it into an HTTP header.
var openrouterKey = regexp.MustCompile(`^sk-or-[\x21-\x7e]{16,506}$`)

func (g *gateway) saveOpenRouterKey(w http.ResponseWriter, r *http.Request, email string) {
	ctx := r.Context()
	ws, err := g.reg.Lookup(ctx, email)
	if err != nil || ws == nil {
		g.render(w, email, ws, errText(err, "You don't have a workspace yet."))
		return
	}
	if ws.Status != statusReady {
		g.render(w, email, ws, "Your workspace isn't ready yet. Try again once it is.")
		return
	}
	e := requestLog{User: ws.User, Email: email, Action: "openrouter-key", Result: "saved", Ref: ws.Ref}
	failed := "Saving failed. Try again."
	if r.PostFormValue("remove") == "1" {
		// Rules out first, then the key: if this stops halfway, the key is still saved and still used (the page
		// says so), instead of rules left behind that fail every OpenRouter request with 403.
		e.Result, failed = "removed", "Removing failed. Your key is still in use. Try again."
		prev := ws.OpenRouterKeySaved
		ws.OpenRouterKeySaved = time.Time{}
		if err = g.applyEgress(ctx, ws, ownerEgress(ws)); err == nil {
			err = g.openrouter.DeleteKey(ctx, ws.User)
		}
		if err != nil { // the record still has openrouter_ct; show it as saved
			if prev.IsZero() {
				prev = time.Now()
			}
			ws.OpenRouterKeySaved = prev
		}
	} else {
		key := strings.TrimSpace(r.PostFormValue("key"))
		if !openrouterKey.MatchString(key) {
			g.render(w, email, ws, "That doesn't look like an OpenRouter API key (sk-or- and 16-506 more characters, no spaces).")
			return
		}
		// Key first, then the rules, so egress never asks for a key that isn't there.
		if err = g.openrouter.SaveKey(ctx, ws.User, key); err == nil {
			ws.OpenRouterKeySaved = time.Now()
			if err = g.applyEgress(ctx, ws, ownerEgress(ws)); err != nil {
				failed = "Your key is saved, but turning it on for your workspace failed. Save it again to retry."
			}
		}
	}
	if err != nil {
		slog.Error("openrouter key", "user", ws.User, "err", err)
		e.Result, e.Detail = "failed", err.Error()
		g.log(e)
		g.render(w, email, ws, failed)
		return
	}
	g.log(e)
	notice := "Saved. Egress injects this key on OpenRouter requests from your workspaces."
	if e.Result == "removed" {
		notice = "Removed. Egress no longer injects an OpenRouter key for your workspaces."
	}
	g.renderNotice(w, email, ws, "", notice)
}
