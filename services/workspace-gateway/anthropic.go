package main

// Per-user Anthropic API key (POST /quark8s/anthropic). It is stored sealed
// (apikeys.go) and never enters the workspace. Saving it adds egress-rules-anthropic.yaml to the egress policy of
// every workspace the user has (egressPolicy, provision.go): atenet-egress then replaces the `x-api-key` header on
// api.anthropic.com with the real key from github-credential-provider (ate-secret://.../anthropic/api-key). Removing
// it takes the rules out again so api.anthropic.com returns to normal tls_passthrough (for `claude auth login`
// subscription sign-ins).

import (
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// anthropicKey: Anthropic API keys start with sk-ant- (e.g. sk-ant-api03-...). The rest is printable ASCII without
// spaces, since egress puts it into an HTTP header.
var anthropicKey = regexp.MustCompile(`^sk-ant-[\x21-\x7e]{16,505}$`)

func (g *gateway) saveAnthropicKey(w http.ResponseWriter, r *http.Request, email string) {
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
	e := requestLog{User: ws.User, Email: email, Action: "anthropic-key", Result: "saved", Ref: ws.Ref}
	failed := "Saving failed. Try again."
	if r.PostFormValue("remove") == "1" {
		// Rules out first, then the key: if this stops halfway, the key is still saved and still used (the page
		// says so), instead of rules left behind that fail every Anthropic request with 403.
		e.Result, failed = "removed", "Removing failed. Your key is still in use. Try again."
		prev := ws.AnthropicKeySaved
		ws.AnthropicKeySaved = time.Time{}
		if err = g.applyEgress(ctx, ws, ownerEgress(ws)); err == nil {
			err = g.anthropic.DeleteKey(ctx, ws.User)
		}
		if err != nil { // the record still has anthropic_ct; show it as saved
			if prev.IsZero() {
				prev = time.Now()
			}
			ws.AnthropicKeySaved = prev
		}
	} else {
		key := strings.TrimSpace(r.PostFormValue("key"))
		if !anthropicKey.MatchString(key) {
			g.render(w, email, ws, "That doesn't look like an Anthropic API key (sk-ant- and 16-505 more characters, no spaces).")
			return
		}
		// Key first, then the rules, so egress never asks for a key that isn't there.
		if err = g.anthropic.SaveKey(ctx, ws.User, key); err == nil {
			ws.AnthropicKeySaved = time.Now()
			if err = g.applyEgress(ctx, ws, ownerEgress(ws)); err != nil {
				failed = "Your key is saved, but turning it on for your workspace failed. Save it again to retry."
			}
		}
	}
	if err != nil {
		slog.Error("anthropic key", "user", ws.User, "err", err)
		e.Result, e.Detail = "failed", err.Error()
		g.log(e)
		g.render(w, email, ws, failed)
		return
	}
	g.log(e)
	notice := "Saved. claude in your workspaces uses this key from its next start (within a minute)."
	if e.Result == "removed" {
		notice = "Removed. Egress no longer injects an Anthropic API key; sign in inside your workspace with claude auth login to use a Claude subscription."
	}
	g.renderNotice(w, email, ws, "", notice)
}
