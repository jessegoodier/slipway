package main

// Per-user Bob API key (POST /quark8s/bob). It is stored sealed and never enters
// the workspace: the image sets BOB_API_KEY=placeholder, and atenet-egress replaces Bob's `Authorization: apikey …`
// on api.us-east.bob.ibm.com with the real key from github-credential-provider (ate-secret://…/bob/api-key).
// The store is apikeys.go (bobAPIKey).

import (
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// bobKey: printable ASCII without spaces, since egress puts it into an HTTP header.
var bobKey = regexp.MustCompile(`^[\x21-\x7e]{16,512}$`)

func (g *gateway) saveBobKey(w http.ResponseWriter, r *http.Request, email string) {
	ctx := r.Context()
	ws, err := g.reg.Lookup(ctx, email)
	if err != nil || ws == nil {
		g.render(w, email, ws, errText(err, "You don't have a workspace yet."))
		return
	}
	e := requestLog{User: ws.User, Email: email, Action: "bob-key", Result: "saved", Ref: ws.Ref}
	notice, saved := "Saved. bob in your workspace uses this key from its next request.", time.Now()
	if r.PostFormValue("remove") == "1" {
		err = g.bob.DeleteKey(ctx, ws.User)
		e.Result, notice, saved = "removed", "Removed. bob in your workspace can no longer reach the Bob API.", time.Time{}
	} else {
		key := strings.TrimSpace(r.PostFormValue("key"))
		if !bobKey.MatchString(key) {
			g.render(w, email, ws, "That doesn't look like a Bob API key (16-512 characters, no spaces).")
			return
		}
		err = g.bob.SaveKey(ctx, ws.User, key)
	}
	if err != nil {
		slog.Error("bob key", "user", ws.User, "err", err)
		e.Result, e.Detail = "failed", err.Error()
		g.log(e)
		g.render(w, email, ws, "Saving failed. Try again.")
		return
	}
	g.log(e)
	ws.BobKeySaved = saved
	g.renderNotice(w, email, ws, "", notice)
}
