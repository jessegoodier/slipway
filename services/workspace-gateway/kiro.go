package main

// Per-user Kiro API key (POST /quark8s/kiro). It is stored sealed (apikeys.go) and
// never enters the workspace. Saving it adds egress-rules-kiro-api-key.yaml to the egress policy of every workspace
// the user has (egressPolicy, provision.go): atenet-egress then replaces the `Authorization: Bearer placeholder`
// that the workspace's kiro-cli wrapper sends on Kiro's hosts with the real key from github-credential-provider
// (ate-secret://…/kiro/api-key). Removing it takes the rules out again, so `kiro-cli login` works as before.
//
// The rules exist only while a key is saved because egress replaces the header whatever it holds (see the rules
// file). The wrapper finds out whether they apply by sending the placeholder once (it gets 200 only with a key).

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// kiroKey: Kiro API keys start with ksk_ (app.kiro.dev, API Keys). The rest is printable ASCII without spaces, since
// egress puts it into an HTTP header.
var kiroKey = regexp.MustCompile(`^ksk_[\x21-\x7e]{16,508}$`)

// ownerEgress is the egress options of every workspace owner has: the main one and the extras.
func ownerEgress(owner *workspace) egressOptions {
	return egressOptions{
		workspaceConfig:  owner.workspaceConfig,
		KiroAPIKey:       !owner.KiroKeySaved.IsZero(),
		OpenRouterAPIKey: !owner.OpenRouterKeySaved.IsZero(),
		AnthropicAPIKey:  !owner.AnthropicKeySaved.IsZero(),
		OpenAIAPIKey:     !owner.OpenAIKeySaved.IsZero(),
	}
}

// applyEgress pushes owner's egress options to all of owner's workspaces. It tries each one and reports every
// failure, so a retry fixes the ones that failed.
func (g *gateway) applyEgress(ctx context.Context, owner *workspace, opts egressOptions) error {
	all := append([]*workspace{owner}, g.extras(ctx, owner)...)
	var errs []error
	for _, ws := range all {
		opts.workspaceConfig = ws.workspaceConfig
		if err := g.prov.EgressPolicy(ctx, ws.Ref, ws.Persona, opts); err != nil {
			slog.Error("egress policy", "user", owner.User, "ref", ws.Ref.atespace+"/"+ws.Ref.name, "err", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (g *gateway) saveKiroKey(w http.ResponseWriter, r *http.Request, email string) {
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
	e := requestLog{User: ws.User, Email: email, Action: "kiro-key", Result: "saved", Ref: ws.Ref}
	failed := "Saving failed. Try again."
	if r.PostFormValue("remove") == "1" {
		// Rules out first, then the key: if this stops halfway, the key is still saved and still used (the page
		// says so), instead of rules left behind that fail every Kiro request with 403.
		e.Result, failed = "removed", "Removing failed. Your key is still in use. Try again."
		prev := ws.KiroKeySaved
		ws.KiroKeySaved = time.Time{}
		if err = g.applyEgress(ctx, ws, ownerEgress(ws)); err == nil {
			err = g.kiro.DeleteKey(ctx, ws.User)
		}
		if err != nil { // the record still has kiro_ct; show it as saved
			if prev.IsZero() {
				prev = time.Now()
			}
			ws.KiroKeySaved = prev
		}
	} else {
		key := strings.TrimSpace(r.PostFormValue("key"))
		if !kiroKey.MatchString(key) {
			g.render(w, email, ws, "That doesn't look like a Kiro API key (ksk_ and 16-508 more characters, no spaces).")
			return
		}
		// Key first, then the rules, so egress never asks for a key that isn't there.
		if err = g.kiro.SaveKey(ctx, ws.User, key); err == nil {
			ws.KiroKeySaved = time.Now()
			if err = g.applyEgress(ctx, ws, ownerEgress(ws)); err != nil {
				failed = "Your key is saved, but turning it on for your workspace failed. Save it again to retry."
			}
		}
	}
	if err != nil {
		slog.Error("kiro key", "user", ws.User, "err", err)
		e.Result, e.Detail = "failed", err.Error()
		g.log(e)
		g.render(w, email, ws, failed)
		return
	}
	g.log(e)
	notice := "Saved. kiro-cli in your workspace uses this key from its next start (within a minute)."
	if e.Result == "removed" {
		notice = "Removed. Sign in with kiro-cli login to keep using Kiro."
	}
	g.renderNotice(w, email, ws, "", notice)
}
