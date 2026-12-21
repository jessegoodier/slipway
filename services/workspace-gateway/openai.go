package main

// Per-user OpenAI API key (POST /quark8s/openai). It is stored sealed (apikeys.go)
// and never enters the workspace. Saving it adds egress-rules-openai.yaml to the egress policy of every workspace
// the user has (egressPolicy, provision.go): atenet-egress then replaces the `Authorization: Bearer ...` header on
// api.openai.com with the real key from github-credential-provider (ate-secret://.../openai/api-key). Removing it
// takes the rules out again so api.openai.com returns to normal tls_passthrough.

import (
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// openaiKey: OpenAI API keys start with sk- (e.g. sk-proj-..., sk-svcacct-...). Printable ASCII without spaces,
// since egress puts it into an HTTP header. Anthropic (sk-ant-) and OpenRouter (sk-or-) prefixes are rejected so a
// pasted key from another provider isn't accepted by mistake.
var openaiKey = regexp.MustCompile(`^sk-[\x21-\x7e]{16,509}$`)

func isValidOpenAIKey(key string) bool {
	if !openaiKey.MatchString(key) {
		return false
	}
	return !strings.HasPrefix(key, "sk-ant-") && !strings.HasPrefix(key, "sk-or-")
}

func (g *gateway) saveOpenAIKey(w http.ResponseWriter, r *http.Request, email string) {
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
	e := requestLog{User: ws.User, Email: email, Action: "openai-key", Result: "saved", Ref: ws.Ref}
	failed := "Saving failed. Try again."
	if r.PostFormValue("remove") == "1" {
		// Rules out first, then the key: if this stops halfway, the key is still saved and still used (the page
		// says so), instead of rules left behind that fail every OpenAI request with 403.
		e.Result, failed = "removed", "Removing failed. Your key is still in use. Try again."
		prev := ws.OpenAIKeySaved
		ws.OpenAIKeySaved = time.Time{}
		if err = g.applyEgress(ctx, ws, ownerEgress(ws)); err == nil {
			err = g.openai.DeleteKey(ctx, ws.User)
		}
		if err != nil { // the record still has openai_ct; show it as saved
			if prev.IsZero() {
				prev = time.Now()
			}
			ws.OpenAIKeySaved = prev
		}
	} else {
		key := strings.TrimSpace(r.PostFormValue("key"))
		if !isValidOpenAIKey(key) {
			g.render(w, email, ws, "That doesn't look like an OpenAI API key (sk- and 16-509 more characters, no spaces).")
			return
		}
		// Key first, then the rules, so egress never asks for a key that isn't there.
		if err = g.openai.SaveKey(ctx, ws.User, key); err == nil {
			ws.OpenAIKeySaved = time.Now()
			if err = g.applyEgress(ctx, ws, ownerEgress(ws)); err != nil {
				failed = "Your key is saved, but turning it on for your workspace failed. Save it again to retry."
			}
		}
	}
	if err != nil {
		slog.Error("openai key", "user", ws.User, "err", err)
		e.Result, e.Detail = "failed", err.Error()
		g.log(e)
		g.render(w, email, ws, failed)
		return
	}
	g.log(e)
	notice := "Saved. codex in your workspaces uses this key from its next start (within a minute)."
	if e.Result == "removed" {
		notice = "Removed. Egress no longer injects an OpenAI API key; sign in inside your workspace with codex login --device-auth to use a ChatGPT subscription."
	}
	g.renderNotice(w, email, ws, "", notice)
}
